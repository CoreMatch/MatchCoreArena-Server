package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestRWBindingClientRequestsSeparateScopeAndRequiresDurableReply(t *testing.T) {
	const resource = "https://cascade.example.invalid/rw"
	var mode atomic.Int32
	var projection, decisions, redirected atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			scope := r.FormValue("scope")
			id, secret, _ := r.BasicAuth()
			if r.FormValue("resource") != resource || id != "arena-a" || secret != "fixture" {
				t.Error("wrong decision principal or audience")
			}
			if scope == "rw_lobby_read" {
				projection.Add(1)
			} else if scope == "rw_binding_decide" {
				decisions.Add(1)
			} else {
				t.Error("wrong decision scope")
			}
			fmt.Fprintf(w, `{"success":true,"data":{"access_token":%q,"token_type":"Bearer","expires_in":600}}`, scope)
		case "/api/rw/lobby-projection":
			fmt.Fprint(w, `{"success":true,"data":{"deployment_id":"cascade-a"}}`)
		case "/api/rw/bindings/decision":
			var payload map[string]string
			if r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer rw_binding_decide" ||
				json.NewDecoder(r.Body).Decode(&payload) != nil || len(payload) != 3 ||
				payload["attempt_id"] != "attempt" || payload["core_uuid"] != "subject" || payload["decision"] != "confirm" {
				t.Error("incorrect scoped decision request")
			}
			switch mode.Load() {
			case 1:
				http.Redirect(w, r, "/redirect", http.StatusTemporaryRedirect)
			case 2:
				fmt.Fprint(w, `{"success":true,"data":{"state":"confirmed"}}`)
			case 3:
				fmt.Fprint(w, `{"success":true,"data":{"state":"cancelled"},"meta":{"request_id":"r"}}`)
			default:
				fmt.Fprint(w, `{"success":true,"data":{"state":"confirmed"},"meta":{"request_id":"r"}}`)
			}
		case "/redirect":
			redirected.Add(1)
		}
	}))
	defer server.Close()
	client, err := NewRWProjectionClient(server.URL, server.URL, resource, "arena-a", "fixture")
	if err != nil {
		t.Fatal(err)
	}
	client.http.Transport = server.Client().Transport
	if _, err := client.Fetch(t.Context()); err != nil {
		t.Fatal(err)
	}
	for m := int32(0); m < 4; m++ {
		mode.Store(m)
		state, err := client.ApplyBinding(t.Context(), "attempt", "subject", "confirm")
		if (m == 0 && (err != nil || state != "confirmed")) || (m != 0 && (err == nil || state != "")) {
			t.Fatalf("mode %d: state=%q err=%v", m, state, err)
		}
	}
	if projection.Load() != 1 || decisions.Load() != 1 || redirected.Load() != 0 {
		t.Fatal("decision credentials were not isolated or request followed a redirect")
	}
}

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
