package router

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/Kanchi11/haven/internal/endpoints"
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
	WatchEndpoints(ctx, endpoints.MustParse(controlPlane), token, table, log, onChange)
}

// WatchEndpoints is Watch over several control planes, following the leader.
func WatchEndpoints(ctx context.Context, cps *endpoints.List, token string, table *Table, log *slog.Logger, onChange func()) {
	client := &http.Client{Timeout: 40 * time.Second} // longer than the server's 25 s hold
	var epoch string
	var version uint64
	delay := time.Second
	misses := 0 // control planes in a row that did not answer
	for ctx.Err() == nil {
		base := cps.Base()
		u := fmt.Sprintf("%s/v1/routes?epoch=%s&after=%d", base, url.QueryEscape(epoch), version)
		asked := time.Now()
		next, err := fetchRoutes(ctx, client, u, token)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			if endpoints.Unreachable(err) && cps.Len() > 1 {
				cps.Failed(base)
				misses++
				if misses < cps.Len() {
					log.Warn("control plane not answering; trying the next", "was", base, "now", cps.Base())
					continue // no wait: the next one may already lead
				}
				misses = 0 // tried every one: wait before the next round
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
		misses = 0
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
		canaries := map[string]Canary{}
		for host, c := range next.Canary {
			var bs []*url.URL
			for _, raw := range c.URLs {
				if b, err := url.Parse(raw); err == nil {
					bs = append(bs, b)
				}
			}
			canaries[host] = Canary{Backends: bs, Percent: c.Percent}
		}
		if err := table.ReplaceWithCanaries(routes, canaries, next.Asleep); err != nil {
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
	Canary  map[string]struct {
		URLs    []string `json:"urls"`
		Percent int      `json:"percent"`
	} `json:"canary"` // host -> a new release being tried on a share of requests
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
