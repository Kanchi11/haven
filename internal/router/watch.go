package router

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"time"
)

// Watch keeps table in step with the control plane at controlPlane (for
// example http://127.0.0.1:8090) until ctx ends.
//
// It long-polls GET /v1/routes: each request waits on the server until the
// routes change, so updates arrive within milliseconds without busy polling.
// If the control plane is down, the router keeps serving the last table it
// had ("fail static") and retries with backoff; apps stay reachable.
//
// token is the internal token; onChange, if set, runs after every update (the
// gate uses it to forget cached permission answers).
func Watch(ctx context.Context, controlPlane, token string, table *Table, log *slog.Logger, onChange func()) {
	client := &http.Client{Timeout: 40 * time.Second} // longer than the server's 25 s hold
	var epoch string
	var version uint64
	delay := time.Second
	for ctx.Err() == nil {
		u := fmt.Sprintf("%s/v1/routes?epoch=%s&after=%d", controlPlane, url.QueryEscape(epoch), version)
		asked := time.Now()
		next, err := fetchRoutes(ctx, client, u, token)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			log.Warn("control plane unreachable; keeping current routes", "err", err, "retry_in", delay)
			select {
			case <-ctx.Done():
				return
			case <-time.After(delay):
			}
			delay = min(delay*2, 10*time.Second)
			continue
		}
		delay = time.Second
		if next.Epoch == epoch && next.Version == version {
			// The long poll ended with no change. A server that answers at
			// once instead of holding the request must not make us spin.
			if time.Since(asked) < time.Second {
				select {
				case <-ctx.Done():
					return
				case <-time.After(time.Second):
				}
			}
			continue
		}
		routes := make(map[string][]*url.URL, len(next.Routes))
		for host, backends := range next.Routes {
			for _, backend := range backends {
				if b, err := url.Parse(backend); err == nil {
					routes[host] = append(routes[host], b)
				}
			}
		}
		if err := table.ReplaceAll(routes, next.Asleep); err != nil {
			log.Warn("some routes were invalid", "err", err)
		}
		epoch, version = next.Epoch, next.Version
		if onChange != nil {
			onChange()
		}
		log.Info("routes updated", "version", version, "routes", table.Len())
	}
}

type routesResponse struct {
	Epoch   string              `json:"epoch"`
	Version uint64              `json:"version"`
	Routes  map[string][]string `json:"routes"` // host -> running copies
	Asleep  []string            `json:"asleep"` // hosts of apps scaled to zero
}

func fetchRoutes(ctx context.Context, client *http.Client, u, token string) (routesResponse, error) {
	var out routesResponse
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return out, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.Do(req)
	if err != nil {
		return out, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return out, fmt.Errorf("status %s", resp.Status)
	}
	return out, json.NewDecoder(resp.Body).Decode(&out)
}
