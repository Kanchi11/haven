package controlplane

// Observability (M5.5): per-app request metrics, SLOs and burn-rate alerts.
//
// Routers measure every request they proxy and send a summary with their
// activity report every 5 s: requests, failures (5xx answers and apps that
// could not be reached) and a latency histogram (metrics.Buckets). The
// control plane adds the summaries from every router into 10-second slots,
// six hours per app, in memory. That is enough to chart an app and to judge
// its SLOs with multi-window burn-rate alerts (Google SRE workbook, ch. 5):
//
//   - an app has two objectives: availability (e.g. 99.5% of requests do
//     not fail) and latency (e.g. 99% of requests answer within 500 ms);
//   - the error budget is what the objective allows to go wrong (0.5%);
//   - the burn rate over a window is the share that went wrong there,
//     divided by the budget: 1 spends the budget exactly over the SLO
//     period, 14.4 spends 2% of a 30-day budget in one hour;
//   - an alert fires only when both a long and a short window burn fast:
//     the long window shows it is real, the short one that it is still
//     happening, so alerts also stop soon after the problem does.
//
// Six hours of history cannot show a 30-day budget; the API reports SLIs
// and burn rates over the windows it has, and says so.

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strconv"
	"time"

	"github.com/Kanchi11/haven/internal/metrics"
	"github.com/Kanchi11/haven/internal/store"
)

const (
	slotSeconds = 10
	numSlots    = 6 * 3600 / slotSeconds // six hours
)

// Stats is one router's summary of an app's requests over a few seconds.
type Stats struct {
	Requests int64           `json:"requests"`
	Errors   int64           `json:"errors"`
	Latency  metrics.Latency `json:"latency"`
}

func (s *Stats) add(o Stats) {
	s.Requests += o.Requests
	s.Errors += o.Errors
	s.Latency.Add(o.Latency)
}

func (s Stats) valid() bool {
	const big = 1 << 40
	if s.Requests < 0 || s.Requests > big || s.Errors < 0 || s.Errors > s.Requests {
		return false
	}
	for _, c := range s.Latency {
		if c < 0 || c > big {
			return false
		}
	}
	return s.Latency.Count() == s.Requests
}

// ring holds an app's stats in 10-second slots; a slot is reused when its
// time comes round again.
type ring struct {
	slot [numSlots]int64 // which 10-second period each entry holds
	p    [numSlots]Stats
}

func slotOf(t time.Time) int64 { return t.Unix() / slotSeconds }

func (r *ring) add(t time.Time, x Stats) {
	k := slotOf(t)
	i := k % numSlots
	if r.slot[i] != k {
		r.slot[i], r.p[i] = k, Stats{}
	}
	r.p[i].add(x)
}

// sum adds the slots from from (included) to to (excluded).
func (r *ring) sum(from, to int64) Stats {
	var out Stats
	if to-from > numSlots {
		from = to - numSlots
	}
	for k := from; k < to; k++ {
		if i := k % numSlots; r.slot[i] == k {
			out.add(r.p[i])
		}
	}
	return out
}

func (s *Server) recordStats(app string, x Stats, now time.Time) {
	s.obsMu.Lock()
	defer s.obsMu.Unlock()
	r := s.series[app]
	if r == nil {
		r = &ring{}
		s.series[app] = r
	}
	r.add(now, x)
}

// window returns app's stats over the last d, up to now.
func (s *Server) statsOver(app string, d time.Duration, now time.Time) Stats {
	s.obsMu.Lock()
	defer s.obsMu.Unlock()
	r := s.series[app]
	if r == nil {
		return Stats{}
	}
	to := slotOf(now) + 1
	return r.sum(to-int64(d/(slotSeconds*time.Second)), to)
}

// ---- SLOs

// DefaultSLO applies to apps that have not set their own.
var DefaultSLO = store.SLO{Availability: 0.995, LatencyMS: 500, LatencyTarget: 0.99}

func sloFor(a *store.App) store.SLO {
	if a != nil && a.SLO != nil {
		return *a.SLO
	}
	return DefaultSLO
}

func validSLO(o store.SLO) error {
	if o.Availability <= 0.5 || o.Availability >= 1 || o.LatencyTarget <= 0.5 || o.LatencyTarget >= 1 {
		return fmt.Errorf("objectives are fractions between 0.5 and 1, such as 0.995")
	}
	for _, b := range metrics.Buckets {
		if b == o.LatencyMS {
			return nil
		}
	}
	return fmt.Errorf("latency_ms must be one of %v (the routers' latency buckets)", metrics.Buckets)
}

