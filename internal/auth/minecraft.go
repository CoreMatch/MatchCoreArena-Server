package auth

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strings"
)

// LookupProfileOwner keeps the Minecraft and Core namespaces separate.
// A profile can be deleted or rebound, so resolve it at admission time.
func (c *Client) LookupProfileOwner(ctx context.Context, profile string) (string, error) {
	if len(profile) == 36 && profile[8] == '-' && profile[13] == '-' && profile[18] == '-' && profile[23] == '-' {
		profile = strings.ReplaceAll(profile, "-", "")
	}
	raw, err := hex.DecodeString(profile)
	if err != nil || len(raw) != 16 {
		return "", ErrUserNotFound
	}
	token, err := c.serviceToken(ctx)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/yggdrasil-api/admin/profile-owner/"+hex.EncodeToString(raw), nil)
	if err != nil {
		return "", ErrUpstream
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := c.http.Do(req)
	if err != nil {
		return "", ErrUpstream
	}
	defer resp.Body.Close()
	if resp.StatusCode == 401 || resp.StatusCode == 403 {
		return "", ErrServiceAuth
	}
	if resp.StatusCode != 200 {
		return "", ErrUpstream
	}
	var result struct {
		Success bool `json:"success"`
		Data    struct {
			Owner json.RawMessage `json:"core_uuid"`
		} `json:"data"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&result) != nil || !result.Success {
		return "", ErrUpstream
	}
	if string(result.Data.Owner) == "null" {
		return "", ErrUserNotFound
	}
	var owner string
	if json.Unmarshal(result.Data.Owner, &owner) != nil {
		return "", ErrUpstream
	}
	decoded, err := hex.DecodeString(owner)
	if err != nil || len(decoded) != 16 || hex.EncodeToString(decoded) != owner {
		return "", ErrUpstream
	}
	return owner, nil
}
