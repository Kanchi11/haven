// Package router is Haven's edge router: it maps an app's hostname to the
// address where that app is running, and proxies requests to it.
//
// Later milestones add login and permission checks (M2) and waking sleeping
// apps (M4) in front of the proxy; this file holds the routing table.
package router

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"sync"
)

// ErrNoRoute is returned when no app is registered for a hostname.
var ErrNoRoute = errors.New("router: no app for this host")

// Table maps hostnames to pools of running app copies. It is safe for
// concurrent use: many requests read it at once while the control plane
// occasionally updates it, so reads take a shared lock and updates an
// exclusive one.
type Table struct {
	mu      sync.RWMutex
	routes  map[string]*Pool
	changed chan struct{} // closed and replaced on every update
}

// NewTable returns an empty routing table.
func NewTable() *Table {
	return &Table{routes: make(map[string]*Pool), changed: make(chan struct{})}
}

// Changed returns a channel closed at the next update, so a request held
// while its app wakes up notices the moment a copy is ready.
func (t *Table) Changed() <-chan struct{} {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.changed
}

func (t *Table) notifyLocked() {
	close(t.changed)
	t.changed = make(chan struct{})
}

func validBackend(u *url.URL) error {
	if u == nil || u.Scheme == "" || u.Host == "" {
		return errors.New("router: backend must be an absolute URL")
	}
	return nil
}

// Set points host at backends, replacing any earlier route for that host.
func (t *Table) Set(host string, backends ...*url.URL) error {
	h, err := normalizeHost(host)
	if err != nil {
		return err
	}
	if len(backends) == 0 {
		return errors.New("router: no backends")
	}
	for _, b := range backends {
		if err := validBackend(b); err != nil {
			return err
		}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.routes[h] = NewPool(backends...)
	t.notifyLocked()
	return nil
}

// Delete removes the route for host, if any.
func (t *Table) Delete(host string) {
	h, err := normalizeHost(host)
	if err != nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.routes, h)
	t.notifyLocked()
}

// Lookup returns the pool for host. The host may include a port, as in a
// request's Host header ("app.localhost:8080"); the port is ignored.
func (t *Table) Lookup(host string) (*Pool, error) {
	h, err := normalizeHost(host)
	if err != nil {
		return nil, err
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	p, ok := t.routes[h]
	if !ok {
		return nil, ErrNoRoute
	}
	return p, nil
}

// Replace swaps in a whole new set of routes at once, so a request never
// sees half of an update. A target whose address is unchanged keeps its
// in-flight count and ejection state. Invalid entries are skipped and
// reported.
func (t *Table) Replace(routes map[string][]*url.URL) error {
	return t.ReplaceAll(routes, nil)
}

// ReplaceAll is Replace, plus the hosts of apps that are asleep: they keep a
// route with no copies, so a request wakes the app instead of getting 404.
func (t *Table) ReplaceAll(routes map[string][]*url.URL, asleep []string) error {
	return t.ReplaceWithCanaries(routes, nil, asleep)
}

// Canary is a new release's copies and the share of requests, in percent,
// they get while it is being tried.
type Canary struct {
	Backends []*url.URL
	Percent  int
}

// ReplaceWithCanaries is ReplaceAll, plus canary copies for some hosts.
func (t *Table) ReplaceWithCanaries(routes map[string][]*url.URL, canaries map[string]Canary, asleep []string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	defer t.notifyLocked()
	next := make(map[string]*Pool, len(routes)+len(asleep))
	for _, host := range asleep {
		if h, err := normalizeHost(host); err == nil {
			next[h] = &Pool{asleep: true}
		}
	}
	var errs []error
	for host, backends := range routes {
		h, err := normalizeHost(host)
		if err != nil {
			errs = append(errs, fmt.Errorf("%q: %w", host, err))
			continue
		}
		old := map[string]*Target{}
		if p := t.routes[h]; p != nil {
			for _, tg := range append(p.targets, p.canary...) {
				old[tg.URL.String()] = tg
			}
		}
		build := func(urls []*url.URL) []*Target {
			var out []*Target
			for _, b := range urls {
				if err := validBackend(b); err != nil {
					errs = append(errs, fmt.Errorf("%q: %w", host, err))
					continue
				}
				if tg, ok := old[b.String()]; ok {
					out = append(out, tg)
				} else {
					out = append(out, &Target{URL: b})
				}
			}
			return out
		}
		pool := &Pool{targets: build(backends)}
		if c, ok := canaries[host]; ok && c.Percent > 0 {
			pool.canary = build(c.Backends)
			pool.canaryPercent = min(c.Percent, 100)
			if len(pool.targets) == 0 { // nothing else to serve with
				pool.targets, pool.canary = pool.canary, nil
			}
		}
		if len(pool.targets) > 0 {
			next[h] = pool
		}
	}
	t.routes = next
	return errors.Join(errs...)
}

// Len reports how many routes the table holds.
func (t *Table) Len() int {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return len(t.routes)
}

// normalizeHost lowercases a hostname, strips any port and a trailing dot,
// and rejects empty names, so "App.Localhost.:8080" and "app.localhost" match.
func normalizeHost(host string) (string, error) {
	h := strings.TrimSpace(host)
	if hostOnly, _, err := net.SplitHostPort(h); err == nil {
		h = hostOnly
	}
	h = strings.TrimSuffix(strings.ToLower(h), ".")
	if h == "" {
		return "", errors.New("router: empty host")
	}
	return h, nil
}
