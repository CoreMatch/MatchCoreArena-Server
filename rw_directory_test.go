package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"MatchCoreArena-Server/api/handler"
	"MatchCoreArena-Server/api/middleware"
	"MatchCoreArena-Server/config"
	"MatchCoreArena-Server/internal/metrics"
	"MatchCoreArena-Server/internal/service"

	"github.com/gin-gonic/gin"
)

func TestConfigureRWDirectoryBuildsInboundAndOutboundCredentials(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer server.Close()
	t.Setenv("MCA_RW_CASCADE_A_SECRET", "fixture-secret")
	cfg := &config.RWConfig{
		Issuer:          server.URL,
		ServiceResource: server.URL + "/arena-rw",
		Sources: []config.RWCascadeSource{{
			Deployment: "cascade-a", Backend: "avalon-a", ID: "arena-a", Label: "Arena",
			Host: "arena.example.invalid", Port: 5123, Version: 176,
			Management: server.URL, Resource: server.URL + "/cascade-rw",
			ClientID: "arena-to-cascade-a", SecretEnv: "MCA_RW_CASCADE_A_SECRET",
			CascadeClientID: "cascade-a-service",
		}},
	}
	directory, poll, verifier, sources, apply, err := configureRWDirectory(cfg, "arena-verifier", "verifier-secret")
	if err != nil {
		t.Fatal(err)
	}
	if directory == nil || poll == nil || verifier == nil || apply == nil || len(sources) != 1 ||
		sources[0].Deployment != "cascade-a" || sources[0].ClientID != "cascade-a-service" {
		t.Fatalf("incomplete RW runtime: directory=%v poll=%v verifier=%v sources=%+v", directory, poll != nil, verifier != nil, sources)
	}
	if _, err := apply(t.Context(), "unconfigured", "attempt", "core", "confirm"); err == nil {
		t.Fatal("unconfigured deployment accepted a binding decision")
	}
}

func TestConfigureRWDirectoryRemainsDisabledWithoutConfig(t *testing.T) {
	directory, poll, verifier, sources, apply, err := configureRWDirectory(nil, "", "")
	if err != nil || directory != nil || poll != nil || verifier != nil || sources != nil || apply != nil {
		t.Fatalf("RW defaults enabled unexpectedly: directory=%v poll=%v verifier=%v sources=%v err=%v",
			directory, poll != nil, verifier != nil, sources, err)
	}
}

func TestConfigureRWDirectoryServesExplicitEmptySnapshotWithoutAdmission(t *testing.T) {
	directory, poll, verifier, sources, apply, err := configureRWDirectory(&config.RWConfig{}, "", "")
	if err != nil || directory == nil || poll != nil || verifier != nil || len(sources) != 0 || apply != nil {
		t.Fatalf("empty config should only enable directory reads: directory=%v poll=%t verifier=%t sources=%v apply=%t err=%v",
			directory, poll != nil, verifier != nil, sources, apply != nil, err)
	}
	router := gin.New()
	router.Use(middleware.RequestID())
	router.GET("/api/rw/lobbies", handler.RWLobbies(directory))
	response := httptest.NewRecorder()
	readMetric := metrics.RWDirectoryReadPrefix + "empty"
	before := metrics.Default.Snapshot()[readMetric]
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/rw/lobbies", nil))
	var envelope struct {
		Success bool               `json:"success"`
		Data    service.RWSnapshot `json:"data"`
		Meta    struct {
			RequestID string `json:"request_id"`
		} `json:"meta"`
	}
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &envelope) != nil {
		t.Fatalf("expected empty snapshot success: status=%d body=%s", response.Code, response.Body)
	}
	snapshot := envelope.Data
	if !envelope.Success || envelope.Meta.RequestID == "" || snapshot.Lobbies == nil || len(snapshot.Lobbies) != 0 ||
		snapshot.ObservedAt.IsZero() || snapshot.ExpiresAt.Sub(snapshot.ObservedAt) != 15*time.Second {
		t.Fatalf("invalid empty snapshot: %s", response.Body)
	}
	if metrics.Default.Snapshot()[readMetric] != before+1 {
		t.Fatal("successful empty read was not recorded separately from unavailable reads")
	}
}
