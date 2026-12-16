package handler_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"MatchCoreArena-Server/api/handler"
	"MatchCoreArena-Server/api/middleware"
	"MatchCoreArena-Server/internal/auth"
	"MatchCoreArena-Server/internal/service"
)

const rwTestOpaque = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"

type rwTestVerifier struct {
	ops bool
}

func (v rwTestVerifier) Verify(_ context.Context, token string) (*auth.TokenResult, error) {
	if token == "ops" || v.ops {
		return &auth.TokenResult{UID: -1, Ops: true}, nil
	}
	return &auth.TokenResult{UID: 42, Scopes: []string{"user.read"}}, nil
}

func (rwTestVerifier) InvalidateCache(context.Context, string) {}

type rwTestIdentity struct {
	uuid  string
	calls int
}

func (i *rwTestIdentity) LookupTokenUUID(_ context.Context, token string, uid int64) (string, error) {
	i.calls++
	if token != "human-token" || uid != 42 {
		return "", auth.ErrTokenInvalid
	}
	return i.uuid, nil
}

type rwTestServiceVerifier struct {
	clientID string
	scope    string
	err      error
}

func (v *rwTestServiceVerifier) VerifyOneOf(_ context.Context, token string, clients []string, scope string) (auth.RWServiceIdentity, error) {
	v.scope = scope
	if token != "service-token" {
		return auth.RWServiceIdentity{}, auth.ErrRWServiceDenied
	}
	if v.err != nil {
		return auth.RWServiceIdentity{}, v.err
	}
	for _, clientID := range clients {
		if clientID == v.clientID {
			return auth.RWServiceIdentity{ClientID: v.clientID}, nil
		}
	}
	return auth.RWServiceIdentity{}, auth.ErrRWServiceDenied
}

type rwTestAttempts struct {
	deployment string
	key        service.RWAttemptKey
	selection  service.RWSelection
	grant      service.RWGrant
	status     service.RWBindingStatus
	decision   string
	submitUUID string
	submitName string
}

func (s *rwTestAttempts) Register(_ context.Context, deployment string, key service.RWAttemptKey, selection service.RWSelection) error {
	s.deployment, s.key, s.selection = deployment, key, selection
	return nil
}

func (s *rwTestAttempts) Approve(_ context.Context, attemptID, challenge string, selection service.RWSelection, grant service.RWGrant) error {
	s.key.ID, s.key.Challenge = attemptID, challenge
	s.selection, s.grant = selection, grant
	return nil
}

func (s *rwTestAttempts) Consume(_ context.Context, deployment string, key service.RWAttemptKey) (*service.RWGrant, error) {
	s.deployment, s.key = deployment, key
	return nil, nil
}

func (s *rwTestAttempts) SubmitPendingBinding(_ context.Context, deployment string, key service.RWAttemptKey, gameUUID, gameName string) error {
	s.deployment, s.key = deployment, key
	s.submitUUID, s.submitName = gameUUID, gameName
	return nil
}

func (s *rwTestAttempts) BindingStatus(_ context.Context, attemptID, launchID, coreUUID string, labels map[string]string) (service.RWBindingStatus, error) {
	s.key.ID, s.grant.LaunchID, s.grant.CoreUUID = attemptID, launchID, coreUUID
	if labels["arena-a"] != "Arena" {
		return service.RWBindingStatus{}, errors.New("lobby label was not provided")
	}
	return s.status, nil
}

func (s *rwTestAttempts) DecideBinding(_ context.Context, attemptID, launchID, coreUUID, decision string) (service.RWBindingStatus, error) {
	s.key.ID, s.grant.LaunchID, s.grant.CoreUUID, s.decision = attemptID, launchID, coreUUID, decision
	return service.RWBindingStatus{State: decision}, nil
}

