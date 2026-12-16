package main

import (
	"context"
	"errors"
	"os"

	"MatchCoreArena-Server/config"
	"MatchCoreArena-Server/internal/service"
)

func configureRWDirectory(cfg *config.RWConfig) (*service.RWDirectory, func(context.Context), error) {
	if cfg == nil {
		return nil, nil, nil
	}
	sources := make([]service.RWDirectorySource, 0, len(cfg.Sources))
	for _, s := range cfg.Sources {
		sources = append(sources, service.RWDirectorySource{
			Deployment: s.Deployment, Backend: s.Backend, ID: s.ID, Label: s.Label,
			Host: s.Host, Port: s.Port, Version: s.Version,
		})
	}
	directory, err := service.NewRWDirectory(sources)
	if err != nil {
		return nil, nil, err
	}
	clients := make(map[string]*service.RWProjectionClient, len(sources))
	clientIDs, resources, secretVars := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, s := range cfg.Sources {
		if clientIDs[s.ClientID] || resources[s.Resource] || secretVars[s.SecretEnv] {
			return nil, nil, errors.New("RW sources must use distinct clients, resources and secret variables")
		}
		clientIDs[s.ClientID], resources[s.Resource], secretVars[s.SecretEnv] = true, true, true
		client, err := service.NewRWProjectionClient(cfg.Issuer, s.Management, s.Resource, s.ClientID, os.Getenv(s.SecretEnv))
		if err != nil {
			return nil, nil, err
		}
		clients[s.ID] = client
	}
	return directory, func(ctx context.Context) {
		directory.Run(ctx, func(ctx context.Context, source service.RWDirectorySource) (service.RWProjection, error) {
			return clients[source.ID].Fetch(ctx)
		})
	}, nil
}
