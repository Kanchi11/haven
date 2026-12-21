package controlplane

import (
	"math"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Kanchi11/haven/internal/metrics"
	"github.com/Kanchi11/haven/internal/store"
)

// stats builds a summary of n requests, failed of them failing, each taking d.
func stats(n, failed int64, d time.Duration) Stats {
	st := Stats{Requests: n, Errors: failed}
	st.Latency[metrics.BucketOf(d)] = n
	return st
}

func TestRingKeepsSixHours(t *testing.T) {
	var r ring
	t0 := time.Unix(1_800_000_000, 0)
	r.add(t0, stats(5, 0, time.Millisecond))
	r.add(t0.Add(9*time.Second), stats(5, 1, time.Millisecond)) // same 10 s slot
	r.add(t0.Add(time.Hour), stats(7, 0, time.Millisecond))
	k := slotOf(t0)
	if got := r.sum(k, k+1); got.Requests != 10 || got.Errors != 1 {
		t.Errorf("first slot %+v", got)
	}
	if got := r.sum(k, slotOf(t0.Add(time.Hour))+1); got.Requests != 17 {
		t.Errorf("hour %+v", got)
	}
	// Six hours later the first slot is reused: old data must not leak in.
	r.add(t0.Add(6*time.Hour), stats(1, 0, time.Millisecond))
	if got := r.sum(k, k+1); got.Requests != 0 {
		t.Errorf("a slot from six hours ago still counts: %+v", got)
	}
	if got := r.sum(slotOf(t0.Add(6*time.Hour)), slotOf(t0.Add(6*time.Hour))+1); got.Requests != 1 {
		t.Errorf("reused slot %+v", got)
	}
}

func TestStatsValidation(t *testing.T) {
	good := stats(10, 2, time.Millisecond)
	if !good.valid() {
		t.Error("valid stats refused")
	}
	for _, bad := range []Stats{
		{Requests: 10, Errors: 11}, {Requests: -1}, {Requests: 3}, // latency counts must add up to requests
	} {
		if bad.valid() {
			t.Errorf("accepted %+v", bad)
		}
	}
}

func TestBurnRate(t *testing.T) {
	o := DefaultSLO // 99.5% available; 99% within 500 ms
	if got := burnRate(stats(1000, 5, time.Millisecond), "availability", o); math.Abs(got-1) > 1e-9 {
		t.Errorf("0.5%% failing against a 0.5%% budget: burn %v, want 1", got)
	}
	if got := burnRate(stats(1000, 72, time.Millisecond), "availability", o); math.Abs(got-14.4) > 1e-9 {
		t.Errorf("burn %v, want 14.4", got)
	}
	slow := stats(100, 0, 2*time.Second)
	if got := burnRate(slow, "latency", o); math.Abs(got-100) > 1e-9 {
		t.Errorf("every request slow against a 1%% budget: burn %v, want 100", got)
	}
	if burnRate(Stats{}, "availability", o) != 0 {
		t.Error("no requests should not burn")
	}
	if validSLO(store.SLO{Availability: 0.99, LatencyMS: 300, LatencyTarget: 0.9}) == nil {
		t.Error("accepted a latency threshold that is not a bucket bound")
	}
	if validSLO(store.SLO{Availability: 1, LatencyMS: 500, LatencyTarget: 0.9}) == nil {
		t.Error("accepted 100%: no budget at all")
	}
}

func TestAlertsFireAndResolve(t *testing.T) {
	s, api, _ := canaryServer(t)
	deploy(t, s, api, "shop", map[string]string{"index.html": "v1"})
	now := time.Now()
	// An hour of healthy traffic, then five minutes where 10% fail.
	for m := 60; m > 5; m-- {
		s.recordStats("shop", stats(600, 0, 20*time.Millisecond), now.Add(-time.Duration(m)*time.Minute))
	}
	for m := 5; m > 0; m-- {
		s.recordStats("shop", stats(600, 60, 20*time.Millisecond), now.Add(-time.Duration(m)*time.Minute+time.Second))
	}
	s.evaluateAlerts(now)
	if got := s.Alerts("shop"); len(got) != 0 {
		// 1 h burn: 300 bad of 33,000 = 0.9% / 0.5% = 1.8, below 14.4: not yet.
		t.Fatalf("alert after a short blip: %+v", got)
	}
	// A real outage: half of everything fails for the next 10 minutes.
	for m := 0; m < 10; m++ {
		s.recordStats("shop", stats(600, 300, 20*time.Millisecond), now.Add(time.Duration(m)*time.Minute))
	}
	later := now.Add(10 * time.Minute)
	s.evaluateAlerts(later)
	rules := func() map[string]bool {
		out := map[string]bool{}
		for _, a := range s.Alerts("shop") {
			out[a.SLI+"/"+a.Rule] = true
		}
		return out
	}
	// Both rules: 50% failing burns 100x a 0.5% budget, over 5 min and 30 min alike.
	if got := rules(); len(got) != 2 || !got["availability/fast"] || !got["availability/slow"] {
		t.Fatalf("alerts %v, want availability fast and slow", got)
	}
	if !hasAudit(t, s, "shop", "alert.firing") {
		t.Error("no alert.firing audit event")
	}
	// Recovered for six minutes: the fast rule's 5-minute window is clean,
	// so it stops; the slow rule's 30-minute window still holds the outage.
	clean := func(from, to int) {
		for m := from; m < to; m++ {
			s.recordStats("shop", stats(600, 0, 20*time.Millisecond), now.Add(time.Duration(m)*time.Minute))
		}
	}
	clean(10, 16)
	s.evaluateAlerts(now.Add(16 * time.Minute))
	if got := rules(); len(got) != 1 || !got["availability/slow"] {
		t.Errorf("after 6 clean minutes: %v, want only the slow alert", got)
	}
	if !hasAudit(t, s, "shop", "alert.resolved") {
		t.Error("no alert.resolved audit event")
	}
	clean(16, 41)
	s.evaluateAlerts(now.Add(41 * time.Minute))
	if got := rules(); len(got) != 0 {
		t.Errorf("after 31 clean minutes: %v, want none", got)
	}

	// Few requests never page anyone.
	s.forgetMetrics("shop")
	s.recordStats("shop", stats(3, 3, time.Millisecond), now)
	s.evaluateAlerts(now)
	if len(s.Alerts("shop")) != 0 {
		t.Error("3 failed requests paged")
	}
}

