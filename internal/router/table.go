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

// Table maps hostnames to backend URLs. It is safe for concurrent use: many
// requests read it at once while the control plane occasionally updates it,
// so reads take a shared lock and updates an exclusive one.
type Table struct {
	mu     sync.RWMutex
	routes map[string]*url.URL
}

// NewTable returns an empty routing table.
func NewTable() *Table {
	return &Table{routes: make(map[string]*url.URL)}
}

// Set points host at backend, replacing any earlier route for that host.
func (t *Table) Set(host string, backend *url.URL) error {
	h, err := normalizeHost(host)
	if err != nil {
		return err
	}
	if backend == nil || backend.Scheme == "" || backend.Host == "" {
		return errors.New("router: backend must be an absolute URL")
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.routes[h] = backend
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
}

// Lookup returns the backend for host. The host may include a port, as in a
// request's Host header ("app.localhost:8080"); the port is ignored.
func (t *Table) Lookup(host string) (*url.URL, error) {
	h, err := normalizeHost(host)
	if err != nil {
		return nil, err
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	backend, ok := t.routes[h]
	if !ok {
		return nil, ErrNoRoute
	}
	return backend, nil
}

// Replace swaps in a whole new set of routes at once, so a request never sees
// half of an update. Invalid entries are skipped and reported.
func (t *Table) Replace(routes map[string]*url.URL) error {
	next := make(map[string]*url.URL, len(routes))
	var errs []error
	for host, backend := range routes {
		h, err := normalizeHost(host)
		if err == nil && (backend == nil || backend.Scheme == "" || backend.Host == "") {
			err = errors.New("router: backend must be an absolute URL")
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%q: %w", host, err))
			continue
		}
		next[h] = backend
	}
	t.mu.Lock()
	t.routes = next
	t.mu.Unlock()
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
