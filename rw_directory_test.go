package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"MatchCoreArena-Server/config"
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
