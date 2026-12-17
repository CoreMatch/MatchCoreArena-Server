package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/go-sql-driver/mysql"
)

var (
	ErrRWAttemptInvalid   = errors.New("invalid RW attempt input")
	ErrRWAttemptUnknown   = errors.New("unknown RW attempt")
	ErrRWAttemptExpired   = errors.New("expired RW attempt")
	ErrRWAttemptConflict  = errors.New("conflicting RW attempt")
	ErrRWSelectionInvalid = errors.New("RW selection no longer matches the registered attempt")
)

type RWSelection struct {
	Lobby    string `json:"lobby_id"`
	Host     string `json:"host"`
	Port     int    `json:"port"`
	Previous string `json:"previous_attempt_id,omitempty"`
}

type RWAttemptKey struct {
	ID         string `json:"attempt_id"`
	Challenge  string `json:"challenge"`
	Connection string `json:"connection_id"`
}

type RWGrant struct {
	CoreUUID string `json:"core_uuid"`
	LaunchID string `json:"launch_id"`
}

type RWBindingStatus struct {
	State       string `json:"state"`
	ExpiresAt   string `json:"expires_at,omitempty"`
	IdentityRef string `json:"identity_ref,omitempty"`
	GameName    string `json:"game_name,omitempty"`
	LobbyLabel  string `json:"lobby_label,omitempty"`
}

type RWAttemptStore struct {
	db           *sql.DB
	applyBinding RWBindingApplier
}

type RWBindingApplier func(ctx context.Context, deployment, attempt, core, decision string) (string, error)

func NewRWAttemptStore(db *sql.DB, applyBinding RWBindingApplier) *RWAttemptStore {
	return &RWAttemptStore{db: db, applyBinding: applyBinding}
}

func (s *RWAttemptStore) Register(ctx context.Context, deployment string, key RWAttemptKey, destination RWSelection) error {
	id, challenge, connection, ok := rwAttemptBytes(key)
	previous, valid := rwSelectionPrevious(destination)
	if !ok || !valid || bytes.Equal(id, previous) || deployment == "" || len(deployment) > 64 {
		return ErrRWAttemptInvalid
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO rw_connection_attempts
		(attempt_id, challenge_hash, connection_id, deployment, lobby_id, host, port, previous_attempt_id, state, expires_at, purge_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'waiting',
		        UTC_TIMESTAMP(6) + INTERVAL 30 SECOND, UTC_TIMESTAMP(6) + INTERVAL 330 SECOND)`,
		id, challenge[:], connection, deployment, destination.Lobby, destination.Host, destination.Port, previous)
	var mysqlErr *mysql.MySQLError
	if errors.As(err, &mysqlErr) && mysqlErr.Number == 1062 {
		return ErrRWAttemptConflict
	}
	return err
}

func (s *RWAttemptStore) Approve(ctx context.Context, idText, secret string, destination RWSelection, subject RWGrant) error {
	id := rwOpaqueBytes(idText)
	challenge := rwOpaqueBytes(secret)
	launch := rwOpaqueBytes(subject.LaunchID)
	core, err := hex.DecodeString(subject.CoreUUID)
	previous, valid := rwSelectionPrevious(destination)
	if err != nil || len(core) != 16 || hex.EncodeToString(core) != subject.CoreUUID ||
		id == nil || challenge == nil || launch == nil || !valid || bytes.Equal(id, previous) {
		return ErrRWAttemptInvalid
	}
	hash := sha256.Sum256(challenge)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var state, deployment, lobby, host string
	var port int
	var storedPrevious []byte
	var storedCore, storedLaunch []byte
	var expired bool
	err = tx.QueryRowContext(ctx, `SELECT state, deployment, lobby_id, host, port, previous_attempt_id, core_uuid, launch_id,
		expires_at <= UTC_TIMESTAMP(6) FROM rw_connection_attempts
		WHERE attempt_id = ? AND challenge_hash = ? FOR UPDATE`, id, hash[:]).
		Scan(&state, &deployment, &lobby, &host, &port, &storedPrevious, &storedCore, &storedLaunch, &expired)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrRWAttemptUnknown
	}
	if err != nil {
		return err
	}
	if lobby != destination.Lobby || host != destination.Host || port != destination.Port || !bytes.Equal(storedPrevious, previous) {
		return ErrRWSelectionInvalid
	}
	if expired {
		return ErrRWAttemptExpired
	}
	if state == "approved" && bytes.Equal(storedCore, core) && bytes.Equal(storedLaunch, launch) {
		return tx.Commit()
	}
	if state != "waiting" {
		return ErrRWAttemptConflict
	}
	if previous != nil {
		var matches bool
		err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM rw_connection_attempts
			WHERE attempt_id = ? AND deployment = ? AND lobby_id = ? AND host = ?
			AND core_uuid = ? AND launch_id = ? AND state = 'consumed' AND purge_at > UTC_TIMESTAMP(6))`,
			previous, deployment, destination.Lobby, destination.Host, core, launch).Scan(&matches)
		if err != nil {
			return err
		}
		if !matches {
			return ErrRWAttemptConflict
		}
	}
	return rwTransition(ctx, tx, `UPDATE rw_connection_attempts SET state = 'approved', core_uuid = ?, launch_id = ?
		WHERE attempt_id = ? AND state = 'waiting' AND expires_at > UTC_TIMESTAMP(6)`, core, launch, id)
}

