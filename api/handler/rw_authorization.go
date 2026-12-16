package handler

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"MatchCoreArena-Server/api/middleware"
	"MatchCoreArena-Server/internal/apperr"
	"MatchCoreArena-Server/internal/auth"
	"MatchCoreArena-Server/internal/response"
	"MatchCoreArena-Server/internal/service"
)

type rwAttemptStore interface {
	Register(context.Context, string, service.RWAttemptKey, service.RWSelection) error
	Approve(context.Context, string, string, service.RWSelection, service.RWGrant) error
	Consume(context.Context, string, service.RWAttemptKey) (*service.RWGrant, error)
	SubmitPendingBinding(context.Context, string, service.RWAttemptKey, string, string) error
	BindingStatus(context.Context, string, string, string, map[string]string) (service.RWBindingStatus, error)
	DecideBinding(context.Context, string, string, string, string) (service.RWBindingStatus, error)
}

type rwIdentityLookup interface {
	LookupTokenUUID(context.Context, string, int64) (string, error)
}

type rwServiceTokenVerifier interface {
	VerifyOneOf(context.Context, string, []string, string) (auth.RWServiceIdentity, error)
}

type RWServiceSource struct {
	Deployment, ClientID, LobbyID, Label, Host string
	Port                                       int
}

type RWAuthorizationHandler struct {
	attempts  rwAttemptStore
	identity  rwIdentityLookup
	verifier  rwServiceTokenVerifier
	dir       *service.RWDirectory
	clients   map[string]RWServiceSource
	labels    map[string]string
	clientIDs []string
}

func NewRWAuthorizationHandler(
	attempts rwAttemptStore,
	identity rwIdentityLookup,
	verifier rwServiceTokenVerifier,
	directory *service.RWDirectory,
	sources []RWServiceSource,
) *RWAuthorizationHandler {
	if attempts == nil || identity == nil || verifier == nil || directory == nil || len(sources) == 0 {
		return nil
	}
	h := &RWAuthorizationHandler{
		attempts: attempts, identity: identity, verifier: verifier, dir: directory,
		clients:   make(map[string]RWServiceSource, len(sources)),
		labels:    make(map[string]string, len(sources)),
		clientIDs: make([]string, 0, len(sources)),
	}
	for _, source := range sources {
		if source.Deployment == "" || source.ClientID == "" || source.LobbyID == "" || source.Label == "" ||
			source.Host == "" || source.Port < 1 || source.Port > 65535 {
			return nil
		}
		if _, exists := h.clients[source.ClientID]; exists {
			return nil
		}
		h.clients[source.ClientID] = source
		h.labels[source.LobbyID] = source.Label
		h.clientIDs = append(h.clientIDs, source.ClientID)
	}
	slices.Sort(h.clientIDs)
	return h
}

type rwApprovalRequest struct {
	service.RWSelection
	AttemptID string `json:"attempt_id"`
	Challenge string `json:"challenge"`
	LaunchID  string `json:"launch_id"`
}

type rwPendingBindingRequest struct {
	service.RWAttemptKey
	GameUUID string `json:"game_uuid"`
	GameName string `json:"game_name"`
}

type rwBindingLookupRequest struct {
	AttemptID string `json:"attempt_id"`
	LaunchID  string `json:"launch_id"`
}

type rwBindingDecisionRequest struct {
	rwBindingLookupRequest
	Decision string `json:"decision"`
}

func (h *RWAuthorizationHandler) Approve(c *gin.Context) {
	if !h.human(c) {
		return
	}
	var body rwApprovalRequest
	if !decodeRWBody(c, &body) {
		return
	}
	coreUUID, err := h.identity.LookupTokenUUID(c.Request.Context(), middleware.GetAccessToken(c), middleware.GetUID(c))
	if err != nil {
		if errors.Is(err, auth.ErrTokenInvalid) || errors.Is(err, auth.ErrUserNotFound) {
			response.FailCode(c, apperr.CodeRWAuthRefused, "RW approval requires a valid signed-in Arena account")
			return
		}
		response.FailCode(c, apperr.CodeRWDependencyUnavailable, "could not resolve the signed-in Core identity")
		return
	}
	grant := service.RWGrant{CoreUUID: coreUUID, LaunchID: body.LaunchID}
	if err := h.attempts.Approve(c.Request.Context(), body.AttemptID, body.Challenge, body.RWSelection, grant); err != nil {
		writeRWAttemptError(c, err)
		return
	}
	response.OK(c, "RW connection approved", gin.H{})
}

