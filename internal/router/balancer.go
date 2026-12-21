package router

import (
	"context"
	"errors"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"sync/atomic"
	"time"
)

// Pool is the set of running copies (targets) of one app. A pool is
// immutable once built; the table swaps whole pools. Targets keep their
// counters across swaps when their address stays the same.
type Pool struct {
	targets []*Target // the serving release's copies
	asleep  bool      // scaled to zero: a request wakes the app

	// A canary: copies of a new release that get canaryPercent of the
	// requests while the control plane compares their errors with the
	// serving release's.
	canary        []*Target
	canaryPercent int
}

// Canary returns the canary copies and their share of requests, in percent.
func (p *Pool) Canary() ([]*Target, int) { return p.canary, p.canaryPercent }

// Asleep reports whether the app is scaled to zero.
func (p *Pool) Asleep() bool { return p.asleep && len(p.targets) == 0 }

// Target is one running copy of an app.
type Target struct {
	URL *url.URL

	inflight     atomic.Int64 // requests in progress: the load signal for balancing
	ejectedUntil atomic.Int64 // Unix ns; after a failure the target sits out until then
	ejections    atomic.Int32 // consecutive ejections, for growing back-off
}

const (
	baseEjection = 2 * time.Second
	maxEjection  = 30 * time.Second
)

// NewPool builds a pool for the given addresses.
func NewPool(urls ...*url.URL) *Pool {
	p := &Pool{}
	for _, u := range urls {
		p.targets = append(p.targets, &Target{URL: u})
	}
	return p
}

// Targets returns the pool's targets.
func (p *Pool) Targets() []*Target { return p.targets }

// Pick chooses a target by "power of two choices": take two healthy targets
// at random and use the one with fewer requests in flight. It balances
// nearly as well as always taking the least-loaded target, but without
// every router stampeding to the same one, and in O(1). Ejected targets are
// skipped unless every target is ejected ("panic mode", as in Envoy: better
// to try a maybe-broken copy than to refuse every request). skip excludes a
// target that just failed.
func (p *Pool) Pick(skip *Target, now time.Time) *Target {
	t, _ := p.choose(skip, now, rand.IntN(100))
	return t
}

// choose is Pick with the canary split: when roll (0 to 99) is below the
// canary's percentage the request goes to a canary copy. If the chosen group
// has no healthy copy the other group serves it, so a canary that fails
// outright does not fail requests. It reports whether the copy is a canary.
func (p *Pool) choose(skip *Target, now time.Time, roll int) (*Target, bool) {
	toCanary := len(p.canary) > 0 && roll < p.canaryPercent
	first, second := p.targets, p.canary
	if toCanary {
		first, second = second, first
	}
	if t := pickHealthy(first, skip, now); t != nil {
		return t, toCanary
	}
	if t := pickHealthy(second, skip, now); t != nil {
		return t, !toCanary
	}
	// Panic mode: every copy is ejected.
	if t := p2c(without(first, skip)); t != nil {
		return t, toCanary
	}
	return p2c(without(second, skip)), !toCanary
}

func pickHealthy(ts []*Target, skip *Target, now time.Time) *Target {
	var healthy []*Target
	for _, t := range ts {
		if t != skip && t.ejectedUntil.Load() <= now.UnixNano() {
			healthy = append(healthy, t)
		}
	}
	return p2c(healthy)
}

func without(ts []*Target, skip *Target) []*Target {
	out := make([]*Target, 0, len(ts))
	for _, t := range ts {
		if t != skip {
			out = append(out, t)
		}
	}
	return out
}

// p2c picks the less loaded of two random candidates.
func p2c(cands []*Target) *Target {
	switch len(cands) {
	case 0:
		return nil
	case 1:
		return cands[0]
	}
	i := rand.IntN(len(cands))
	j := rand.IntN(len(cands) - 1)
	if j >= i {
		j++
	}
	a, b := cands[i], cands[j]
	if b.inflight.Load() < a.inflight.Load() {
		return b
	}
	return a
}

// fail ejects the target, for longer after each consecutive failure.
func (t *Target) fail(now time.Time) {
	n := t.ejections.Add(1)
	d := min(baseEjection<<min(n-1, 5), maxEjection)
	t.ejectedUntil.Store(now.Add(d).UnixNano())
}

func (t *Target) succeed() {
	if t.ejections.Load() != 0 {
		t.ejections.Store(0)
		t.ejectedUntil.Store(0)
	}
}

// Inflight is the number of requests in progress to t.
func (t *Target) Inflight() int64 { return t.inflight.Load() }

// Ejected reports whether t is sitting out after a failure.
func (t *Target) Ejected(now time.Time) bool { return t.ejectedUntil.Load() > now.UnixNano() }

type poolKey struct{}

// balancingTransport sends each request to a target of the request's pool
// and retries on another target when that is safe:
//   - the connection could not be made (nothing reached the app), and
//   - the request has no body (a body cannot be sent twice), and
//   - for errors after connecting, only for idempotent methods (GET, HEAD,
//     OPTIONS), which may safely run twice.
//
// A POST that may have reached the app is never retried: it could, say,
// charge a card twice.
type balancingTransport struct {
	base http.RoundTripper
	now  func() time.Time
	// record, if set, notes each request's outcome while the app has a
	// canary, so the control plane can compare the two releases' errors.
	record func(host string, canary, failed bool)
}

func (bt *balancingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	pool, _ := req.Context().Value(poolKey{}).(*Pool)
	if pool == nil {
		return nil, errors.New("router: no pool for request")
	}
	var last error
	var tried *Target
	canary := false
	note := func(failed bool) {
		if bt.record != nil && len(pool.canary) > 0 {
			bt.record(req.Host, canary, failed)
		}
	}
	for attempt := 0; attempt < 2; attempt++ {
		var t *Target
		t, canary = pool.choose(tried, bt.now(), rand.IntN(100))
		if t == nil {
			break
		}
		out := req.Clone(req.Context())
		out.URL.Scheme, out.URL.Host = t.URL.Scheme, t.URL.Host
		t.inflight.Add(1)
		resp, err := bt.base.RoundTrip(out)
		if err != nil {
			t.inflight.Add(-1)
			t.fail(bt.now())
			last = err
			if retryable(req, err) {
				tried = t
				continue
			}
			note(true)
			return nil, err
		}
		t.succeed()
		note(resp.StatusCode >= 500)
		resp.Body = &doneBody{ReadCloser: resp.Body, done: func() { t.inflight.Add(-1) }}
		return resp, nil
	}
	if last == nil {
		last = errors.New("router: no running copy of this app")
	}
	note(true)
	return nil, last
}

func retryable(req *http.Request, err error) bool {
	if req.Body != nil && req.Body != http.NoBody {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return false // the client went away
	}
	var op *net.OpError
	if errors.As(err, &op) && op.Op == "dial" {
		return true // never connected: the app saw nothing
	}
	switch req.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return true
	}
	return false
}

// doneBody runs done once when the response body is closed, so a target's
// in-flight count covers the whole response, streaming included.
type doneBody struct {
	io.ReadCloser
	done   func()
	closed atomic.Bool
}

func (b *doneBody) Close() error {
	err := b.ReadCloser.Close()
	if b.closed.CompareAndSwap(false, true) {
		b.done()
	}
	return err
}
