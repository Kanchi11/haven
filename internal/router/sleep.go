package router

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Activity records which apps received requests, for the control plane to
// put idle apps to sleep. Only the router sees traffic, so only it can say.
type Activity struct {
	mu   sync.Mutex
	seen map[string]struct{}
}

// NewActivity returns an empty record.
func NewActivity() *Activity { return &Activity{seen: map[string]struct{}{}} }

// Touch notes a request to host.
func (a *Activity) Touch(host string) {
	a.mu.Lock()
	a.seen[host] = struct{}{}
	a.mu.Unlock()
}

// Drain returns the hosts seen since the last Drain.
func (a *Activity) Drain() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]string, 0, len(a.seen))
	for h := range a.seen {
		out = append(out, h)
	}
	a.seen = map[string]struct{}{}
	return out
}

// ReportActivity sends the hosts that had traffic to the control plane every
// interval, until ctx ends.
func ReportActivity(ctx context.Context, cp *ControlPlane, a *Activity, every time.Duration, log *slog.Logger) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		hosts := a.Drain()
		if len(hosts) == 0 {
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		if err := cp.ReportActivity(cctx, hosts); err != nil {
			log.Warn("reporting activity failed", "err", err)
			for _, h := range hosts { // try again next time
				a.Touch(h)
			}
		}
		cancel()
	}
}

// ReportActivity tells the control plane which apps had requests.
func (c *ControlPlane) ReportActivity(ctx context.Context, hosts []string) error {
	body, _ := json.Marshal(map[string][]string{"hosts": hosts})
	var out map[string]any
	return c.do(ctx, http.MethodPost, "/v1/activity", strings.NewReader(string(body)), &out)
}

// Wake asks the control plane to start a sleeping app.
func (c *ControlPlane) Wake(ctx context.Context, host string) error {
	body, _ := json.Marshal(map[string]string{"host": host})
	var out map[string]any
	return c.do(ctx, http.MethodPost, "/v1/wake", strings.NewReader(string(body)), &out)
}

// waker holds requests for sleeping apps until a copy is ready, sending one
// wake call per app however many requests arrive at once.
type waker struct {
	wake    func(ctx context.Context, host string) error
	timeout time.Duration
	log     *slog.Logger

	mu      sync.Mutex
	pending map[string]time.Time // host -> when its wake call was sent
}

var errWakeTimeout = errors.New("router: app did not wake in time")

// await wakes host's app if needed and returns its pool once a copy is ready.
func (wk *waker) await(ctx context.Context, table *Table, host string) (*Pool, error) {
	start := time.Now()
	wk.mu.Lock()
	if sent, ok := wk.pending[host]; !ok || time.Since(sent) > wk.timeout {
		wk.pending[host] = start
		go func() {
			cctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := wk.wake(cctx, host); err != nil {
				wk.log.Warn("wake failed", "host", host, "err", err)
			}
		}()
	}
	wk.mu.Unlock()

	deadline := time.NewTimer(wk.timeout)
	defer deadline.Stop()
	for {
		ch := table.Changed() // take the channel before looking, so no update slips between
		pool, err := table.Lookup(host)
		if err != nil {
			return nil, err
		}
		if len(pool.targets) > 0 {
			wk.mu.Lock()
			if sent, ok := wk.pending[host]; ok {
				delete(wk.pending, host)
				wk.log.Info("app woke", "host", host, "cold_start_ms", time.Since(sent).Milliseconds())
			}
			wk.mu.Unlock()
			return pool, nil
		}
		select {
		case <-ch:
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-deadline.C:
			return nil, errWakeTimeout
		}
	}
}
