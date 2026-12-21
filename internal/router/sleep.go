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

	"github.com/Kanchi11/haven/internal/metrics"
)

// Activity records which apps received requests, for the control plane to
// put idle apps to sleep. Only the router sees traffic, so only it can say.
type Activity struct {
	mu       sync.Mutex
	seen     map[string]int      // host -> requests since the last drain
	outcomes map[string]*Outcome // host -> results while the app has a canary
	stats    map[string]*Stats   // host -> requests, failures and latency since the last drain
}

// Stats summarises an app's requests at one router over a few seconds:
// enough for the control plane to chart them and judge its SLOs.
type Stats struct {
	Requests int64           `json:"requests"`
	Errors   int64           `json:"errors"`  // 5xx answers, unreachable apps included
	Latency  metrics.Latency `json:"latency"` // counts per metrics.Buckets
}

func (s *Stats) add(o Stats) {
	s.Requests += o.Requests
	s.Errors += o.Errors
	s.Latency.Add(o.Latency)
}

// Observe records one finished request to host.
func (a *Activity) Observe(host string, failed bool, d time.Duration) {
	var x Stats
	x.Requests = 1
	if failed {
		x.Errors = 1
	}
	x.Latency[metrics.BucketOf(d)] = 1
	a.addStats(host, x)
}

func (a *Activity) addStats(host string, x Stats) {
	a.mu.Lock()
	defer a.mu.Unlock()
	s := a.stats[host]
	if s == nil {
		s = &Stats{}
		a.stats[host] = s
	}
	s.add(x)
}

// DrainStats returns the stats recorded since the last drain.
func (a *Activity) DrainStats() map[string]Stats {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make(map[string]Stats, len(a.stats))
	for h, s := range a.stats {
		out[h] = *s
	}
	a.stats = map[string]*Stats{}
	return out
}

// Outcome counts requests and failures (errors and 5xx answers) to an app's
// serving release and to its canary.
type Outcome struct {
	StableRequests int `json:"stable_requests"`
	StableErrors   int `json:"stable_errors"`
	CanaryRequests int `json:"canary_requests"`
	CanaryErrors   int `json:"canary_errors"`
}

func (o *Outcome) add(x Outcome) {
	o.StableRequests += x.StableRequests
	o.StableErrors += x.StableErrors
	o.CanaryRequests += x.CanaryRequests
	o.CanaryErrors += x.CanaryErrors
}

// NewActivity returns an empty record.
func NewActivity() *Activity {
	return &Activity{seen: map[string]int{}, outcomes: map[string]*Outcome{}, stats: map[string]*Stats{}}
}

// Record notes one request's result while host's app has a canary.
func (a *Activity) Record(host string, canary, failed bool) {
	h, err := normalizeHost(host)
	if err != nil {
		return
	}
	var x Outcome
	f := 0
	if failed {
		f = 1
	}
	if canary {
		x.CanaryRequests, x.CanaryErrors = 1, f
	} else {
		x.StableRequests, x.StableErrors = 1, f
	}
	a.addOutcome(h, x)
}

func (a *Activity) addOutcome(host string, x Outcome) {
	a.mu.Lock()
	defer a.mu.Unlock()
	o := a.outcomes[host]
	if o == nil {
		o = &Outcome{}
		a.outcomes[host] = o
	}
	o.add(x)
}

// DrainOutcomes returns the outcomes recorded since the last drain.
func (a *Activity) DrainOutcomes() map[string]Outcome {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make(map[string]Outcome, len(a.outcomes))
	for h, o := range a.outcomes {
		out[h] = *o
	}
	a.outcomes = map[string]*Outcome{}
	return out
}

// Touch notes a request to host.
func (a *Activity) Touch(host string) { a.add(host, 1) }

func (a *Activity) add(host string, n int) {
	a.mu.Lock()
	a.seen[host] += n
	a.mu.Unlock()
}

// Drain returns the hosts seen since the last drain.
func (a *Activity) Drain() []string {
	counts := a.DrainCounts()
	out := make([]string, 0, len(counts))
	for h := range counts {
		out = append(out, h)
	}
	return out
}

// DrainCounts returns each host's request count since the last drain.
func (a *Activity) DrainCounts() map[string]int {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := a.seen
	a.seen = map[string]int{}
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
		counts, outcomes, stats := a.DrainCounts(), a.DrainOutcomes(), a.DrainStats()
		if len(counts) == 0 && len(outcomes) == 0 && len(stats) == 0 {
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		if err := cp.report(cctx, counts, outcomes, stats); err != nil {
			log.Warn("reporting activity failed", "err", err)
			for h, n := range counts { // try again next time
				a.add(h, n)
			}
			for h, o := range outcomes {
				a.addOutcome(h, o)
			}
			for h, x := range stats {
				a.addStats(h, x)
			}
		}
		cancel()
	}
}

// ReportActivity tells the control plane which apps had requests.
func (c *ControlPlane) ReportActivity(ctx context.Context, hosts []string) error {
	counts := map[string]int{}
	for _, h := range hosts {
		counts[h] = 1
	}
	return c.ReportCounts(ctx, counts)
}

// ReportCounts tells the control plane how many requests each app had (for
// sleeping and autoscaling).
func (c *ControlPlane) ReportCounts(ctx context.Context, counts map[string]int) error {
	return c.Report(ctx, counts, nil)
}

// Report sends request counts and, for apps with a canary, outcomes.
func (c *ControlPlane) Report(ctx context.Context, counts map[string]int, outcomes map[string]Outcome) error {
	return c.report(ctx, counts, outcomes, nil)
}

func (c *ControlPlane) report(ctx context.Context, counts map[string]int, outcomes map[string]Outcome, stats map[string]Stats) error {
	hosts := make([]string, 0, len(counts))
	for h := range counts {
		hosts = append(hosts, h)
	}
	body, _ := json.Marshal(map[string]any{"hosts": hosts, "counts": counts, "outcomes": outcomes, "stats": stats})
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