// burnRule is one multi-window alert: it fires when the burn rate is at
// least Rate over both windows.
type burnRule struct {
	Name        string
	Long, Short time.Duration
	Rate        float64
}

// burnRules: the SRE workbook's page conditions. 14.4 over 1 h spends 2% of
// a 30-day budget; 6 over 6 h spends 5%.
var burnRules = []burnRule{
	{"fast", time.Hour, 5 * time.Minute, 14.4},
	{"slow", 6 * time.Hour, 30 * time.Minute, 6},
}

// minAlertRequests: fewer requests than this in a rule's long window is not
// enough to page anyone (one failure out of three is not an outage).
const minAlertRequests = 20

// bad returns how many of st's requests missed the objective for sli.
func bad(st Stats, sli string, o store.SLO) int64 {
	if sli == "availability" {
		return st.Errors
	}
	return st.Requests - st.Latency.AtMost(o.LatencyMS)
}

func budget(sli string, o store.SLO) float64 {
	if sli == "availability" {
		return 1 - o.Availability
	}
	return 1 - o.LatencyTarget
}

// burnRate is the share of st's requests that missed, divided by the budget
// (0 with no requests).
func burnRate(st Stats, sli string, o store.SLO) float64 {
	if st.Requests == 0 {
		return 0
	}
	return float64(bad(st, sli, o)) / float64(st.Requests) / budget(sli, o)
}

// Alert is a burn-rate alert that is firing.
type Alert struct {
	App      string    `json:"app"`
	SLI      string    `json:"sli"`  // availability or latency
	Rule     string    `json:"rule"` // fast or slow
	Since    time.Time `json:"since"`
	BurnRate float64   `json:"burn_rate"` // over the long window when it fired
}

func alertKey(app, sli, rule string) string { return app + "/" + sli + "/" + rule }

// evaluateAlerts checks every app's SLOs and records alerts that start or
// stop firing in the audit log.
func (s *Server) evaluateAlerts(now time.Time) {
	type appSLO struct {
		name string
		slo  store.SLO
	}
	var apps []appSLO
	s.store.View(func(st *store.State) {
		for name, a := range st.Apps {
			apps = append(apps, appSLO{name, sloFor(a)})
		}
	})
	live := map[string]bool{}
	for _, a := range apps {
		for _, sli := range []string{"availability", "latency"} {
			for _, r := range burnRules {
				long, short := s.statsOver(a.name, r.Long, now), s.statsOver(a.name, r.Short, now)
				lr, sr := burnRate(long, sli, a.slo), burnRate(short, sli, a.slo)
				key := alertKey(a.name, sli, r.Name)
				firing := long.Requests >= minAlertRequests && lr >= r.Rate && sr >= r.Rate
				s.obsMu.Lock()
				_, was := s.alerts[key]
				switch {
				case firing && !was:
					s.alerts[key] = Alert{App: a.name, SLI: sli, Rule: r.Name, Since: now, BurnRate: lr}
				case !firing && was:
					delete(s.alerts, key)
				}
				s.obsMu.Unlock()
				if firing {
					live[key] = true
				}
				switch {
				case firing && !was:
					s.auditf(a.name, "", "alert.firing", "%s SLO burning %.1fx its budget over %s and %.1fx over %s (%s alert)",
						sli, lr, r.Long, sr, r.Short, r.Name)
				case !firing && was:
					s.auditf(a.name, "", "alert.resolved", "%s SLO back within budget (%s alert)", sli, r.Name)
				}
			}
		}
	}
	s.obsMu.Lock()
	for key := range s.alerts { // apps that were deleted
		if !live[key] {
			delete(s.alerts, key)
		}
	}
	s.obsMu.Unlock()
}

func (s *Server) alertLoop() {
	defer s.wg.Done()
	t := time.NewTicker(s.cfg.AlertEvery)
	defer t.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case now := <-t.C:
			s.evaluateAlerts(now)
		}
	}
}

// Alerts returns the alerts firing for app ("" for every app).
func (s *Server) Alerts(app string) []Alert {
	s.obsMu.Lock()
	defer s.obsMu.Unlock()
	out := []Alert{}
	for _, a := range s.alerts {
		if app == "" || a.App == app {
			out = append(out, a)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return alertKey(out[i].App, out[i].SLI, out[i].Rule) < alertKey(out[j].App, out[j].SLI, out[j].Rule)
	})
	return out
}