func (h *RWAuthorizationHandler) BindingStatus(c *gin.Context) {
	if !h.human(c) {
		return
	}
	var body rwBindingLookupRequest
	if !decodeRWBody(c, &body) {
		return
	}
	coreUUID, ok := h.coreUUID(c)
	if !ok {
		return
	}
	status, err := h.attempts.BindingStatus(c.Request.Context(), body.AttemptID, body.LaunchID, coreUUID, h.labels)
	if err != nil {
		writeRWAttemptError(c, err)
		return
	}
	if status.State == "pending" {
		c.Header("X-Arena-Account-UID", strconv.FormatInt(middleware.GetUID(c), 10))
	}
	response.OK(c, "RW binding status", status)
}

func (h *RWAuthorizationHandler) BindingDecision(c *gin.Context) {
	if !h.human(c) {
		return
	}
	var body rwBindingDecisionRequest
	if !decodeRWBody(c, &body) {
		return
	}
	coreUUID, ok := h.coreUUID(c)
	if !ok {
		return
	}
	decision := ""
	switch body.Decision {
	case "confirm":
		decision = "confirmed"
	case "cancel":
		decision = "cancelled"
	default:
		response.FailCode(c, apperr.CodeRWRequestInvalid, "decision must be confirm or cancel")
		return
	}
	status, err := h.attempts.DecideBinding(c.Request.Context(), body.AttemptID, body.LaunchID, coreUUID, decision)
	if err != nil {
		writeRWAttemptError(c, err)
		return
	}
	response.OK(c, "RW binding decision recorded", status)
}

func (h *RWAuthorizationHandler) RegisterChallenge(c *gin.Context) {
	source, ok := h.serviceSource(c, "rw_challenge_register")
	if !ok {
		return
	}
	var body struct {
		service.RWSelection
		service.RWAttemptKey
	}
	if !decodeRWBody(c, &body) {
		return
	}
	eligible, err := h.selectionAvailable(body.RWSelection, source)
	if err != nil {
		response.FailCode(c, apperr.CodeRWDependencyUnavailable, "RW lobby eligibility is unavailable")
		return
	}
	if !eligible {
		response.FailCode(c, apperr.CodeRWSelectionInvalid, "the selected RW lobby is no longer eligible")
		return
	}
	if err := h.attempts.Register(c.Request.Context(), source.Deployment, body.RWAttemptKey, body.RWSelection); err != nil {
		writeRWAttemptError(c, err)
		return
	}
	response.OK(c, "RW challenge registered", gin.H{})
}

func (h *RWAuthorizationHandler) ConsumeChallenge(c *gin.Context) {
	source, ok := h.serviceSource(c, "rw_challenge_consume")
	if !ok {
		return
	}
	var body service.RWAttemptKey
	if !decodeRWBody(c, &body) {
		return
	}
	grant, err := h.attempts.Consume(c.Request.Context(), source.Deployment, body)
	if err != nil {
		writeRWAttemptError(c, err)
		return
	}
	if grant == nil {
		response.Accepted(c, "RW challenge is awaiting user approval", gin.H{})
		return
	}
	response.OK(c, "RW challenge consumed", grant)
}

func (h *RWAuthorizationHandler) SubmitPendingBinding(c *gin.Context) {
	source, ok := h.serviceSource(c, "rw_binding_submit")
	if !ok {
		return
	}
	var body rwPendingBindingRequest
	if !decodeRWBody(c, &body) {
		return
	}
	if err := h.attempts.SubmitPendingBinding(c.Request.Context(), source.Deployment, body.RWAttemptKey, body.GameUUID, body.GameName); err != nil {
		writeRWAttemptError(c, err)
		return
	}
	response.OK(c, "RW binding consent is pending", gin.H{})
}

func (h *RWAuthorizationHandler) human(c *gin.Context) bool {
	if middleware.GetOps(c) || middleware.GetUID(c) <= 0 {
		response.FailCode(c, apperr.CodeRWAuthRefused, "RW binding operations require a signed-in human Arena account")
		return false
	}
	return true
}