func TestMetricsAPI(t *testing.T) {
	s, api, _ := canaryServer(t)
	deploy(t, s, api, "shop", map[string]string{"index.html": "v1"})
	internal := s.secrets.InternalToken
	// Two routers report the same app; their numbers add up.
	for _, st := range []Stats{stats(90, 0, 3*time.Millisecond), stats(10, 2, 700*time.Millisecond)} {
		code, _ := call(t, api, internal, http.MethodPost, "/v1/activity",
			jsonBody(map[string]any{"stats": map[string]Stats{"shop.localhost": st}}))
		if code != 200 {
			t.Fatalf("report: %d", code)
		}
	}
	code, out := call(t, api, apiToken, http.MethodGet, "/v1/apps/shop/metrics?window=10m&step=1m", nil)
	if code != 200 {
		t.Fatalf("metrics: %d %v", code, out)
	}
	pts := out["points"].([]any)
	if len(pts) != 10 {
		t.Errorf("%d points for 10m in 1m steps", len(pts))
	}
	tot := out["totals"].(map[string]any)
	if tot["requests"].(float64) != 100 || tot["errors"].(float64) != 2 || tot["error_rate"].(float64) != 0.02 {
		t.Errorf("totals %v", tot)
	}
	if p99 := tot["p99_ms"].(float64); p99 < 500 || p99 > 1000 {
		t.Errorf("p99 %v, want inside the 500-1000 ms bucket", p99)
	}
	slis := out["slis"].(map[string]any)
	av := slis["availability"].(map[string]any)
	if av["good"].(float64) != 98 || av["actual"].(float64) != 0.98 {
		t.Errorf("availability %v", av)
	}
	lat := slis["latency"].(map[string]any)
	if lat["good"].(float64) != 90 {
		t.Errorf("latency good = %v, want the 90 fast requests", lat["good"])
	}

	// Changing the objectives; bad values refused.
	if code, _ := call(t, api, apiToken, http.MethodPost, "/v1/apps/shop/slo",
		jsonBody(map[string]any{"availability": 0.999, "latency_ms": 1000, "latency_target": 0.95})); code != 200 {
		t.Errorf("set SLO: %d", code)
	}
	_, out = call(t, api, apiToken, http.MethodGet, "/v1/apps/shop/metrics?window=10m", nil)
	if lat := out["slis"].(map[string]any)["latency"].(map[string]any); lat["good"].(float64) != 100 {
		t.Errorf("with a 1000 ms threshold all 100 are good: %v", lat)
	}
	for _, bad := range []map[string]any{{"availability": 1.5, "latency_ms": 500, "latency_target": 0.9}, {"availability": 0.99, "latency_ms": 123, "latency_target": 0.9}} {
		if code, _ := call(t, api, apiToken, http.MethodPost, "/v1/apps/shop/slo", jsonBody(bad)); code != 400 {
			t.Errorf("accepted %v: %d", bad, code)
		}
	}
	for _, q := range []string{"window=1s", "window=7h", "window=1h&step=1s", "window=bad"} {
		if code, _ := call(t, api, apiToken, http.MethodGet, "/v1/apps/shop/metrics?"+q, nil); code != 400 {
			t.Errorf("%s: %d, want 400", q, code)
		}
	}
	// Nonsense reports are dropped, not added.
	call(t, api, internal, http.MethodPost, "/v1/activity",
		jsonBody(map[string]any{"stats": map[string]Stats{"shop.localhost": {Requests: 5, Errors: 9}}}))
	if st := s.statsOver("shop", time.Hour, time.Now()); st.Requests != 100 {
		t.Errorf("an invalid report was counted: %+v", st)
	}

	// Prometheus: only with the internal token.
	if code, _ := call(t, api, apiToken, http.MethodGet, "/metrics", nil); code == 200 {
		t.Error("/metrics served to a user token")
	}
	req, _ := http.NewRequest(http.MethodGet, api.URL+"/metrics", nil)
	req.Header.Set("Authorization", "Bearer "+internal)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var b strings.Builder
	buf := make([]byte, 64<<10)
	for {
		n, err := resp.Body.Read(buf)
		b.Write(buf[:n])
		if err != nil {
			break
		}
	}
	for _, want := range []string{`haven_events_total{action="deploy.live"} 1`, `haven_nodes{state="alive"} 1`, `haven_app_copies{app="shop"} 1`, `haven_events_total{action="app.slo"} 1`} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("/metrics lacks %q:\n%s", want, b.String())
		}
	}
}