func (s *Server) forgetMetrics(app string) {
	s.obsMu.Lock()
	delete(s.series, app)
	for k, a := range s.alerts {
		if a.App == app {
			delete(s.alerts, k)
		}
	}
	s.obsMu.Unlock()
}

// ---- the API

// Point is one step of an app's chart.
type Point struct {
	Time      time.Time `json:"t"`
	Requests  int64     `json:"requests"`
	RPS       float64   `json:"rps"`
	Errors    int64     `json:"errors"`
	ErrorRate float64   `json:"error_rate"`       // share of requests, 0 to 1
	P50       *float64  `json:"p50_ms,omitempty"` // absent with no requests
	P95       *float64  `json:"p95_ms,omitempty"`
	P99       *float64  `json:"p99_ms,omitempty"`
}

// SLIReport is one objective's state over the windows the control plane
// keeps.
type SLIReport struct {
	Objective float64            `json:"objective"`
	Good      int64              `json:"good"` // over the whole window asked for
	Total     int64              `json:"total"`
	Actual    *float64           `json:"actual,omitempty"`
	BurnRates map[string]float64 `json:"burn_rates"` // "5m", "30m", "1h", "6h"
}

// MetricsReport is GET /v1/apps/{app}/metrics.
type MetricsReport struct {
	App     string               `json:"app"`
	Window  string               `json:"window"`
	Step    string               `json:"step"`
	Points  []Point              `json:"points"`
	Totals  Point                `json:"totals"`
	SLO     store.SLO            `json:"slo"`
	SLIs    map[string]SLIReport `json:"slis"`
	Alerts  []Alert              `json:"alerts"`
	History string               `json:"history"`
}

func ptr(f float64) *float64 {
	if math.IsNaN(f) {
		return nil
	}
	f = math.Round(f*10) / 10
	return &f
}

func toPoint(t time.Time, st Stats, d time.Duration) Point {
	p := Point{Time: t, Requests: st.Requests, Errors: st.Errors, RPS: math.Round(float64(st.Requests)/d.Seconds()*100) / 100}
	if st.Requests > 0 {
		p.ErrorRate = math.Round(float64(st.Errors)/float64(st.Requests)*1e4) / 1e4
	}
	p.P50, p.P95, p.P99 = ptr(st.Latency.Quantile(0.5)), ptr(st.Latency.Quantile(0.95)), ptr(st.Latency.Quantile(0.99))
	return p
}

// Metrics builds an app's report over window, in steps of step.
func (s *Server) Metrics(app string, window, step time.Duration, now time.Time) (MetricsReport, error) {
	var slo store.SLO
	found := false
	s.store.View(func(st *store.State) {
		if a, ok := st.Apps[app]; ok {
			slo, found = sloFor(a), true
		}
	})
	if !found {
		return MetricsReport{}, store.ErrNotFound
	}
	rep := MetricsReport{App: app, Window: window.String(), Step: step.String(), SLO: slo, Points: []Point{},
		SLIs: map[string]SLIReport{}, Alerts: s.Alerts(app),
		History: "kept in memory for 6 hours at 10-second resolution; restarts and failover start it afresh"}
	stepSlots := int64(step / (slotSeconds * time.Second))
	end := slotOf(now) + 1
	windowSlots := int64(window / (slotSeconds * time.Second))
	n := (windowSlots + stepSlots - 1) / stepSlots // whole steps ending now
	start := end - n*stepSlots
	s.obsMu.Lock()
	r := s.series[app]
	var total Stats
	for k := start; k < end; k += stepSlots {
		var st Stats
		if r != nil {
			st = r.sum(k, min(k+stepSlots, end))
		}
		total.add(st)
		rep.Points = append(rep.Points, toPoint(time.Unix(k*slotSeconds, 0).UTC(), st, step))
	}
	s.obsMu.Unlock()
	rep.Totals = toPoint(time.Unix(start*slotSeconds, 0).UTC(), total, window)
	for _, sli := range []string{"availability", "latency"} {
		obj := slo.Availability
		if sli == "latency" {
			obj = slo.LatencyTarget
		}
		rr := SLIReport{Objective: obj, Total: total.Requests, Good: total.Requests - bad(total, sli, slo), BurnRates: map[string]float64{}}
		if total.Requests > 0 {
			v := math.Round(float64(rr.Good)/float64(rr.Total)*1e5) / 1e5
			rr.Actual = &v
		}
		for _, w := range []time.Duration{5 * time.Minute, 30 * time.Minute, time.Hour, 6 * time.Hour} {
			rr.BurnRates[shortDuration(w)] = math.Round(burnRate(s.statsOver(app, w, now), sli, slo)*100) / 100
		}
		rep.SLIs[sli] = rr
	}
	return rep, nil
}