func (h *RWAuthorizationHandler) coreUUID(c *gin.Context) (string, bool) {
	uuid, err := h.identity.LookupTokenUUID(c.Request.Context(), middleware.GetAccessToken(c), middleware.GetUID(c))
	if err != nil {
		if errors.Is(err, auth.ErrTokenInvalid) || errors.Is(err, auth.ErrUserNotFound) {
			response.FailCode(c, apperr.CodeRWAuthRefused, "RW binding operations require a valid signed-in Arena account")
		} else {
			response.FailCode(c, apperr.CodeRWDependencyUnavailable, "could not resolve the signed-in Core identity")
		}
		return "", false
	}
	return uuid, true
}

func (h *RWAuthorizationHandler) serviceSource(c *gin.Context, scope string) (RWServiceSource, bool) {
	raw := c.GetHeader("Authorization")
	if !strings.HasPrefix(raw, "Bearer ") || strings.TrimSpace(strings.TrimPrefix(raw, "Bearer ")) == "" {
		response.FailCodeStatus(c, http.StatusUnauthorized, apperr.CodeRWAuthRefused, "a scoped Cascade service bearer is required")
		return RWServiceSource{}, false
	}
	token := strings.TrimPrefix(raw, "Bearer ")
	identity, err := h.verifier.VerifyOneOf(c.Request.Context(), token, h.clientIDs, scope)
	if errors.Is(err, auth.ErrRWServiceDenied) {
		response.FailCode(c, apperr.CodeRWAuthRefused, "the Cascade service credential is not authorized for this operation")
		return RWServiceSource{}, false
	}
	if err != nil {
		response.FailCode(c, apperr.CodeRWDependencyUnavailable, "RW service authorization is unavailable")
		return RWServiceSource{}, false
	}
	source, ok := h.clients[identity.ClientID]
	if !ok {
		response.FailCode(c, apperr.CodeRWAuthRefused, "the Cascade service principal is not configured")
		return RWServiceSource{}, false
	}
	return source, true
}

func (h *RWAuthorizationHandler) selectionAvailable(selection service.RWSelection, source RWServiceSource) (bool, error) {
	if selection.Lobby != source.LobbyID || selection.Host != source.Host {
		return false, nil
	}
	now := time.Now().UTC()
	if selection.Previous != "" {
		return h.dir.AllowsTransfer(source.Deployment, selection, now), nil
	}
	if selection.Port != source.Port {
		return false, nil
	}
	snapshot, err := h.dir.Snapshot(now)
	if err != nil {
		return false, err
	}
	for _, lobby := range snapshot.Lobbies {
		if lobby.ID == selection.Lobby && lobby.Host == selection.Host && lobby.Port == selection.Port {
			return true, nil
		}
	}
	return false, nil
}

func decodeRWBody(c *gin.Context, target any) bool {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 16<<10)
	if contentType := strings.ToLower(strings.TrimSpace(strings.Split(c.GetHeader("Content-Type"), ";")[0])); contentType != "application/json" {
		response.FailCode(c, apperr.CodeRWRequestInvalid, "request must use application/json")
		return false
	}
	decoder := json.NewDecoder(c.Request.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		response.FailCode(c, apperr.CodeRWRequestInvalid, "invalid or oversized RW request body")
		return false
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		response.FailCode(c, apperr.CodeRWRequestInvalid, "RW request body must contain exactly one JSON object")
		return false
	}
	return true
}

func writeRWAttemptError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, service.ErrRWAttemptInvalid):
		response.FailCode(c, apperr.CodeRWRequestInvalid, "invalid RW request")
	case errors.Is(err, service.ErrRWSelectionInvalid):
		response.FailCode(c, apperr.CodeRWSelectionInvalid, "RW selection no longer matches the registered attempt")
	case errors.Is(err, service.ErrRWAttemptUnknown):
		response.FailCode(c, apperr.CodeRWAttemptUnknown, "RW attempt is unknown or not owned by this account")
	case errors.Is(err, service.ErrRWAttemptExpired):
		response.FailCode(c, apperr.CodeRWAttemptExpired, "RW attempt has expired")
	case errors.Is(err, service.ErrRWAttemptConflict):
		response.FailCode(c, apperr.CodeRWAttemptConflict, "RW attempt cannot make this transition")
	default:
		response.FailCode(c, apperr.CodeRWDependencyUnavailable, "RW authorization state is unavailable")
	}
}
