package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
)

var (
	ErrRWServiceDenied      = errors.New("RW service credential denied")
	ErrRWServiceUnavailable = errors.New("RW service verifier unavailable")
)

type RWServiceIdentity struct {
	ClientID string
	Scopes   []string
}

type RWServiceVerifier struct {
	issuer, audience, clientID, secret string
	http                               *http.Client
	mu                                 sync.Mutex
	token                              string
	refreshAt                          time.Time
}

func NewRWServiceVerifier(issuer, audience, clientID, secret string) (*RWServiceVerifier, error) {
	if !validRWServiceURL(issuer, false) || !validRWServiceURL(audience, true) || clientID == "" || secret == "" {
		return nil, ErrRWServiceUnavailable
	}
	return &RWServiceVerifier{
		issuer: strings.TrimRight(issuer, "/"), audience: audience, clientID: clientID, secret: secret,
		http: &http.Client{Timeout: 3 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
	}, nil
}

func validRWServiceURL(raw string, strictTLS bool) bool {
	if raw == "" || len(raw) > 255 || strings.ContainsAny(raw, "?# \t\r\n") {
		return false
	}
	u, err := url.Parse(raw)
	return err == nil && u.Hostname() != "" && u.User == nil &&
		((u.Scheme == "https") || (!strictTLS && u.Scheme == "http" && (u.Hostname() == "localhost" || u.Hostname() == "127.0.0.1" || u.Hostname() == "::1")))
}

func (v *RWServiceVerifier) Verify(ctx context.Context, accessToken, expectedClientID, requiredScope string) (RWServiceIdentity, error) {
	if accessToken == "" || len(accessToken) > 1024 || strings.ContainsAny(accessToken, " \t,\r\n") ||
		expectedClientID == "" || requiredScope == "" {
		return RWServiceIdentity{}, ErrRWServiceDenied
	}
	return v.verify(ctx, accessToken, func(clientID string) bool {
		return clientID == expectedClientID
	}, requiredScope)
}

// VerifyOneOf authenticates a service token once and accepts only a configured
// principal. The caller identity still comes exclusively from Armorial.
func (v *RWServiceVerifier) VerifyOneOf(ctx context.Context, accessToken string, expectedClientIDs []string, requiredScope string) (RWServiceIdentity, error) {
	if accessToken == "" || len(accessToken) > 1024 || strings.ContainsAny(accessToken, " \t,\r\n") ||
		len(expectedClientIDs) == 0 || requiredScope == "" {
		return RWServiceIdentity{}, ErrRWServiceDenied
	}
	allowed := make(map[string]struct{}, len(expectedClientIDs))
	for _, id := range expectedClientIDs {
		if id == "" {
			return RWServiceIdentity{}, ErrRWServiceDenied
		}
		allowed[id] = struct{}{}
	}
	return v.verify(ctx, accessToken, func(clientID string) bool {
		_, ok := allowed[clientID]
		return ok
	}, requiredScope)
}

func (v *RWServiceVerifier) verify(ctx context.Context, accessToken string, clientAllowed func(string) bool, requiredScope string) (RWServiceIdentity, error) {
	verifier, err := v.credential(ctx)
	if err != nil {
		return RWServiceIdentity{}, err
	}
	body, _ := json.Marshal(map[string]string{"token": accessToken, "resource": v.audience})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, v.issuer+"/internal/verify-token", bytes.NewReader(body))
	if err != nil {
		return RWServiceIdentity{}, ErrRWServiceUnavailable
	}
	req.Header.Set("Authorization", "Bearer "+verifier)
	req.Header.Set("Content-Type", "application/json")
	resp, err := v.http.Do(req)
	if err != nil {
		return RWServiceIdentity{}, ErrRWServiceUnavailable
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		var refusal struct {
			Code string `json:"code"`
		}
		if readRWServiceJSON(resp.Body, &refusal) && refusal.Code == "oauth_invalid_grant" {
			return RWServiceIdentity{}, ErrRWServiceDenied
		}
		v.invalidate(verifier)
		return RWServiceIdentity{}, ErrRWServiceUnavailable
	}
	var result struct {
		Success bool `json:"success"`
		Data    struct {
			Service  bool     `json:"is_service"`
			ClientID string   `json:"client_id"`
			Resource string   `json:"resource"`
			Scopes   []string `json:"scopes"`
		} `json:"data"`
	}
	if resp.StatusCode != http.StatusOK || !readRWServiceJSON(resp.Body, &result) || !result.Success {
		return RWServiceIdentity{}, ErrRWServiceUnavailable
	}
	if !result.Data.Service || !clientAllowed(result.Data.ClientID) || result.Data.Resource != v.audience ||
		!slices.Contains(result.Data.Scopes, requiredScope) {
		return RWServiceIdentity{}, ErrRWServiceDenied
	}
	return RWServiceIdentity{ClientID: result.Data.ClientID, Scopes: result.Data.Scopes}, nil
}

func (v *RWServiceVerifier) credential(ctx context.Context) (string, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.token != "" && time.Now().Before(v.refreshAt) {
		return v.token, nil
	}
	form := url.Values{"grant_type": {"client_credentials"}, "scope": {"ops.token.verify"}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, v.issuer+"/oauth/token", strings.NewReader(form.Encode()))
	if err != nil {
		return "", ErrRWServiceUnavailable
	}
	req.SetBasicAuth(v.clientID, v.secret)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := v.http.Do(req)
	if err != nil {
		return "", ErrRWServiceUnavailable
	}
	defer resp.Body.Close()
	var result struct {
		Success bool `json:"success"`
		Data    struct {
			Token     string `json:"access_token"`
			Type      string `json:"token_type"`
			ExpiresIn int    `json:"expires_in"`
		} `json:"data"`
	}
	if resp.StatusCode != http.StatusOK || !readRWServiceJSON(resp.Body, &result) || !result.Success ||
		!strings.EqualFold(result.Data.Type, "Bearer") || result.Data.Token == "" || result.Data.ExpiresIn < 1 {
		return "", ErrRWServiceUnavailable
	}
	v.token = result.Data.Token
	v.refreshAt = time.Now().Add(time.Duration(min(result.Data.ExpiresIn/2, 1800)) * time.Second)
	return v.token, nil
}

func (v *RWServiceVerifier) invalidate(token string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.token == token {
		v.token = ""
	}
}

func readRWServiceJSON(r io.Reader, dst any) bool {
	const maxBody = 16 << 10
	body, err := io.ReadAll(io.LimitReader(r, maxBody+1))
	return err == nil && len(body) <= maxBody && json.Unmarshal(body, dst) == nil
}