// Consume returns nil without error while waiting and releases an approved
// subject only after the consuming transaction commits.
func (s *RWAttemptStore) Consume(ctx context.Context, deployment string, key RWAttemptKey) (*RWGrant, error) {
	id, challenge, connection, ok := rwAttemptBytes(key)
	if !ok || deployment == "" || len(deployment) > 64 {
		return nil, ErrRWAttemptInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var state string
	var core, launch []byte
	var expired bool
	err = tx.QueryRowContext(ctx, `SELECT state, core_uuid, launch_id, expires_at <= UTC_TIMESTAMP(6)
		FROM rw_connection_attempts WHERE attempt_id = ? AND challenge_hash = ? AND deployment = ?
		AND connection_id = ? FOR UPDATE`, id, challenge[:], deployment, connection).Scan(&state, &core, &launch, &expired)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil, ErrRWAttemptUnknown
	case err != nil:
		return nil, err
	case expired:
		return nil, ErrRWAttemptExpired
	case state == "waiting":
		return nil, tx.Commit()
	case state != "approved" || len(core) != 16 || len(launch) != 32:
		return nil, ErrRWAttemptConflict
	}
	if err := rwTransition(ctx, tx, `UPDATE rw_connection_attempts SET state = 'consumed'
		WHERE attempt_id = ? AND state = 'approved' AND expires_at > UTC_TIMESTAMP(6)`, id); err != nil {
		return nil, err
	}
	return &RWGrant{CoreUUID: hex.EncodeToString(core), LaunchID: base64.RawURLEncoding.EncodeToString(launch)}, nil
}

func (s *RWAttemptStore) Purge(ctx context.Context) (int64, error) {
	result, err := s.db.ExecContext(ctx, `DELETE FROM rw_connection_attempts
		WHERE purge_at <= UTC_TIMESTAMP(6) ORDER BY purge_at LIMIT 256`)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

func (s *RWAttemptStore) SubmitPendingBinding(ctx context.Context, deployment string, key RWAttemptKey, gameUUID, gameName string) error {
	id, _, connection, ok := rwAttemptBytes(key)
	if !ok || deployment == "" || len(deployment) > 64 || gameUUID == "" || len(gameUUID) > 255 ||
		!utf8.ValidString(gameUUID) || strings.TrimSpace(gameUUID) != gameUUID ||
		strings.ContainsFunc(gameUUID, unicode.IsControl) ||
		!utf8.ValidString(gameName) || strings.TrimSpace(gameName) != gameName || len(gameName) == 0 ||
		len(utf16.Encode([]rune(gameName))) > 64 || strings.ContainsFunc(gameName, unicode.IsControl) {
		return ErrRWAttemptInvalid
	}
	hash := sha256.Sum256(rwOpaqueBytes(key.Challenge))
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var attemptState string
	var bindingState, storedUUID, storedName sql.NullString
	var expired bool
	err = tx.QueryRowContext(ctx, `SELECT state, binding_state, game_uuid, game_name,
		purge_at <= UTC_TIMESTAMP(6) FROM rw_connection_attempts
		WHERE attempt_id = ? AND challenge_hash = ? AND connection_id = ? AND deployment = ?
		FOR UPDATE`, id, hash[:], connection, deployment).
		Scan(&attemptState, &bindingState, &storedUUID, &storedName, &expired)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrRWAttemptUnknown
	}
	if err != nil {
		return err
	}
	if expired {
		return ErrRWAttemptExpired
	}
	if attemptState != "consumed" {
		return ErrRWAttemptConflict
	}
	if bindingState.Valid {
		if bindingState.String == "pending" && storedUUID.Valid && storedName.Valid &&
			storedUUID.String == gameUUID && storedName.String == gameName {
			return tx.Commit()
		}
		return ErrRWAttemptConflict
	}
	result, err := tx.ExecContext(ctx, `UPDATE rw_connection_attempts SET
		game_uuid = ?, game_name = ?, binding_state = 'pending',
		binding_expires_at = UTC_TIMESTAMP(6) + INTERVAL 300 SECOND,
		purge_at = UTC_TIMESTAMP(6) + INTERVAL 330 SECOND
		WHERE attempt_id = ? AND state = 'consumed' AND binding_state IS NULL
		  AND purge_at > UTC_TIMESTAMP(6)`,
		gameUUID, gameName, id)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return ErrRWAttemptExpired
	}
	return tx.Commit()
}

