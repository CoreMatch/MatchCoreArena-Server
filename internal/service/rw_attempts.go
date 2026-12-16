package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"

	"github.com/go-sql-driver/mysql"
)

var (
	ErrRWAttemptInvalid  = errors.New("invalid RW attempt input")
	ErrRWAttemptUnknown  = errors.New("unknown RW attempt")
	ErrRWAttemptExpired  = errors.New("expired RW attempt")
	ErrRWAttemptConflict = errors.New("conflicting RW attempt")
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

type RWAttemptStore struct {
	db *sql.DB
}

func NewRWAttemptStore(db *sql.DB) *RWAttemptStore { return &RWAttemptStore{db: db} }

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
	var state, deployment string
	var storedCore, storedLaunch []byte
	var expired bool
	err = tx.QueryRowContext(ctx, `SELECT state, deployment, core_uuid, launch_id,
		expires_at <= UTC_TIMESTAMP(6) FROM rw_connection_attempts
		WHERE attempt_id = ? AND challenge_hash = ? AND lobby_id = ? AND host = ? AND port = ?
		  AND previous_attempt_id <=> ? FOR UPDATE`,
		id, hash[:], destination.Lobby, destination.Host, destination.Port, previous).
		Scan(&state, &deployment, &storedCore, &storedLaunch, &expired)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrRWAttemptUnknown
	}
	if err != nil {
		return err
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
