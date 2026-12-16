package service

import (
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
	token                                       string
	refreshAt                                   time.Time
}

func NewRWProjectionClient(issuer, cascade, resource, clientID, secret string) (*RWProjectionClient, error) {
	if !validRWHTTPS(issuer) || !validRWHTTPS(cascade) || !validRWHTTPS(resource) || clientID == "" || secret == "" {
		return nil, errors.New("invalid RW projection client configuration")
	}
	return &RWProjectionClient{
		issuer: strings.TrimRight(issuer, "/"), cascade: strings.TrimRight(cascade, "/"),
		resource: resource, clientID: clientID, secret: secret,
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
	token, err := c.credential(ctx)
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
		c.mu.Lock()
		if c.token == token {
			c.token = ""
		}
		c.mu.Unlock()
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

func (c *RWProjectionClient) credential(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.token != "" && time.Now().Before(c.refreshAt) {
		return c.token, nil
	}
	form := url.Values{"grant_type": {"client_credentials"}, "scope": {"rw_lobby_read"}, "resource": {c.resource}}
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
	c.token = reply.Data.Token
	c.refreshAt = time.Now().Add(time.Duration(min(reply.Data.ExpiresIn/2, 1800)) * time.Second)
	return c.token, nil
}

func decodeRWProjectionReply(reader io.Reader, target any) bool {
	const limit = 8192
	data, err := io.ReadAll(io.LimitReader(reader, limit+1))
	return err == nil && len(data) <= limit && json.Unmarshal(data, target) == nil
}
