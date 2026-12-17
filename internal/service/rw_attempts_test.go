package service

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"os"
	"sync"
	"sync/atomic"
	"testing"

	"MatchCoreArena-Server/migrate"
)

func TestRWAttemptOpaqueEncoding(t *testing.T) {
	valid := rwAttemptFixture(1)
	if len(rwOpaqueBytes(valid)) != 32 || rwOpaqueBytes(valid+"=") != nil ||
		rwOpaqueBytes(valid[:42]+"B") != nil || rwOpaqueBytes(valid[:42]) != nil {
		t.Fatal("attempt identifiers must use canonical base64url")
	}
}

// Run against a disposable database using MCA_RW_TEST_MYSQL_DSN.
func TestRWAttemptTransactions(t *testing.T) {
	dsn := os.Getenv("MCA_RW_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("requires isolated MySQL/MariaDB database")
	}
	ctx := t.Context()
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := migrate.ApplyMigrations(ctx, db); err != nil {
		t.Fatal(err)
	}
	if err := migrate.ApplyMigrations(ctx, db); err != nil {
		t.Fatal(err)
	}
	var decisions int
	store := NewRWAttemptStore(db, func(_ context.Context, deployment, attempt, core, decision string) (string, error) {
		if deployment != "deployment-a" || attempt != rwAttemptFixture(1) ||
			core != "0123456789abcdef0123456789abcdef" || decision != "confirm" {
			t.Fatal("decision was not sent to its stored deployment and owner")
		}
		decisions++
		if decisions == 1 {
			return "", ErrRWDirectoryUnavailable
		}
		return "confirmed", nil
	})
	key := RWAttemptKey{ID: rwAttemptFixture(1), Challenge: rwAttemptFixture(2), Connection: rwAttemptFixture(3)}
	subject := RWGrant{CoreUUID: "0123456789abcdef0123456789abcdef", LaunchID: rwAttemptFixture(4)}
	dest := RWSelection{Lobby: "lobby-a", Host: "a.example.invalid", Port: 5123}
	if err := store.Register(ctx, "deployment-a", key, dest); err != nil {
		t.Fatal(err)
	}
	if err := store.Register(ctx, "deployment-a", key, dest); !errors.Is(err, ErrRWAttemptConflict) {
		t.Fatalf("duplicate should conflict: %v", err)
	}
	if got, err := store.Consume(ctx, "deployment-a", key); got != nil || err != nil {
		t.Fatalf("unapproved attempt did not stay pending: %v", err)
	}
	wrong := dest
	wrong.Port++
	if err := store.Approve(ctx, key.ID, key.Challenge, wrong, subject); !errors.Is(err, ErrRWSelectionInvalid) {
		t.Fatalf("selection mismatch was not rejected: %v", err)
	}
	if err := store.Approve(ctx, key.ID, key.Challenge, dest, subject); err != nil {
		t.Fatal(err)
	}
	labels := map[string]string{"lobby-a": "Arena"}
	status, err := store.BindingStatus(ctx, key.ID, subject.LaunchID, subject.CoreUUID, labels)
	if err != nil || status.State != "waiting" {
		t.Fatalf("approved attempt should remain in waiting binding state: %+v, %v", status, err)
	}
	if _, err := store.DecideBinding(ctx, key.ID, subject.LaunchID, subject.CoreUUID, "confirmed"); !errors.Is(err, ErrRWAttemptConflict) {
		t.Fatalf("decision before first-use submission should conflict: %v", err)
	}
	if _, err := store.Consume(ctx, "sibling", key); !errors.Is(err, ErrRWAttemptUnknown) {
		t.Fatalf("deployment mismatch was not rejected: %v", err)
	}
	var hits atomic.Int32
	var workers sync.WaitGroup
	for range 16 {
		workers.Go(func() {
			got, err := store.Consume(ctx, "deployment-a", key)
			switch {
			case err == nil && got != nil && *got == subject:
				hits.Add(1)
			case !errors.Is(err, ErrRWAttemptConflict):
				t.Errorf("unexpected consume outcome: %v", err)
			}
		})
	}
	workers.Wait()
	if hits.Load() != 1 {
		t.Fatalf("expected one successful consume, got %d", hits.Load())
	}
	if err := store.SubmitPendingBinding(ctx, "deployment-a", key, "game-identity-123456789", "Pilot"); err != nil {
		t.Fatal(err)
	}
	status, err = store.BindingStatus(ctx, key.ID, subject.LaunchID, subject.CoreUUID, labels)
	if err != nil || status.State != "pending" || status.GameName != "Pilot" || status.LobbyLabel != "Arena" ||
		status.IdentityRef != "game...6789" || status.ExpiresAt == "" {
		t.Fatalf("unexpected pending consent: %+v, %v", status, err)
	}
	if _, err := store.BindingStatus(ctx, key.ID, subject.LaunchID, "fedcba9876543210fedcba9876543210", labels); !errors.Is(err, ErrRWAttemptUnknown) {
		t.Fatalf("another account learned pending consent: %v", err)
	}
	if err := store.SubmitPendingBinding(ctx, "deployment-a", key, "game-identity-123456789", "Pilot"); err != nil {
		t.Fatalf("same pending association should be idempotent: %v", err)
	}
	retried, err := store.BindingStatus(ctx, key.ID, subject.LaunchID, subject.CoreUUID, labels)
	if err != nil || retried.ExpiresAt != status.ExpiresAt {
		t.Fatalf("idempotent retry extended binding deadline: before=%s after=%s err=%v", status.ExpiresAt, retried.ExpiresAt, err)
	}
	if _, err := store.DecideBinding(ctx, key.ID, subject.LaunchID, subject.CoreUUID, "confirmed"); !errors.Is(err, ErrRWDirectoryUnavailable) {
		t.Fatalf("lost Cascade reply did not fail closed: %v", err)
	}
	status, err = store.BindingStatus(ctx, key.ID, subject.LaunchID, subject.CoreUUID, labels)
	if err != nil || status.State != "pending" {
		t.Fatalf("uncertain decision was reported as terminal: %+v, %v", status, err)
	}
	if _, err := db.ExecContext(ctx, "UPDATE rw_connection_attempts SET binding_expires_at = UTC_TIMESTAMP(6) WHERE attempt_id = ?", rwOpaqueBytes(key.ID)); err != nil {
		t.Fatal(err)
	}
	status, err = store.BindingStatus(ctx, key.ID, subject.LaunchID, subject.CoreUUID, labels)
	if err != nil || status != (RWBindingStatus{State: "waiting"}) {
		t.Errorf("deadline should close consent without guessing an uncertain outcome: %+v, %v", status, err)
	}
	if _, err := store.DecideBinding(ctx, key.ID, subject.LaunchID, subject.CoreUUID, "cancelled"); !errors.Is(err, ErrRWAttemptConflict) {
		t.Errorf("uncertain confirmation reversal should conflict: %v", err)
	}
	status, err = store.DecideBinding(ctx, key.ID, subject.LaunchID, subject.CoreUUID, "confirmed")
	if err != nil || status.State != "confirmed" {
		t.Fatalf("exact confirmation replay after deadline failed: %+v, %v", status, err)
	}
	if status, err := store.DecideBinding(ctx, key.ID, subject.LaunchID, subject.CoreUUID, "confirmed"); err != nil || status.State != "confirmed" || decisions != 2 {
		t.Fatalf("recorded confirmation was not idempotent: %+v, %v; callbacks=%d", status, err, decisions)
	}
	if _, err := store.DecideBinding(ctx, key.ID, subject.LaunchID, subject.CoreUUID, "cancelled"); !errors.Is(err, ErrRWAttemptConflict) {
		t.Fatalf("decision reversal was accepted: %v", err)
	}
	if err := store.SubmitPendingBinding(ctx, "deployment-a", key, "different-game-uuid", "Pilot"); !errors.Is(err, ErrRWAttemptConflict) {
		t.Fatalf("competing identity overwrote pending association: %v", err)
	}
	if _, err := store.BindingStatus(ctx, key.ID, subject.LaunchID, "fedcba9876543210fedcba9876543210", labels); !errors.Is(err, ErrRWAttemptUnknown) {
		t.Fatalf("confirmed attempt leaked to a different account: %v", err)
	}
	unreserved := RWAttemptKey{ID: rwAttemptFixture(5), Challenge: rwAttemptFixture(6), Connection: rwAttemptFixture(7)}
	if err := store.Register(ctx, "deployment-a", unreserved, dest); err != nil {
		t.Fatal(err)
	}
	if err := store.Approve(ctx, unreserved.ID, unreserved.Challenge, dest, subject); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Consume(ctx, "deployment-a", unreserved); err != nil {
		t.Fatal(err)
	}
	if err := store.SubmitPendingBinding(ctx, "deployment-a", unreserved, "unreserved-game-id", "Pilot"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, "UPDATE rw_connection_attempts SET binding_expires_at = UTC_TIMESTAMP(6) WHERE attempt_id = ?", rwOpaqueBytes(unreserved.ID)); err != nil {
		t.Fatal(err)
	}
	if status, err := store.DecideBinding(ctx, unreserved.ID, subject.LaunchID, subject.CoreUUID, "confirmed"); !errors.Is(err, ErrRWAttemptExpired) || status.State != "expired" || decisions != 2 {
		t.Fatalf("expired attempt without a prior decision was dispatched: %+v, %v; callbacks=%d", status, err, decisions)
	}
	if _, err := db.ExecContext(ctx, "DELETE FROM rw_connection_attempts WHERE attempt_id = ?", rwOpaqueBytes(unreserved.ID)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, "UPDATE rw_connection_attempts SET expires_at = UTC_TIMESTAMP(6), purge_at = UTC_TIMESTAMP(6) WHERE attempt_id = ?", rwOpaqueBytes(key.ID)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Consume(ctx, "deployment-a", key); !errors.Is(err, ErrRWAttemptExpired) {
		t.Fatalf("attempt did not expire: %v", err)
	}
	if n, err := store.Purge(ctx); n != 1 || err != nil {
		t.Fatalf("purge count %d: %v", n, err)
	}
}

func rwAttemptFixture(b byte) string {
	return base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{b}, 32))
}