func shortDuration(d time.Duration) string {
	if d%time.Hour == 0 {
		return strconv.Itoa(int(d/time.Hour)) + "h"
	}
	return strconv.Itoa(int(d/time.Minute)) + "m"
}

// handleMetrics: GET /v1/apps/{app}/metrics?window=1h&step=1m
func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request, email string) {
	app := r.PathValue("app")
	if !s.allow(w, email, app, "view") {
		return
	}
	parse := func(name string, def time.Duration) (time.Duration, bool) {
		v := r.URL.Query().Get(name)
		if v == "" {
			return def, true
		}
		d, err := time.ParseDuration(v)
		return d, err == nil
	}
	window, ok1 := parse("window", time.Hour)
	step, ok2 := parse("step", 0)
	if step == 0 {
		step = max(window/60, slotSeconds*time.Second)
	}
	step = step.Truncate(slotSeconds * time.Second)
	if !ok1 || !ok2 || window < time.Minute || window > 6*time.Hour || step < slotSeconds*time.Second || window/step > 720 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "window: 1m to 6h; step: at least 10s and at most 720 points"})
		return
	}
	rep, err := s.Metrics(app, window, step, time.Now())
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, rep)
}

// handleSLO: POST /v1/apps/{app}/slo {"availability":0.995,"latency_ms":500,"latency_target":0.99} or {"default":true}.
func (s *Server) handleSLO(w http.ResponseWriter, r *http.Request, email string) {
	app := r.PathValue("app")
	if !s.allow(w, email, app, "deploy") {
		return
	}
	var req struct {
		Default bool `json:"default"`
		store.SLO
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad request body"})
		return
	}
	if !req.Default {
		if err := validSLO(req.SLO); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
	}
	err := s.store.Update(func(st *store.State) error {
		a := st.Apps[app]
		if a == nil {
			return store.ErrNotFound
		}
		if req.Default {
			a.SLO = nil
		} else {
			o := req.SLO
			a.SLO = &o
		}
		return nil
	})
	if err != nil {
		writeError(w, err)
		return
	}
	o := req.SLO
	if req.Default {
		o = DefaultSLO
	}
	s.auditf(app, email, "app.slo", "availability %.4g%%, %.4g%% of requests within %g ms",
		100*o.Availability, 100*o.LatencyTarget, o.LatencyMS)
	writeJSON(w, http.StatusOK, map[string]any{"slo": o})
}

// ---- the control plane's own metrics, for Prometheus

func (s *Server) initMetrics() {
	s.metrics = metrics.NewRegistry()
	s.events = s.metrics.NewCounter("haven_events_total",
		"Audit events by action: deploy.live, deploy.failed, deploy.rolled_back, node.lost, alert.firing and so on.", "action")
	s.metrics.NewGaugeFunc("haven_nodes", "Machines by state.", []string{"state"}, func() []metrics.Sample {
		s.mu.Lock()
		defer s.mu.Unlock()
		alive, lost := 0, 0
		for _, n := range s.nodes {
			if n.alive {
				alive++
			} else {
				lost++
			}
		}
		return []metrics.Sample{{Labels: []string{"alive"}, Value: float64(alive)}, {Labels: []string{"lost"}, Value: float64(lost)}}
	})
	s.metrics.NewGaugeFunc("haven_app_copies", "Running copies per app (ready or starting).", []string{"app"}, func() []metrics.Sample {
		s.mu.Lock()
		defer s.mu.Unlock()
		n := map[string]int{}
		for _, p := range s.placements {
			n[p.app]++
		}
		out := make([]metrics.Sample, 0, len(n))
		for app, c := range n {
			out = append(out, metrics.Sample{Labels: []string{app}, Value: float64(c)})
		}
		return out
	})
	s.metrics.NewGaugeFunc("haven_alerts_firing", "SLO burn-rate alerts firing, per app.", []string{"app"}, func() []metrics.Sample {
		n := map[string]int{}
		for _, a := range s.Alerts("") {
			n[a.App]++
		}
		out := make([]metrics.Sample, 0, len(n))
		for app, c := range n {
			out = append(out, metrics.Sample{Labels: []string{app}, Value: float64(c)})
		}
		return out
	})
}

// handlePrometheus: GET /metrics, with the internal token (Prometheus sends
// it as a bearer token).
func (s *Server) handlePrometheus(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	s.metrics.WritePrometheus(w)
}
