package service

import (
	"context"
	"errors"
	"net"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"MatchCoreArena-Server/internal/metrics"
)

const rwObservationTTL = 15 * time.Second

var ErrRWDirectoryUnavailable = errors.New("RW lobby observations unavailable")

type RWDirectorySource struct {
	Deployment, Backend, ID, Label, Host string
	Port, Version                        int
}

type RWProjection struct {
	Deployment    string    `json:"deployment_id"`
	Backend       string    `json:"backend_id"`
	Lobby         string    `json:"lobby_id"`
	Generation    string    `json:"generation"`
	ObservedAt    time.Time `json:"observed_at"`
	ReceivedAt    time.Time `json:"received_at"`
	Players       int       `json:"players"`
	Capacity      int       `json:"capacity"`
	State         string    `json:"state"`
	Enhanced      bool      `json:"enhanced"`
	TransferPorts []int     `json:"transfer_ports"`
}

type RWLobby struct {
	ID       string `json:"id"`
	Label    string `json:"label"`
	Host     string `json:"host"`
	Port     int    `json:"port"`
	Players  int    `json:"players"`
	Capacity int    `json:"capacity"`
	Version  int    `json:"game_version"`
}

type RWSnapshot struct {
	ObservedAt time.Time `json:"observed_at"`
	ExpiresAt  time.Time `json:"expires_at"`
	Lobbies    []RWLobby `json:"lobbies"`
}

type RWDirectory struct {
	sources []RWDirectorySource
	mu      sync.RWMutex
	latest  map[string]RWProjection
}

var (
	rwLobbyID = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
	rwDNSPart = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)
)

func NewRWDirectory(sources []RWDirectorySource) (*RWDirectory, error) {
	if len(sources) > 64 {
		return nil, errors.New("RW directory permits at most 64 sources")
	}
	ids, labels, endpoints, deployments := map[string]bool{}, map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, source := range sources {
		endpoint := net.JoinHostPort(source.Host, strconv.Itoa(source.Port))
		label := strings.ToLower(source.Label)
		if len(source.Deployment) == 0 || len(source.Deployment) > 64 || len(source.Backend) == 0 || len(source.Backend) > 64 ||
			!rwLobbyID.MatchString(source.ID) || !validRWLabel(source.Label) || !validRWHost(source.Host) ||
			source.Port < 1 || source.Port > 65535 || source.Version != 176 ||
			ids[source.ID] || labels[label] || endpoints[endpoint] || deployments[source.Deployment] {
			return nil, errors.New("invalid or duplicate RW directory source")
		}
		ids[source.ID], labels[label], endpoints[endpoint], deployments[source.Deployment] = true, true, true, true
	}
	return &RWDirectory{sources: slices.Clone(sources), latest: make(map[string]RWProjection)}, nil
}

func validRWLabel(label string) bool {
	return utf8.ValidString(label) && strings.TrimSpace(label) == label && len(label) > 0 &&
		len(utf16.Encode([]rune(label))) <= 15 && !strings.ContainsAny(label, ",<>:/\\&") &&
		!strings.ContainsFunc(label, unicode.IsControl)
}

func validRWHost(host string) bool {
	if len(host) > 253 || !strings.Contains(host, ".") || net.ParseIP(host) != nil {
		return false
	}
	parts := strings.Split(host, ".")
	return !strings.HasSuffix(host, ".localhost") && !strings.HasSuffix(host, ".local") &&
		strings.ContainsAny(parts[len(parts)-1], "abcdefghijklmnopqrstuvwxyz") &&
		!slices.ContainsFunc(parts, func(part string) bool { return !rwDNSPart.MatchString(part) })
}

// Run polls each source independently. It blocks until the context is canceled
// and must be called once for the directory's lifetime.
func (d *RWDirectory) Run(ctx context.Context, fetch func(context.Context, RWDirectorySource) (RWProjection, error)) {
	var workers sync.WaitGroup
	for _, source := range d.sources {
		workers.Go(func() {
			ticker := time.NewTicker(5 * time.Second)
			defer ticker.Stop()
			for ctx.Err() == nil {
				pollCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
				projection, err := fetch(pollCtx, source)
				cancel()
				d.record(source, projection, err, time.Now().UTC())
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
				}
			}
		})
	}
	workers.Wait()
}

