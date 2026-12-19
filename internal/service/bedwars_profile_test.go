package service_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	sqlmock "github.com/DATA-DOG/go-sqlmock"

	"MatchCoreArena-Server/config"
	"MatchCoreArena-Server/internal/apperr"
	"MatchCoreArena-Server/internal/auth"
	"MatchCoreArena-Server/internal/service"
)

const (
	coreAlice = "70000000000040008000000000000007"
	coreBob   = "80000000000040008000000000000008"
	profileA  = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	profileB  = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	profileC  = "cccccccccccccccccccccccccccccccc"
)

type profileOwnerStub struct {
	mu     sync.Mutex
	owners map[string]string
	uids   map[string]int64
}

func (p *profileOwnerStub) setOwner(profile, core string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if core == "" {
		delete(p.owners, profile)
		return
	}
	p.owners[profile] = core
}

func (p *profileOwnerStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.URL.Path == "/status" {
		w.WriteHeader(http.StatusOK)
		return
	}
	if r.URL.Path == "/oauth/token" {
		_, _ = w.Write([]byte(`{"success":true,"data":{"access_token":"svc-token","expires_in":3600},"access_token":"svc-token","expires_in":3600}`))
		return
	}
	if strings.HasPrefix(r.URL.Path, "/yggdrasil-api/admin/profile-owner/") {
		if r.Header.Get("Authorization") != "Bearer svc-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		profile := strings.TrimPrefix(r.URL.Path, "/yggdrasil-api/admin/profile-owner/")
		p.mu.Lock()
		owner, ok := p.owners[profile]
		p.mu.Unlock()
		if !ok {
			_, _ = w.Write([]byte(`{"success":true,"data":{"core_uuid":null}}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{"core_uuid": owner}})
		return
	}
	if strings.HasPrefix(r.URL.Path, "/services/users/") {
		if r.Header.Get("Authorization") != "Bearer svc-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		uuid := strings.TrimPrefix(r.URL.Path, "/services/users/")
		p.mu.Lock()
		uid, ok := p.uids[uuid]
		p.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = fmt.Fprintf(w, `{"success":true,"data":{"uid":%d,"uuid":%q,"username":"player-%d"}}`, uid, uuid, uid)
		return
	}
	w.WriteHeader(http.StatusNotFound)
}

func newProfileAuth(t *testing.T) (*auth.Client, *profileOwnerStub) {
	t.Helper()
	stub := &profileOwnerStub{
		owners: map[string]string{profileA: coreAlice, profileB: coreBob, profileC: coreAlice},
		uids: map[string]int64{
			coreAlice: 7, coreBob: 8,
			"core-uuid-7": 7, "core-uuid-8": 8,
		},
	}
	srv := httptest.NewServer(stub)
	t.Cleanup(srv.Close)
	cli, err := auth.NewClient(srv.URL, "test-client", "svc-client-id", "svc-client-secret")
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	return cli, stub
}

func bedWarsMatchmakingConfig() config.MatchmakingConfig {
	cfg := testMatchmakingConfig()
	cfg.AssignmentTTLSeconds = 1800
	cfg.RoomReservationTTLSeconds = 1800
	cfg.Servers = []config.MatchServer{{
		Name: "sub-1", Host: "10.0.0.1", Port: 25501,
		Rooms: []config.RoomSpec{{Name: "room-small", Capacity: 2}},
	}}
	cfg.BedWars = &config.BedWarsConfig{
		PublicJoinTarget: config.JoinTargetConfig{Host: "public-velocity.example.com", Port: 25565},
		GameVersion:      "1.8.8",
	}
	return cfg
}

func expectActiveRoomRow(mock sqlmock.Sqlmock, groupID int64, profile string) {
	now := time.Now().Unix()
	mock.ExpectQuery(`SELECT g\.id, g\.match_type, g\.formed_at, b\.server_name, b\.room_name, gm\.team_id`).
		WithArgs(int64(7)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "match_type", "formed_at", "server", "room", "team", "profile_uuid",
			"state", "deadline", "db_time", "roster",
		}).AddRow(groupID, "1v1", "2026-12-19 10:00:00", "sub-1", "room-small", "A", profile,
			"waiting", now+300, now, 2))
}

func TestBedWarsJoinProfileBinding(t *testing.T) {
	t.Run("missing profile is rejected before database work", func(t *testing.T) {
		db, _, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		cli, _ := newProfileAuth(t)
		svc := service.NewMatchmakingService(db, bedWarsMatchmakingConfig(), cli, nil)

		_, err = svc.Join(t.Context(), 7, "1v1", nil, "")
		var ae *apperr.Error
		if !errors.As(err, &ae) || ae.Code != apperr.CodeMCABedWarsProfileRequired || ae.HTTPStatus() != http.StatusBadRequest {
			t.Fatalf("err = %v, want 400 mca_bedwars_profile_required", err)
		}
	})

	t.Run("foreign profile is rejected", func(t *testing.T) {
		db, _, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		cli, _ := newProfileAuth(t)
		svc := service.NewMatchmakingService(db, bedWarsMatchmakingConfig(), cli, nil)

		_, err = svc.Join(t.Context(), 7, "1v1", nil, profileB)
		var ae *apperr.Error
		if !errors.As(err, &ae) || ae.Code != apperr.CodeMCABedWarsProfileNotOwned || ae.HTTPStatus() != http.StatusForbidden {
			t.Fatalf("err = %v, want 403 mca_bedwars_profile_not_owned", err)
		}
	})

	t.Run("owned profile is snapshotted on the queue entry", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		cli, _ := newProfileAuth(t)
		svc := service.NewMatchmakingService(db, bedWarsMatchmakingConfig(), cli, nil)

		mock.ExpectQuery(`SELECT group_id FROM matchmaking_active_room_members WHERE user_uid = \?`).
			WithArgs(int64(7)).WillReturnRows(sqlmock.NewRows([]string{"group_id"}))
		mock.ExpectQuery(`SELECT party_id FROM matchmaking_party_members WHERE user_uid = \?`).
			WithArgs(int64(7)).WillReturnRows(sqlmock.NewRows([]string{"party_id"}))
		mock.ExpectQuery(`SELECT rank_score FROM users WHERE uid = \? AND deleted_at IS NULL`).
			WithArgs(int64(7)).WillReturnRows(sqlmock.NewRows([]string{"rank_score"}).AddRow(1500))
		mock.ExpectExec(`INSERT INTO matchmaking_queue`).
			WithArgs(int64(7), "1v1", 1500, nil, profileA).
			WillReturnResult(sqlmock.NewResult(1, 1))
		mock.ExpectQuery(`SELECT enqueued_at FROM matchmaking_queue WHERE user_uid = \?`).
			WithArgs(int64(7)).WillReturnRows(sqlmock.NewRows([]string{"enqueued_at"}).AddRow("2026-12-19 10:00:00"))

		entries, err := svc.Join(t.Context(), 7, "1v1", nil, profileA)
		if err != nil {
			t.Fatalf("Join: %v", err)
		}
		if len(entries) != 1 || entries[0].ProfileUUID != profileA {
			t.Fatalf("entries = %+v, want bound profile %s", entries, profileA)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})
}

func TestBedWarsAcceptInviteBindsProfile(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cli, _ := newProfileAuth(t)
	svc := service.NewMatchmakingService(db, bedWarsMatchmakingConfig(), cli, nil)

	mock.ExpectQuery(`SELECT inviter_uid, invitee_uid, match_type, status, expires_at FROM matchmaking_party_invites`).
		WithArgs(int64(42)).
		WillReturnRows(sqlmock.NewRows([]string{"inviter_uid", "invitee_uid", "match_type", "status", "expires_at"}).
			AddRow(7, 8, "2v2", "pending", "2099-01-01 00:00:00"))
	mock.ExpectExec(`UPDATE matchmaking_party_invites SET status`).
		WithArgs(service.InviteStatusAccepted, profileB, int64(42)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(`SELECT id, inviter_uid, invitee_uid, match_type, status`).
		WithArgs(int64(42)).
		WillReturnRows(sqlmock.NewRows(inviteRowColumns).
			AddRow(42, 7, 8, "2v2", "accepted", "2026-12-19 10:00:00", "2099-01-01 00:00:00", "2026-12-19 10:01:00", nil, profileB))

	inv, err := svc.AcceptInvite(t.Context(), 8, 42, profileB)
	if err != nil {
		t.Fatalf("AcceptInvite: %v", err)
	}
	if inv.ProfileUUID != profileB {
		t.Fatalf("invite profile = %q, want %q", inv.ProfileUUID, profileB)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestBedWarsPartyJoinRevalidatesInviteeProfile(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cli, _ := newProfileAuth(t)
	svc := service.NewMatchmakingService(db, bedWarsMatchmakingConfig(), cli, nil)

	// resolveUUID(core-uuid-7/core-uuid-8) is served by the fake Armorial.
	for _, uid := range []int64{7, 8} {
		mock.ExpectQuery(`SELECT group_id FROM matchmaking_active_room_members WHERE user_uid = \?`).
			WithArgs(uid).WillReturnRows(sqlmock.NewRows([]string{"group_id"}))
	}
	mock.ExpectQuery(`SELECT id, profile_uuid FROM matchmaking_party_invites`).
		WithArgs(int64(7), int64(8), "2v2", service.InviteStatusAccepted).
		WillReturnRows(sqlmock.NewRows([]string{"id", "profile_uuid"}).AddRow(42, profileB))
	for _, uid := range []int64{7, 8} {
		mock.ExpectQuery(`SELECT party_id FROM matchmaking_party_members WHERE user_uid = \?`).
			WithArgs(uid).WillReturnRows(sqlmock.NewRows([]string{"party_id"}))
	}
	mock.ExpectBegin()
	mock.ExpectExec(`INSERT INTO matchmaking_parties \(leader_uid, match_type\) VALUES \(\?, \?\)`).
		WithArgs(int64(7), "2v2").WillReturnResult(sqlmock.NewResult(5, 1))
	mock.ExpectExec(`INSERT INTO matchmaking_party_members \(party_id, user_uid\) VALUES \(\?, \?\)`).
		WithArgs(int64(5), int64(7)).WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectQuery(`SELECT rank_score FROM users WHERE uid = \? AND deleted_at IS NULL`).
		WithArgs(int64(7)).WillReturnRows(sqlmock.NewRows([]string{"rank_score"}).AddRow(1500))
	mock.ExpectExec(`INSERT INTO matchmaking_queue`).
		WithArgs(int64(7), "2v2", 1500, int64(5), profileA).WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectExec(`INSERT INTO matchmaking_party_members \(party_id, user_uid\) VALUES \(\?, \?\)`).
		WithArgs(int64(5), int64(8)).WillReturnResult(sqlmock.NewResult(2, 1))
	mock.ExpectQuery(`SELECT rank_score FROM users WHERE uid = \? AND deleted_at IS NULL`).
		WithArgs(int64(8)).WillReturnRows(sqlmock.NewRows([]string{"rank_score"}).AddRow(1600))
	mock.ExpectExec(`INSERT INTO matchmaking_queue`).
		WithArgs(int64(8), "2v2", 1600, int64(5), profileB).WillReturnResult(sqlmock.NewResult(2, 1))
	mock.ExpectExec(`UPDATE matchmaking_party_invites SET consumed_at`).
		WithArgs(int64(42)).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	entries, err := svc.Join(t.Context(), 7, "2v2", []string{"core-uuid-7", "core-uuid-8"}, profileA)
	if err != nil {
		t.Fatalf("Join: %v", err)
	}
	if len(entries) != 2 || entries[0].ProfileUUID != profileA || entries[1].ProfileUUID != profileB {
		t.Fatalf("entries = %+v, want distinct bound profiles", entries)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestBedWarsRejoinAndAssignmentUseBoundProfile(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cli, stub := newProfileAuth(t)
	svc := service.NewMatchmakingService(db, bedWarsMatchmakingConfig(), cli, nil)

	expectActiveRoomRow(mock, 99, profileA)
	assignment, err := svc.RejoinRoom(t.Context(), 7, 99)
	if err != nil {
		t.Fatalf("RejoinRoom: %v", err)
	}
	if assignment.ProfileUUID != profileA {
		t.Fatalf("rejoin profile = %q, want %q", assignment.ProfileUUID, profileA)
	}

	// Hyphenated UUID from the proxy/game server must normalize and match.
	hyphenated := "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	expectActiveRoomRow(mock, 99, profileA)
	asn, err := svc.AssignmentForProfile(t.Context(), hyphenated)
	if err != nil {
		t.Fatalf("AssignmentForProfile: %v", err)
	}
	if !asn.Assigned || asn.ProfileUUID != profileA {
		t.Fatalf("assignment = %+v, want assigned profile %s", asn, profileA)
	}

	// A different profile owned by the same Core account is not this seat.
	expectActiveRoomRow(mock, 99, profileA)
	asn, err = svc.AssignmentForProfile(t.Context(), profileC)
	if err != nil {
		t.Fatalf("AssignmentForProfile(other): %v", err)
	}
	if asn.Assigned {
		t.Fatalf("ordinary second profile received a reserved assignment: %+v", asn)
	}

	// Deleted/rebound profile makes rejoin fail closed with a stable code.
	stub.setOwner(profileA, "")
	expectActiveRoomRow(mock, 99, profileA)
	_, err = svc.RejoinRoom(t.Context(), 7, 99)
	var ae *apperr.Error
	if !errors.As(err, &ae) || ae.Code != apperr.CodeMCABedWarsProfileUnavailable || ae.HTTPStatus() != http.StatusConflict {
		t.Fatalf("err = %v, want 409 mca_bedwars_profile_unavailable", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestBedWarsRoomEventRejectsUnboundProfile(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	svc := service.NewMatchmakingService(db, bedWarsMatchmakingConfig(), nil, nil)

	mock.ExpectQuery(`SELECT user_uid, COALESCE\(profile_uuid, ''\) FROM matchmaking_group_members WHERE group_id = \?`).
		WithArgs(int64(99)).
		WillReturnRows(sqlmock.NewRows([]string{"user_uid", "profile_uuid"}).
			AddRow(7, profileA).AddRow(8, profileB))

	_, err = svc.RoomEvent(t.Context(), "sub-1", service.RoomEvent{
		GroupID: 99, Room: "room-small", EventID: "ac000000-0000-4000-8000-000000000001",
		Action: "presence", Present: []string{profileC},
	})
	var ae *apperr.Error
	if !errors.As(err, &ae) || ae.Code != apperr.CodeMCABedWarsProfileMismatch || ae.HTTPStatus() != http.StatusConflict {
		t.Fatalf("err = %v, want 409 mca_bedwars_profile_mismatch", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestBedWarsReportRejectsUnboundProfile(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	svc := service.NewMatchService(db, nil, nil, 2, true)

	mock.ExpectBegin()
	mock.ExpectQuery(`SELECT state, reset_confirmed FROM matchmaking_room_lifecycle`).
		WithArgs(int64(5)).
		WillReturnRows(sqlmock.NewRows([]string{"state", "reset_confirmed"}).AddRow("running", false))
	mock.ExpectQuery(`SELECT user_uid, COALESCE\(profile_uuid, ''\) FROM matchmaking_group_members WHERE group_id = \?`).
		WithArgs(int64(5)).
		WillReturnRows(sqlmock.NewRows([]string{"user_uid", "profile_uuid"}).
			AddRow(7, profileA).AddRow(8, profileB))
	expectCurrentSeason(mock)
	mock.ExpectRollback()

	_, _, err = svc.Report(t.Context(), -100, service.TeamReportInput{
		MatchType:          "1v1",
		MatchmakingGroupID: 5,
		Teams: []service.TeamInfo{
			{TeamID: "A", Result: service.ResultWin, InitialCount: 1, AliveCount: 1,
				Members: []service.ParticipantReport{{UUID: profileC}}},
			{TeamID: "B", Result: service.ResultLose, InitialCount: 1, AliveCount: 1,
				Members: []service.ParticipantReport{{UUID: profileB}}},
		},
		StartedAt:  "2026-12-19T10:00:00Z",
		FinishedAt: "2026-12-19T10:10:00Z",
	})
	var ae *apperr.Error
	if !errors.As(err, &ae) || ae.Code != apperr.CodeMCABedWarsProfileMismatch || ae.HTTPStatus() != http.StatusConflict {
		t.Fatalf("err = %v, want 409 mca_bedwars_profile_mismatch", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
