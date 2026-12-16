package service

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"MatchCoreArena-Server/internal/metrics"
)

func TestRWDirectorySnapshot(t *testing.T) {
	before := metrics.Default.Snapshot()
	now := time.Now().UTC()
	a := RWDirectorySource{"cascade-a", "backend-a", "arena-a", "Lobby A", "a.example.invalid", 5123, 176}
	b := RWDirectorySource{"cascade-b", "backend-b", "arena-b", "Lobby B", "b.example.invalid", 5123, 176}
	d, err := NewRWDirectory([]RWDirectorySource{a, b})
	if err != nil {
		t.Fatal(err)
	}
	projection := func(source RWDirectorySource, age time.Duration) RWProjection {
		return RWProjection{
			Deployment: source.Deployment, Backend: source.Backend, Lobby: source.ID, Generation: "private-generation",
			ObservedAt: now.Add(-age), ReceivedAt: now, Players: 3, Capacity: 10,
			State: "open", Enhanced: true, TransferPorts: []int{},
		}
	}
	check := func(n int, oldest time.Duration) {
		t.Helper()
		got, err := d.Snapshot(now)
		if err != nil || len(got.Lobbies) != n || !got.ObservedAt.Equal(now.Add(-oldest)) ||
			!got.ExpiresAt.Equal(now.Add(rwObservationTTL-oldest)) {
			t.Fatalf("unexpected snapshot: %+v, %v", got, err)
		}
		raw, err := json.Marshal(got)
		if err != nil || strings.Contains(string(raw), "private-") || strings.Contains(string(raw), "backend-") ||
			strings.Contains(string(raw), "cascade-") || strings.Contains(string(raw), `"lobbies":null`) {
			t.Fatalf("unexpected public fields: %s, %v", raw, err)
		}
	}
	first := projection(a, 2*time.Second)
	second := projection(b, time.Second)
	d.record(a, first, nil, now)
	d.record(b, second, nil, now)
	check(2, 2*time.Second)
	d.record(a, first, errors.New("transport unavailable"), now)
	check(1, time.Second)
	second.State, second.Players = "full", 10
	d.record(b, second, nil, now)
	check(0, time.Second)
	first.Enhanced = false
	d.record(a, first, nil, now)
	check(0, 2*time.Second)
	if _, err := d.Snapshot(now.Add(14 * time.Second)); !errors.Is(err, ErrRWDirectoryUnavailable) {
		t.Fatalf("expired observations accepted: %v", err)
	}
	first.Backend = b.Backend
	d.record(a, first, nil, now)
	second.TransferPorts = []int{5124, 5124}
	d.record(b, second, nil, now)
	if _, err := d.Snapshot(now); !errors.Is(err, ErrRWDirectoryUnavailable) {
		t.Fatalf("invalid projections accepted: %v", err)
	}
	d.record(a, projection(a, rwObservationTTL), nil, now)
	after := metrics.Default.Snapshot()
	for outcome, want := range map[string]int64{"fresh": 4, "unavailable": 1, "invalid": 2, "stale": 1} {
		key := metrics.RWDirectoryPollPrefix + outcome
		if got := after[key] - before[key]; got != want {
			t.Errorf("%s increased by %d, want %d", key, got, want)
		}
	}
}

func TestRWDirectoryRejectsInvalidSources(t *testing.T) {
	for _, change := range []func(*RWDirectorySource){
		func(s *RWDirectorySource) { s.Port = 0 },
		func(s *RWDirectorySource) { s.Version = 177 },
		func(s *RWDirectorySource) { s.Host = "127.0.0.1" },
		func(s *RWDirectorySource) { s.Host = "service.localhost" },
		func(s *RWDirectorySource) { s.Host = "1.2.3.4" },
		func(s *RWDirectorySource) { s.Label = "join,now" },
		func(s *RWDirectorySource) { s.Label = "https://anything" },
		func(s *RWDirectorySource) { s.Label = strings.Repeat("\U0001f600", 8) },
	} {
		row := RWDirectorySource{"cascade-a", "backend-a", "arena-a", "Lobby A", "a.example.invalid", 5123, 176}
		change(&row)
		if _, err := NewRWDirectory([]RWDirectorySource{row}); err == nil {
			t.Errorf("invalid source accepted: %+v", row)
		}
	}
	a := RWDirectorySource{"a", "backend-a", "arena-a", "Lobby A", "a.example.invalid", 5123, 176}
	b := RWDirectorySource{"b", "backend-b", "arena-b", "Lobby B", "a.example.invalid", 5123, 176}
	if _, err := NewRWDirectory([]RWDirectorySource{a, b}); err == nil {
		t.Fatal("duplicate public endpoint accepted")
	}
}

func TestRWTransferUsesOnlyFreshPrivatePorts(t *testing.T) {
	now := time.Now().UTC()
	source := RWDirectorySource{"cascade-a", "backend-a", "arena-a", "Lobby A", "a.example.invalid", 5123, 176}
	d, err := NewRWDirectory([]RWDirectorySource{source})
	if err != nil {
		t.Fatal(err)
	}
	projection := RWProjection{
		Deployment: source.Deployment, Backend: source.Backend, Lobby: source.ID, Generation: "generation",
		ObservedAt: now, ReceivedAt: now, Players: 1, Capacity: 10, State: "open", Enhanced: true,
		TransferPorts: []int{5123, 5124},
	}
	d.record(source, projection, nil, now)
	selection := RWSelection{Lobby: source.ID, Host: source.Host, Port: 5124, Previous: "previous"}
	if !d.AllowsTransfer(source.Deployment, selection, now) {
		t.Fatal("fresh configured jump port was rejected")
	}
	selection.Port = 5123
	if !d.AllowsTransfer(source.Deployment, selection, now) {
		t.Fatal("advertised return port was rejected")
	}
	if d.AllowsTransfer("wrong-deployment", selection, now) ||
		d.AllowsTransfer(source.Deployment, selection, now.Add(rwObservationTTL)) {
		t.Fatal("wrong deployment or expired projection allowed a transfer")
	}
	for _, edit := range []func(*RWSelection){
		func(s *RWSelection) { s.Host = "other.example.invalid" },
		func(s *RWSelection) { s.Lobby = "other" },
		func(s *RWSelection) { s.Port = 5125 },
		func(s *RWSelection) { s.Previous = "" },
	} {
		rejected := selection
		edit(&rejected)
		if d.AllowsTransfer(source.Deployment, rejected, now) {
			t.Fatalf("accepted out-of-scope transfer: %+v", rejected)
		}
	}
	projection.State = "closed"
	d.record(source, projection, nil, now)
	snapshot, err := d.Snapshot(now)
	if err != nil || len(snapshot.Lobbies) != 0 {
		t.Fatalf("withdrawn lobby should yield a valid empty directory, got %+v (%v)", snapshot, err)
	}
	if !d.AllowsTransfer(source.Deployment, selection, now) {
		t.Fatal("withdrawal blocked a previously admitted connection from transferring")
	}
	projection.Enhanced = false
	projection.TransferPorts = []int{}
	d.record(source, projection, nil, now)
	if d.AllowsTransfer(source.Deployment, selection, now) {
		t.Fatal("disabled projection allowed a transfer")
	}
}
