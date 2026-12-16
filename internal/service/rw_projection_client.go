package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

type RWProjectionClient struct {
	issuer, cascade, resource, clientID, secret string
	http                                        *http.Client
	mu                                          sync.Mutex
	tokens                                      map[string]rwScopedToken
}

type rwScopedToken struct {
	value     string
	refreshAt time.Time
}

const (
	rwLobbyReadScope     = "rw_lobby_read"
	rwBindingDecideScope = "rw_binding_decide"
)

func NewRWProjectionClient(issuer, cascade, resource, clientID, secret string) (*RWProjectionClient, error) {
	if !validRWHTTPS(issuer) || !validRWHTTPS(cascade) || !validRWHTTPS(resource) || clientID == "" || secret == "" {
		return nil, errors.New("invalid RW projection client configuration")
	}
	return &RWProjectionClient{
		issuer: strings.TrimRight(issuer, "/"), cascade: strings.TrimRight(cascade, "/"),
		resource: resource, clientID: clientID, secret: secret,
		tokens: make(map[string]rwScopedToken, 2),
		http: &http.Client{Timeout: 3 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
	}, nil
}

func validRWHTTPS(value string) bool {
	if len(value) == 0 || len(value) > 255 || strings.ContainsAny(value, "?# \t\r\n") {
		return false
	}
	u, err := url.Parse(value)
	return err == nil && u.Scheme == "https" && u.User == nil && u.Hostname() != ""
}

func (c *RWProjectionClient) Fetch(ctx context.Context) (RWProjection, error) {
	token, err := c.credential(ctx, rwLobbyReadScope)
	if err != nil {
		return RWProjection{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.cascade+"/api/rw/lobby-projection", nil)
	if err != nil {
		return RWProjection{}, ErrRWDirectoryUnavailable
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := c.http.Do(req)
	if err != nil {
		return RWProjection{}, ErrRWDirectoryUnavailable
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		c.invalidate(rwLobbyReadScope, token)
	}
	var reply struct {
		Success bool         `json:"success"`
		Data    RWProjection `json:"data"`
	}
	if resp.StatusCode != http.StatusOK || !decodeRWProjectionReply(resp.Body, &reply) || !reply.Success {
		return RWProjection{}, ErrRWDirectoryUnavailable
	}
	return reply.Data, nil
}

func (c *RWProjectionClient) ApplyBinding(ctx context.Context, attempt, core, decision string) (string, error) {
	token, err := c.credential(ctx, rwBindingDecideScope)
	if err != nil {
		return "", err
	}
	body, err := json.Marshal(map[string]string{"attempt_id": attempt, "core_uuid": core, "decision": decision})
	if err != nil {
		return "", ErrRWDirectoryUnavailable
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cascade+"/api/rw/bindings/decision", bytes.NewReader(body))
	if err != nil {
		return "", ErrRWDirectoryUnavailable
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return "", ErrRWDirectoryUnavailable
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		c.invalidate(rwBindingDecideScope, token)
	}
	var reply struct {
		Success bool `json:"success"`
		Data    struct {
			State string `json:"state"`
		} `json:"data"`
		Meta struct {
			RequestID string `json:"request_id"`
		} `json:"meta"`
	}
	if resp.StatusCode != http.StatusOK || !decodeRWProjectionReply(resp.Body, &reply) ||
		!reply.Success || reply.Meta.RequestID == "" {
		return "", ErrRWDirectoryUnavailable
	}
	state := reply.Data.State
	if state == "expired" || state == "conflict" ||
		(decision == "confirm" && state == "confirmed") || (decision == "cancel" && state == "cancelled") {
		return state, nil
	}
	return "", ErrRWDirectoryUnavailable
}

func (c *RWProjectionClient) invalidate(scope, value string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.tokens[scope].value == value {
		delete(c.tokens, scope)
	}
}

func (c *RWProjectionClient) credential(ctx context.Context, scope string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if token := c.tokens[scope]; token.value != "" && time.Now().Before(token.refreshAt) {
		return token.value, nil
	}
	form := url.Values{"grant_type": {"client_credentials"}, "scope": {scope}, "resource": {c.resource}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.issuer+"/oauth/token", strings.NewReader(form.Encode()))
	if err != nil {
		return "", ErrRWDirectoryUnavailable
	}
	req.SetBasicAuth(c.clientID, c.secret)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := c.http.Do(req)
	if err != nil {
		return "", ErrRWDirectoryUnavailable
	}
	defer resp.Body.Close()
	var reply struct {
		Success bool `json:"success"`
		Data    struct {
			Token     string `json:"access_token"`
			Type      string `json:"token_type"`
			ExpiresIn int    `json:"expires_in"`
		} `json:"data"`
	}
	if resp.StatusCode != http.StatusOK || !decodeRWProjectionReply(resp.Body, &reply) || !reply.Success ||
		reply.Data.Token == "" || len(reply.Data.Token) > 1024 || !strings.EqualFold(reply.Data.Type, "Bearer") || reply.Data.ExpiresIn < 1 {
		return "", ErrRWDirectoryUnavailable
	}
	c.tokens[scope] = rwScopedToken{
		value: reply.Data.Token, refreshAt: time.Now().Add(time.Duration(min(reply.Data.ExpiresIn/2, 1800)) * time.Second),
	}
	return reply.Data.Token, nil
}

func decodeRWProjectionReply(reader io.Reader, target any) bool {
	const limit = 8192
	data, err := io.ReadAll(io.LimitReader(reader, limit+1))
	return err == nil && len(data) <= limit && json.Unmarshal(data, target) == nil
}