func (d *RWDirectory) record(source RWDirectorySource, p RWProjection, err error, now time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	switch {
	case err != nil:
		metrics.Default.Inc(metrics.RWDirectoryPollPrefix+"unavailable", 1)
	case !p.ObservedAt.IsZero() && !p.ObservedAt.After(now) && !freshRWObservation(p.ObservedAt, now):
		metrics.Default.Inc(metrics.RWDirectoryPollPrefix+"stale", 1)
	case !validRWProjection(source, p, now):
		metrics.Default.Inc(metrics.RWDirectoryPollPrefix+"invalid", 1)
	default:
		metrics.Default.Inc(metrics.RWDirectoryPollPrefix+"fresh", 1)
		p.TransferPorts = slices.Clone(p.TransferPorts)
		d.latest[source.ID] = p
		return
	}
	delete(d.latest, source.ID)
}

func validRWProjection(source RWDirectorySource, p RWProjection, now time.Time) bool {
	if p.Deployment != source.Deployment || p.Backend != source.Backend || p.Lobby != source.ID ||
		p.Generation == "" || len(p.Generation) > 128 || p.Capacity < 1 || p.Players < 0 ||
		p.ObservedAt.After(p.ReceivedAt) || p.ReceivedAt.After(now) ||
		!freshRWObservation(p.ObservedAt, now) || len(p.TransferPorts) > 64 || p.TransferPorts == nil {
		return false
	}
	ports := make(map[int]bool, len(p.TransferPorts))
	for _, port := range p.TransferPorts {
		if port < 1 || port > 65535 || ports[port] {
			return false
		}
		ports[port] = true
	}
	switch p.State {
	case "open":
		return p.Players < p.Capacity
	case "full":
		return p.Players >= p.Capacity
	case "in_game", "closed":
		return true
	default:
		return false
	}
}

func freshRWObservation(observed, now time.Time) bool {
	return !observed.IsZero() && !observed.After(now) && now.Sub(observed) < rwObservationTTL
}

// AllowsTransfer uses the private, authenticated projection rather than the
// public lobby snapshot or the application's claimed list of destinations.
func (d *RWDirectory) AllowsTransfer(deployment string, selection RWSelection, now time.Time) bool {
	if selection.Previous == "" {
		return false
	}
	d.mu.RLock()
	defer d.mu.RUnlock()
	for _, source := range d.sources {
		if source.Deployment != deployment || source.ID != selection.Lobby || source.Host != selection.Host {
			continue
		}
		p, ok := d.latest[source.ID]
		return ok && p.Enhanced && freshRWObservation(p.ObservedAt, now) && !p.ReceivedAt.After(now) &&
			slices.Contains(p.TransferPorts, selection.Port)
	}
	return false
}

func (d *RWDirectory) Snapshot(now time.Time) (RWSnapshot, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	snapshot := RWSnapshot{Lobbies: []RWLobby{}}
	if len(d.sources) == 0 {
		snapshot.ObservedAt = now.UTC()
		snapshot.ExpiresAt = snapshot.ObservedAt.Add(rwObservationTTL)
		return snapshot, nil
	}
	var oldestAvailable time.Time
	for _, source := range d.sources {
		p, ok := d.latest[source.ID]
		if !ok || !freshRWObservation(p.ObservedAt, now) || p.ReceivedAt.After(now) {
			continue
		}
		oldestAvailable = oldestRWTime(oldestAvailable, p.ObservedAt)
		if !p.Enhanced || p.State != "open" {
			continue
		}
		snapshot.ObservedAt = oldestRWTime(snapshot.ObservedAt, p.ObservedAt)
		snapshot.Lobbies = append(snapshot.Lobbies, RWLobby{
			ID: source.ID, Label: source.Label, Host: source.Host, Port: source.Port, Version: source.Version,
			Players: p.Players, Capacity: p.Capacity,
		})
	}
	if oldestAvailable.IsZero() {
		return RWSnapshot{}, ErrRWDirectoryUnavailable
	}
	if snapshot.ObservedAt.IsZero() {
		snapshot.ObservedAt = oldestAvailable
	}
	snapshot.ObservedAt = snapshot.ObservedAt.UTC()
	snapshot.ExpiresAt = snapshot.ObservedAt.Add(rwObservationTTL)
	return snapshot, nil
}

func oldestRWTime(a, b time.Time) time.Time {
	if a.IsZero() || b.Before(a) {
		return b
	}
	return a
}
