package main

import (
	"context"
	"errors"
	"os"

	"MatchCoreArena-Server/api/handler"
	"MatchCoreArena-Server/config"
	"MatchCoreArena-Server/internal/auth"
	"MatchCoreArena-Server/internal/service"
)

func configureRWDirectory(cfg *config.RWConfig, verifierClientID, verifierSecret string) (
	*service.RWDirectory, func(context.Context), *auth.RWServiceVerifier, []handler.RWServiceSource, error,
) {
	if cfg == nil {
		return nil, nil, nil, nil, nil
	}
	sources := make([]service.RWDirectorySource, 0, len(cfg.Sources))
	authorizationSources := make([]handler.RWServiceSource, 0, len(cfg.Sources))
	for _, s := range cfg.Sources {
		sources = append(sources, service.RWDirectorySource{
			Deployment: s.Deployment, Backend: s.Backend, ID: s.ID, Label: s.Label,
			Host: s.Host, Port: s.Port, Version: s.Version,
		})
		authorizationSources = append(authorizationSources, handler.RWServiceSource{
			Deployment: s.Deployment, ClientID: s.CascadeClientID, LobbyID: s.ID, Label: s.Label,
			Host: s.Host, Port: s.Port,
		})
	}
	directory, err := service.NewRWDirectory(sources)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	verifier, err := auth.NewRWServiceVerifier(cfg.Issuer, cfg.ServiceResource, verifierClientID, verifierSecret)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	clients := make(map[string]*service.RWProjectionClient, len(sources))
	clientIDs, cascadeIDs, resources, secretVars := map[string]bool{}, map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, s := range cfg.Sources {
		if clientIDs[s.ClientID] || cascadeIDs[s.CascadeClientID] || s.CascadeClientID == "" ||
			resources[s.Resource] || secretVars[s.SecretEnv] {
			return nil, nil, nil, nil, errors.New("RW sources must use distinct configured Arena and Cascade clients, resources and secret variables")
		}
		clientIDs[s.ClientID], cascadeIDs[s.CascadeClientID], resources[s.Resource], secretVars[s.SecretEnv] = true, true, true, true
		client, err := service.NewRWProjectionClient(cfg.Issuer, s.Management, s.Resource, s.ClientID, os.Getenv(s.SecretEnv))
		if err != nil {
			return nil, nil, nil, nil, err
		}
		clients[s.ID] = client
	}
	return directory, func(ctx context.Context) {
		directory.Run(ctx, func(ctx context.Context, source service.RWDirectorySource) (service.RWProjection, error) {
			return clients[source.ID].Fetch(ctx)
		})
	}, verifier, authorizationSources, nil
}
