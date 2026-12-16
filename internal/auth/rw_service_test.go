package auth

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestRWServiceVerifier(t *testing.T) {
	const audience = "https://arena.example.invalid"
	var issued atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			issued.Add(1)
			id, secret, _ := r.BasicAuth()
			if id != "arena-verifier" || secret != "fixture" {
				t.Error("unexpected verifier credentials")
			}
			fmt.Fprint(w, `{"success":true,"data":{"access_token":"ops-token","token_type":"Bearer","expires_in":600}}`)
		case "/internal/verify-token":
			if r.Header.Get("Authorization") != "Bearer ops-token" {
				t.Error("wrong ops bearer")
			}
			var body map[string]string
			if json.NewDecoder(r.Body).Decode(&body) != nil || body["resource"] != audience {
				t.Error("resource audience was not pinned")
			}
			switch body["token"] {
			case "unknown":
				w.WriteHeader(http.StatusUnauthorized)
				fmt.Fprint(w, `{"success":false,"code":"oauth_invalid_grant"}`)
			case "outage":
				w.WriteHeader(http.StatusServiceUnavailable)
			default:
				client, resource, scope, service := "cascade-a", audience, "rw_challenge_register", true
				switch body["token"] {
				case "wrong-client":
					client = "cascade-b"
				case "wrong-audience":
					resource = "https://other.example.invalid"
				case "wrong-scope":
					scope = "rw_challenge_consume"
				case "user":
					service = false
				}
				fmt.Fprintf(w, `{"success":true,"data":{"is_service":%t,"client_id":%q,"resource":%q,"scopes":[%q]}}`,
					service, client, resource, scope)
			}
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	defer server.Close()
	v, err := NewRWServiceVerifier(server.URL, audience, "arena-verifier", "fixture")
	if err != nil {
		t.Fatal(err)
	}
	v.http.Transport = server.Client().Transport
	for value, want := range map[string]error{
		"ok": nil, "wrong-client": ErrRWServiceDenied, "wrong-audience": ErrRWServiceDenied,
		"wrong-scope": ErrRWServiceDenied, "user": ErrRWServiceDenied, "unknown": ErrRWServiceDenied,
		"outage": ErrRWServiceUnavailable,
	} {
		got, err := v.Verify(t.Context(), value, "cascade-a", "rw_challenge_register")
		if !errors.Is(err, want) || (want == nil && (got.ClientID != "cascade-a" || len(got.Scopes) != 1)) {
			t.Errorf("%s: identity=%+v err=%v want=%v", value, got, err, want)
		}
	}
	for value, want := range map[string]error{
		"ok": nil, "wrong-client": nil, "wrong-audience": ErrRWServiceDenied,
		"wrong-scope": ErrRWServiceDenied,
	} {
		got, err := v.VerifyOneOf(t.Context(), value, []string{"cascade-a", "cascade-b"}, "rw_challenge_register")
		wantClient := "cascade-a"
		if value == "wrong-client" {
			wantClient = "cascade-b"
		}
		if !errors.Is(err, want) || (want == nil && got.ClientID != wantClient) {
			t.Errorf("VerifyOneOf(%s): identity=%+v err=%v want=%v", value, got, err, want)
		}
	}
	if issued.Load() != 1 {
		t.Fatalf("expected one introspection credential, got %d", issued.Load())
	}
	if _, err := NewRWServiceVerifier(server.URL, "http://arena.example.invalid", "id", "secret"); err == nil {
		t.Fatal("non-TLS token audience accepted")
	}
}
