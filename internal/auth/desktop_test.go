package auth

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestDesktopAdmission(t *testing.T) {
	const valid = `{"data":{"uid":7,"uuid":"owner","username":"PlayerOne","client_id":"samuel-desktop","family_id":"family","resource":"https://arena.mcnb.dev","scopes":["arena.play"],"is_service":false}}`
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/status":
		case "/oauth/token":
			w.Write([]byte(`{"access_token":"svc","expires_in":3600}`))
		case "/internal/verify-token":
			var body map[string]string
			if json.NewDecoder(r.Body).Decode(&body) != nil || body["resource"] != arenaResource || r.Header.Get("Authorization") != "Bearer svc" {
				t.Error("missing verifier credentials or resource")
			}
			response := valid
			switch body["token"] {
			case "sc1_good":
				if attempts.Add(1) > 2 {
					w.WriteHeader(401)
					return
				}
			case "sc1_wrong":
				response = strings.Replace(valid, "arena.mcnb.dev", "ha.mcnb.dev", 1)
			case "sc1_scope":
				response = strings.Replace(valid, "arena.play", "maintenance", 1)
			case "sc1_service":
				response = strings.Replace(valid, "false", "true", 1)
			case "sc1_outage":
				w.WriteHeader(503)
				return
			default:
				t.Error("unexpected token")
			}
			w.Write([]byte(response))
		default:
			t.Error("unexpected endpoint")
		}
	}))
	defer srv.Close()
	client := newServiceTestClient(t, srv.URL)
	v := NewTokenVerifier(client, nil, "sc1_good", nil)
	result, err := v.Verify(t.Context(), "sc1_good")
	if err != nil || result.Ops || result.UID != 7 || result.DesktopName != "PlayerOne" {
		t.Fatal(result, err)
	}
	if uuid, err := client.LookupTokenUUID(t.Context(), "sc1_good", 7); err != nil || uuid != "owner" {
		t.Fatal(uuid, err)
	}
	for _, token := range []string{"sc1_good", "sc1_wrong", "sc1_scope", "sc1_service", "sc1_outage"} {
		if _, err := v.Verify(t.Context(), token); err == nil {
			t.Fatal("accepted revoked or invalid grant", token)
		}
	}
}
