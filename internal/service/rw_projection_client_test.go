package service

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestRWProjectionClient(t *testing.T) {
	const resource = "https://cascade.example.invalid/rw"
	var issued, redirected atomic.Int32
	var redirect atomic.Bool
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			issued.Add(1)
			id, secret, _ := r.BasicAuth()
			if r.Method != http.MethodPost || id != "arena-a" || secret != "fixture" ||
				r.FormValue("scope") != "rw_lobby_read" || r.FormValue("resource") != resource {
				t.Error("unexpected service credential request")
			}
			fmt.Fprint(w, `{"success":true,"data":{"access_token":"projection-token","token_type":"Bearer","expires_in":600}}`)
		case "/api/rw/lobby-projection":
			if r.Header.Get("Authorization") != "Bearer projection-token" {
				t.Error("wrong projection token")
			}
			if redirect.Load() {
				http.Redirect(w, r, "/redirect", http.StatusTemporaryRedirect)
				return
			}
			fmt.Fprint(w, `{"success":true,"data":{"deployment_id":"cascade-a","transfer_ports":[]}}`)
		case "/redirect":
			redirected.Add(1)
		default:
			t.Error("unexpected route")
		}
	}))
	defer server.Close()
	c, err := NewRWProjectionClient(server.URL, server.URL, resource, "arena-a", "fixture")
	if err != nil {
		t.Fatal(err)
	}
	c.http.Transport = server.Client().Transport
	for range 2 {
		observation, err := c.Fetch(t.Context())
		if err != nil || observation.Deployment != "cascade-a" {
			t.Fatalf("unexpected observation: %v", err)
		}
	}
	redirect.Store(true)
	if _, err := c.Fetch(t.Context()); !errors.Is(err, ErrRWDirectoryUnavailable) {
		t.Fatalf("redirect should fail closed: %v", err)
	}
	if issued.Load() != 1 || redirected.Load() != 0 {
		t.Fatal("unexpected token refresh or redirect")
	}
	if _, err := NewRWProjectionClient(server.URL, "http://cascade.example.invalid", resource, "arena-a", "fixture"); err == nil {
		t.Fatal("plaintext management URL accepted")
	}
}
