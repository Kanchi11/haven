package controlplane

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Kanchi11/haven/internal/store"
)

func TestCanaryVerdict(t *testing.T) {
	c := store.Canary{Steps: []int{10}, BakeSeconds: 1, MaxErrorIncrease: 0.05, MinRequests: 20}
	cases := []struct {
		o    Outcome
		want bool
	}{
		{Outcome{StableRequests: 900, CanaryRequests: 19, CanaryErrors: 19}, false},                     // too few to judge
		{Outcome{StableRequests: 900, CanaryRequests: 100, CanaryErrors: 5}, false},                     // +5 points: at the limit
		{Outcome{StableRequests: 900, CanaryRequests: 100, CanaryErrors: 6}, true},                      // +6 points
		{Outcome{StableRequests: 900, StableErrors: 450, CanaryRequests: 100, CanaryErrors: 50}, false}, // both fail alike: not the new code
		{Outcome{CanaryRequests: 20, CanaryErrors: 2}, true},                                            // no stable traffic: compare with 0
	}
	for _, tc := range cases {
		if got, why := canaryVerdict(tc.o, c); got != tc.want {
			t.Errorf("%+v: rollback %v (%s), want %v", tc.o, got, why, tc.want)
		}
	}
}

func TestCanaryCopiesAndPolicy(t *testing.T) {
	for _, tc := range []struct{ copies, pct, want int }{{1, 10, 1}, {4, 10, 1}, {4, 50, 2}, {10, 10, 1}, {10, 25, 3}} {
		if got := canaryCopies(tc.copies, tc.pct); got != tc.want {
			t.Errorf("canaryCopies(%d, %d) = %d, want %d", tc.copies, tc.pct, got, tc.want)
		}
	}
	if err := validCanary(withDefaults(store.Canary{})); err != nil {
		t.Errorf("defaults invalid: %v", err)
	}
	for _, bad := range []store.Canary{
		{Steps: []int{50, 10}}, {Steps: []int{0}}, {Steps: []int{100}}, {Steps: []int{1, 2, 3, 4, 5, 6}},
		{BakeSeconds: -1}, {BakeSeconds: 7200}, {MaxErrorIncrease: 1}, {MinRequests: -5},
	} {
		if validCanary(withDefaults(bad)) == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
}

// startDeploy uploads files and returns the new release's id without waiting.
func startDeploy(t *testing.T, api *httptest.Server, app string, files map[string]string) string {
	t.Helper()
	code, out := upload(t, api, app, pack(t, files))
	if code != http.StatusAccepted {
		t.Fatalf("upload: %d %v", code, out)
	}
	return out["release"].(map[string]any)["id"].(string)
}

func canaryServer(t *testing.T) (*Server, *httptest.Server, func(Outcome)) {
	cfg := testConfig(t.TempDir())
	cfg.CanaryCheckEvery = 50 * time.Millisecond
	cfg.SleepAfter = -1
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	api := httptest.NewServer(s.Handler())
	t.Cleanup(api.Close)
	apiToken = tokenFor(t, s, owner)
	startNode(t, s, api.URL, "node-1")
	report := func(o Outcome) {
		code, _ := call(t, api, s.secrets.InternalToken, http.MethodPost, "/v1/activity",
			jsonBody(map[string]any{"outcomes": map[string]Outcome{"shop.localhost": o}}))
		if code != 200 {
			t.Errorf("activity report: %d", code)
		}
	}
	return s, api, report
}

func canaryRoute(s *Server) (CanaryRoute, []string) {
	routes, canaries, _ := s.RoutesWithCanaries()
	return canaries["shop.localhost"], routes["shop.localhost"]
}

func TestCanaryRollsBackWhenErrorsRise(t *testing.T) {
	s, api, report := canaryServer(t)
	v1 := deploy(t, s, api, "shop", map[string]string{"index.html": "v1"})
	if v1.Status != store.Live {
		t.Fatalf("v1: %s %s", v1.Status, v1.Error)
	}
	code, _ := call(t, api, apiToken, http.MethodPost, "/v1/apps/shop/canary",
		jsonBody(map[string]any{"steps": []int{10, 50}, "bake_seconds": 3, "min_requests": 10}))
	if code != 200 {
		t.Fatalf("set canary policy: %d", code)
	}

	id := startDeploy(t, api, "shop", map[string]string{"index.html": "v2"})
	eventually(t, "the canary gets 10% of requests", 30*time.Second, func() bool {
		c, stable := canaryRoute(s)
		return c.Percent == 10 && len(c.URLs) == 1 && len(stable) == 1 && c.URLs[0] != stable[0]
	})
	if info := appInfo(t, s, "shop"); info.Current != v1.ID || info.Pending != id || info.CanaryPercent != 10 {
		t.Fatalf("during the canary: %+v", info)
	}
	// The new release fails half its requests; the old one none.
	report(Outcome{StableRequests: 180, CanaryRequests: 20, CanaryErrors: 10})

	eventually(t, "the deploy rolled back", 10*time.Second, func() bool {
		rel, _ := s.Release("shop", id)
		return rel.Status == store.Failed
	})
	rel, _ := s.Release("shop", id)
	if !strings.Contains(rel.Error, "canary rolled back") || !strings.Contains(rel.Error, "50.0% of 20") {
		t.Errorf("error = %q", rel.Error)
	}
	info := appInfo(t, s, "shop")
	if info.Current != v1.ID || info.Pending != "" || info.CanaryPercent != 0 {
		t.Errorf("after rollback: %+v", info)
	}
	eventually(t, "the canary copy is gone and v1 serves everything", 10*time.Second, func() bool {
		c, stable := canaryRoute(s)
		body, err := fetch(t, s, "shop", "/")
		return len(c.URLs) == 0 && len(stable) == 1 && err == nil && body == "v1"
	})
	if !hasAudit(t, s, "shop", "deploy.rolled_back") {
		t.Error("no deploy.rolled_back audit event")
	}
}

func TestCanaryPromotesAHealthyRelease(t *testing.T) {
	s, api, report := canaryServer(t)
	deploy(t, s, api, "shop", map[string]string{"index.html": "v1"})
	call(t, api, apiToken, http.MethodPost, "/v1/apps/shop/canary",
		jsonBody(map[string]any{"steps": []int{10, 50}, "bake_seconds": 1, "min_requests": 10}))

	id := startDeploy(t, api, "shop", map[string]string{"index.html": "v2"})
	seen := map[int]bool{}
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if c, _ := canaryRoute(s); c.Percent > 0 && len(c.URLs) > 0 {
			seen[c.Percent] = true
		}
		// Healthy: the same error rate as the serving release.
		report(Outcome{StableRequests: 50, StableErrors: 1, CanaryRequests: 10})
		if rel, _ := s.Release("shop", id); rel.Status != store.Starting && rel.Status != store.Building {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	rel, _ := s.Release("shop", id)
	if rel.Status != store.Live {
		t.Fatalf("release %s: %s", rel.Status, rel.Error)
	}
	if !seen[10] || !seen[50] {
		t.Errorf("canary steps seen: %v, want 10 and 50", seen)
	}
	info := appInfo(t, s, "shop")
	if info.Current != id || info.CanaryPercent != 0 {
		t.Errorf("after promotion: %+v", info)
	}
	eventually(t, "v2 serves everything", 10*time.Second, func() bool {
		c, _ := canaryRoute(s)
		body, err := fetch(t, s, "shop", "/")
		return len(c.URLs) == 0 && err == nil && body == "v2"
	})
	log, _, _ := s.ReadLog("shop", id, 0)
	if !strings.Contains(string(log), "Canary passed") {
		t.Errorf("build log lacks the canary summary:\n%s", log)
	}
}

func hasAudit(t *testing.T, s *Server, app, action string) bool {
	t.Helper()
	evs, _ := s.Audit(app, 100)
	for _, e := range evs {
		if e.Action == action {
			return true
		}
	}
	return false
}