func newRWAuthorizationRouter(t *testing.T, attempts *rwTestAttempts, identity *rwTestIdentity, serviceVerifier *rwTestServiceVerifier) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	directory, err := service.NewRWDirectory([]service.RWDirectorySource{{
		Deployment: "deployment-a", Backend: "avalon-a", ID: "arena-a", Label: "Arena",
		Host: "arena.example.test", Port: 5123, Version: 176,
	}})
	if err != nil {
		t.Fatal(err)
	}
	h := handler.NewRWAuthorizationHandler(attempts, identity, serviceVerifier, directory, []handler.RWServiceSource{{
		Deployment: "deployment-a", ClientID: "cascade-a-client", LobbyID: "arena-a",
		Label: "Arena", Host: "arena.example.test", Port: 5123,
	}})
	if h == nil {
		t.Fatal("RW authorization handler was not constructed")
	}
	r := gin.New()
	r.Use(middleware.RequestID())
	api := r.Group("/api")
	api.Use(middleware.Auth(rwTestVerifier{}))
	api.POST("/rw/approval", h.Approve)
	api.POST("/rw/bindings/status", h.BindingStatus)
	api.POST("/rw/bindings/decision", h.BindingDecision)
	r.POST("/api/rw/service/challenges/register", h.RegisterChallenge)
	r.POST("/api/rw/service/challenges/consume", h.ConsumeChallenge)
	r.POST("/api/rw/service/bindings/pending", h.SubmitPendingBinding)
	return r
}