func (s *RWAttemptStore) BindingStatus(ctx context.Context, attemptID, launchID, coreUUID string, lobbyLabels map[string]string) (RWBindingStatus, error) {
	id, launch := rwOpaqueBytes(attemptID), rwOpaqueBytes(launchID)
	core, err := hex.DecodeString(coreUUID)
	if err != nil || len(core) != 16 || hex.EncodeToString(core) != coreUUID || id == nil || launch == nil {
		return RWBindingStatus{}, ErrRWAttemptInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return RWBindingStatus{}, err
	}
	defer tx.Rollback()
	var state string
	var lobbyID string
	var name, gameUUID sql.NullString
	var expires sql.NullTime
	var reserved, expired bool
	err = tx.QueryRowContext(ctx, `SELECT lobby_id,
		CASE WHEN binding_state IN ('confirmed', 'cancelled') AND binding_decision_intent IS NULL THEN 'conflict'
		     WHEN binding_state IS NOT NULL THEN binding_state ELSE state END,
		game_uuid, game_name, binding_expires_at, binding_decision_intent IS NOT NULL,
		COALESCE(binding_expires_at <= UTC_TIMESTAMP(6), FALSE)
		FROM rw_connection_attempts
		WHERE attempt_id = ? AND launch_id = ? AND core_uuid = ? AND purge_at > UTC_TIMESTAMP(6)
		FOR UPDATE`, id, launch, core).Scan(&lobbyID, &state, &gameUUID, &name, &expires, &reserved, &expired)
	if errors.Is(err, sql.ErrNoRows) {
		return RWBindingStatus{}, ErrRWAttemptUnknown
	}
	if err != nil {
		return RWBindingStatus{}, err
	}
	if state == "pending" {
		if !expires.Valid {
			return RWBindingStatus{}, ErrRWAttemptConflict
		}
		if expired {
			if reserved {
				// The prompt expired, but Cascade may already have committed the decision.
				return RWBindingStatus{State: "waiting"}, tx.Commit()
			}
			_, err := tx.ExecContext(ctx, `UPDATE rw_connection_attempts SET binding_state = 'expired'
				WHERE attempt_id = ? AND binding_state = 'pending' AND binding_expires_at <= UTC_TIMESTAMP(6)`, id)
			if err != nil {
				return RWBindingStatus{}, err
			}
			if err := tx.Commit(); err != nil {
				return RWBindingStatus{}, err
			}
			return RWBindingStatus{State: "expired"}, nil
		}
		if !name.Valid || !gameUUID.Valid || gameUUID.String == "" {
			return RWBindingStatus{}, ErrRWAttemptConflict
		}
		lobbyLabel := lobbyLabels[lobbyID]
		if lobbyLabel == "" {
			return RWBindingStatus{}, ErrRWAttemptConflict
		}
		ref := gameUUID.String
		if len(ref) > 8 {
			ref = ref[:4] + "..." + ref[len(ref)-4:]
		}
		status := RWBindingStatus{
			State: state, ExpiresAt: expires.Time.UTC().Format(time.RFC3339Nano),
			IdentityRef: ref, GameName: name.String, LobbyLabel: lobbyLabel,
		}
		return status, tx.Commit()
	}
	switch state {
	case "waiting", "approved", "consumed", "confirmed", "cancelled", "expired", "conflict":
		if state == "approved" || state == "consumed" {
			state = "waiting"
		}
		return RWBindingStatus{State: state}, tx.Commit()
	default:
		return RWBindingStatus{}, ErrRWAttemptConflict
	}
}