func TestRWPendingBindingSubmissionUsesConfiguredDeploymentScope(t *testing.T) {
	attempts := &rwTestAttempts{}
	serviceVerifier := &rwTestServiceVerifier{clientID: "cascade-a-client"}
	r := newRWAuthorizationRouter(t, attempts, &rwTestIdentity{}, serviceVerifier)
	body := `{"attempt_id":"` + rwTestOpaque + `","challenge":"` + rwTestOpaque +
		`","connection_id":"` + rwTestOpaque + `","game_uuid":"rw-player-42","game_name":"Pilot"}`
	req := httptest.NewRequest(http.MethodPost, "/api/rw/service/bindings/pending", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer service-token")
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK || serviceVerifier.scope != "rw_binding_submit" ||
		attempts.deployment != "deployment-a" || attempts.submitUUID != "rw-player-42" || attempts.submitName != "Pilot" {
		t.Fatalf("pending binding was not scoped to the configured deployment: status=%d scope=%s deployment=%s body=%s",
			w.Code, serviceVerifier.scope, attempts.deployment, w.Body.String())
	}
}

func TestRWAuthorizationUsesScopedCascadePrincipalAndPendingStatus(t *testing.T) {
	attempts := &rwTestAttempts{}
	identity := &rwTestIdentity{uuid: "0123456789abcdef0123456789abcdef"}
	serviceVerifier := &rwTestServiceVerifier{clientID: "cascade-a-client"}
	r := newRWAuthorizationRouter(t, attempts, identity, serviceVerifier)

	req := httptest.NewRequest(http.MethodPost, "/api/rw/service/challenges/consume",
		strings.NewReader(`{"attempt_id":"`+rwTestOpaque+`","challenge":"`+rwTestOpaque+`","connection_id":"`+rwTestOpaque+`"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer service-token")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusAccepted || serviceVerifier.scope != "rw_challenge_consume" ||
		attempts.deployment != "deployment-a" || attempts.key.ID != rwTestOpaque {
		t.Fatalf("pending challenge response=%d %s scope=%s deployment=%s", w.Code, w.Body.String(), serviceVerifier.scope, attempts.deployment)
	}
	if !strings.Contains(w.Body.String(), `"request_id"`) || !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("response did not use the shared envelope: %s", w.Body.String())
	}
}

func TestRWApprovalResolvesCoreIdentityServerSide(t *testing.T) {
	attempts := &rwTestAttempts{}
	identity := &rwTestIdentity{uuid: "0123456789abcdef0123456789abcdef"}
	r := newRWAuthorizationRouter(t, attempts, identity, &rwTestServiceVerifier{clientID: "cascade-a-client"})

	body := `{"lobby_id":"arena-a","host":"arena.example.test","port":5123,"attempt_id":"` + rwTestOpaque +
		`","challenge":"` + rwTestOpaque + `","launch_id":"` + rwTestOpaque + `"}`
	req := httptest.NewRequest(http.MethodPost, "/api/rw/approval", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer human-token")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK || attempts.grant.CoreUUID != identity.uuid || identity.calls != 1 {
		t.Fatalf("approval did not resolve server identity: status=%d grant=%+v lookups=%d body=%s",
			w.Code, attempts.grant, identity.calls, w.Body.String())
	}

	req = httptest.NewRequest(http.MethodPost, "/api/rw/approval", strings.NewReader(strings.TrimSuffix(body, "}")+`,"core_uuid":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer human-token")
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest || identity.calls != 1 {
		t.Fatalf("client-supplied identity was not rejected before lookup: status=%d lookups=%d body=%s",
			w.Code, identity.calls, w.Body.String())
	}
}

func TestRWBindingStatusExposesAccountOnlyForOwnedPendingAttempt(t *testing.T) {
	attempts := &rwTestAttempts{}
	r := newRWAuthorizationRouter(t, attempts, &rwTestIdentity{uuid: "0123456789abcdef0123456789abcdef"},
		&rwTestServiceVerifier{clientID: "cascade-a-client"})
	for state, want := range map[string]string{"pending": "42", "confirmed": "", "waiting": ""} {
		attempts.status = service.RWBindingStatus{State: state}
		body := `{"attempt_id":"` + rwTestOpaque + `","launch_id":"` + rwTestOpaque + `"}`
		req := httptest.NewRequest(http.MethodPost, "/api/rw/bindings/status", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer human-token")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK || w.Header().Get("X-Arena-Account-UID") != want {
			t.Fatalf("status %s did not have the expected account header: %d %s", state, w.Code, w.Body)
		}
	}
}

func TestRWBindingDecisionMapsPublicDecisionToTerminalState(t *testing.T) {
	attempts := &rwTestAttempts{}
	identity := &rwTestIdentity{uuid: "0123456789abcdef0123456789abcdef"}
	r := newRWAuthorizationRouter(t, attempts, identity, &rwTestServiceVerifier{clientID: "cascade-a-client"})

	body := `{"attempt_id":"` + rwTestOpaque + `","launch_id":"` + rwTestOpaque + `","decision":"confirm"}`
	req := httptest.NewRequest(http.MethodPost, "/api/rw/bindings/decision", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer human-token")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK || attempts.decision != "confirmed" {
		t.Fatalf("decision mapping failed: status=%d decision=%q body=%s", w.Code, attempts.decision, w.Body.String())
	}
}

func TestRWEndpointsRejectOpsAndWrongServiceScope(t *testing.T) {
	attempts := &rwTestAttempts{}
	identity := &rwTestIdentity{uuid: "0123456789abcdef0123456789abcdef"}
	sv := &rwTestServiceVerifier{clientID: "cascade-a-client", err: auth.ErrRWServiceDenied}
	r := newRWAuthorizationRouter(t, attempts, identity, sv)

	req := httptest.NewRequest(http.MethodPost, "/api/rw/service/challenges/consume", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer service-token")
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden || attempts.key.ID != "" {
		t.Fatalf("wrong-scope service request was accepted: status=%d body=%s", w.Code, w.Body.String())
	}

	req = httptest.NewRequest(http.MethodPost, "/api/rw/approval", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer ops")
	req.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden || identity.calls != 0 {
		t.Fatalf("OPS credential reached human approval: status=%d identity lookups=%d", w.Code, identity.calls)
	}
}

func TestRWBodyRejectsUnknownFieldsAndOversize(t *testing.T) {
	attempts := &rwTestAttempts{}
	r := newRWAuthorizationRouter(t, attempts, &rwTestIdentity{uuid: "0123456789abcdef0123456789abcdef"},
		&rwTestServiceVerifier{clientID: "cascade-a-client"})

	for _, body := range []string{
		`{"attempt_id":"` + rwTestOpaque + `","launch_id":"` + rwTestOpaque + `","extra":true}`,
		strings.Repeat(" ", (16<<10)+1),
	} {
		req := httptest.NewRequest(http.MethodPost, "/api/rw/bindings/status", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer human-token")
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("invalid RW body status=%d body=%s", w.Code, w.Body.String())
		}
	}
}