func (s *RWAttemptStore) DecideBinding(ctx context.Context, attemptID, launchID, coreUUID, decision string) (RWBindingStatus, error) {
	id, launch := rwOpaqueBytes(attemptID), rwOpaqueBytes(launchID)
	core, err := hex.DecodeString(coreUUID)
	if err != nil || len(core) != 16 || hex.EncodeToString(core) != coreUUID || id == nil || launch == nil ||
		(decision != "confirmed" && decision != "cancelled") {
		return RWBindingStatus{}, ErrRWAttemptInvalid
	}
	deployment, status, err := s.reserveBindingDecision(ctx, id, launch, core, decision)
	if err != nil || status.State != "" {
		return status, err
	}
	if s.applyBinding == nil {
		return RWBindingStatus{}, ErrRWDirectoryUnavailable
	}
	action := "confirm"
	if decision == "cancelled" {
		action = "cancel"
	}
	remote, err := s.applyBinding(ctx, deployment, attemptID, coreUUID, action)
	if err != nil {
		return RWBindingStatus{}, err
	}
	if remote != decision && remote != "conflict" && remote != "expired" {
		return RWBindingStatus{}, ErrRWDirectoryUnavailable
	}
	// The same signed-in caller may repeat a reserved decision if the remote
	// response or this write was lost. Never finalize before Cascade replies.
	result, err := s.db.ExecContext(ctx, `UPDATE rw_connection_attempts SET binding_state = ?
		WHERE attempt_id = ? AND binding_decision_intent = ? AND binding_state = 'pending'
		  AND purge_at > UTC_TIMESTAMP(6)`, remote, id, decision)
	if err != nil {
		return RWBindingStatus{}, err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return RWBindingStatus{}, err
	}
	if n == 0 {
		var recorded string
		if err := s.db.QueryRowContext(ctx, `SELECT binding_state FROM rw_connection_attempts
			WHERE attempt_id = ? AND binding_decision_intent = ? AND purge_at > UTC_TIMESTAMP(6)`,
			id, decision).Scan(&recorded); err != nil || recorded != remote {
			return RWBindingStatus{}, ErrRWAttemptConflict
		}
	}
	return RWBindingStatus{State: remote}, nil
}

func (s *RWAttemptStore) reserveBindingDecision(ctx context.Context, id, launch, core []byte, decision string) (string, RWBindingStatus, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", RWBindingStatus{}, err
	}
	defer tx.Rollback()
	var state, intent sql.NullString
	var deployment string
	var expired bool
	err = tx.QueryRowContext(ctx, `SELECT deployment, binding_state, binding_decision_intent,
		COALESCE(binding_expires_at <= UTC_TIMESTAMP(6), FALSE)
		FROM rw_connection_attempts WHERE attempt_id = ? AND launch_id = ? AND core_uuid = ?
		  AND purge_at > UTC_TIMESTAMP(6) FOR UPDATE`, id, launch, core).Scan(&deployment, &state, &intent, &expired)
	if errors.Is(err, sql.ErrNoRows) {
		return "", RWBindingStatus{}, ErrRWAttemptUnknown
	}
	if err != nil {
		return "", RWBindingStatus{}, err
	}
	if intent.Valid {
		if intent.String != decision {
			return "", RWBindingStatus{}, ErrRWAttemptConflict
		}
		switch state.String {
		case decision, "conflict", "expired":
			return "", RWBindingStatus{State: state.String}, tx.Commit()
		case "pending":
			// This action was reserved before the deadline. Cascade decides whether
			// it was applied in time; do not turn a lost reply into a local expiry.
			return deployment, RWBindingStatus{}, tx.Commit()
		default:
			return "", RWBindingStatus{}, ErrRWAttemptConflict
		}
	}
	if state.Valid && state.String == "pending" && expired {
		if _, err := tx.ExecContext(ctx, `UPDATE rw_connection_attempts SET binding_state = 'expired'
			WHERE attempt_id = ? AND binding_state = 'pending'`, id); err != nil {
			return "", RWBindingStatus{}, err
		}
		if err := tx.Commit(); err != nil {
			return "", RWBindingStatus{}, err
		}
		return "", RWBindingStatus{State: "expired"}, ErrRWAttemptExpired
	}
	if state.String != "pending" {
		return "", RWBindingStatus{}, ErrRWAttemptConflict
	}
	return deployment, RWBindingStatus{}, rwTransition(ctx, tx, `UPDATE rw_connection_attempts
		SET binding_decision_intent = ? WHERE attempt_id = ? AND binding_state = 'pending'
		  AND binding_expires_at > UTC_TIMESTAMP(6)`, decision, id)
}

func rwTransition(ctx context.Context, tx *sql.Tx, query string, params ...any) error {
	result, err := tx.ExecContext(ctx, query, params...)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrRWAttemptExpired
	}
	return tx.Commit()
}

func rwAttemptBytes(key RWAttemptKey) (id []byte, hash [32]byte, connection []byte, ok bool) {
	id, challenge, connection := rwOpaqueBytes(key.ID), rwOpaqueBytes(key.Challenge), rwOpaqueBytes(key.Connection)
	return id, sha256.Sum256(challenge), connection, id != nil && challenge != nil && connection != nil
}

func rwSelectionPrevious(s RWSelection) ([]byte, bool) {
	previous := rwOpaqueBytes(s.Previous)
	return previous, rwLobbyID.MatchString(s.Lobby) && validRWHost(s.Host) && s.Port > 0 && s.Port <= 65535 &&
		(s.Previous == "" || previous != nil)
}

func rwOpaqueBytes(value string) []byte {
	if len(value) != 43 {
		return nil
	}
	data, err := base64.RawURLEncoding.Strict().DecodeString(value)
	if err != nil || len(data) != 32 {
		return nil
	}
	return data
}
