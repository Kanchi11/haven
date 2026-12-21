package controlplane

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Kanchi11/haven/internal/store"
)

func TestWantCopies(t *testing.T) {
	as := store.Autoscale{Min: 1, Max: 5, TargetRPS: 10}
	now := time.Now()
	cases := []struct {
		name          string
		current       int
		rate          float64
		recent        []decision
		want, nextOut int
	}{
		{"idle stays at min", 1, 0, nil, 1, 1},
		{"scales up at once", 1, 34, nil, 4, 4},
		{"capped at max", 2, 500, nil, 5, 5},
		{"exactly the target", 1, 10, nil, 1, 1},
		{"down blocked by a recent high", 4, 12, []decision{{now.Add(-20 * time.Second), 4}}, 2, 4},
		{"down to the window's highest", 4, 5, []decision{{now.Add(-20 * time.Second), 3}}, 1, 3},
		{"old decisions no longer hold it", 4, 5, []decision{{now.Add(-90 * time.Second), 4}}, 1, 1},
	}
	for _, c := range cases {
		want, next := wantCopies(c.current, c.rate, as, c.recent, now, time.Minute)
		if want != c.want || next != c.nextOut {
			t.Errorf("%s: want %d next %d, expected %d and %d", c.name, want, next, c.want, c.nextOut)
		}
	}
}

// End to end: traffic reported by a router raises an app's copies; when it
// stops, the copies come back down only after the stabilisation window.
func TestAutoscaleFollowsTraffic(t *testing.T) {
	cfg := testConfig(t.TempDir())
	cfg.RateWindow, cfg.StabilizeFor, cfg.AutoscaleEvery = time.Second, 2*time.Second, 100*time.Millisecond
	cfg.SleepAfter = -1
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	api := httptest.NewServer(s.Handler())
	defer api.Close()
	apiToken = tokenFor(t, s, owner)
	startNode(t, s, api.URL, "node-1")
	deploy(t, s, api, "busy", map[string]string{"index.html": "x"})

	post := func(path string, body any) int {
		code, _ := call(t, api, apiToken, http.MethodPost, path, jsonBody(body))
		return code
	}
	if post("/v1/apps/busy/autoscale", map[string]any{"min": 1, "max": 4, "target_rps": 10}) != 200 {
		t.Fatal("enable autoscaling")
	}
	if code := post("/v1/apps/busy/scale", map[string]int{"replicas": 3}); code == 200 {
		t.Error("manual scale accepted while autoscaling is on")
	}
	for _, bad := range []map[string]any{{"min": 0, "max": 2, "target_rps": 1}, {"min": 3, "max": 2, "target_rps": 1}, {"min": 1, "max": 2, "target_rps": 0}, {"min": 1, "max": 99, "target_rps": 1}} {
		if post("/v1/apps/busy/autoscale", bad) != 400 {
			t.Errorf("accepted %v", bad)
		}
	}

	internal := s.secrets.InternalToken
	report := func(n int) {
		call(t, api, internal, http.MethodPost, "/v1/activity", jsonBody(map[string]any{"counts": map[string]int{"busy.localhost": n}}))
	}
	// About 30 requests a second for 1.5 s: three copies at 10 per copy.
	stop := time.Now().Add(1500 * time.Millisecond)
	for time.Now().Before(stop) {
		report(3)
		time.Sleep(100 * time.Millisecond)
	}
	eventually(t, "scaled up to 3 copies, all running", 15*time.Second, func() bool {
		info := appInfo(t, s, "busy")
		return info.Replicas == 3 && len(info.Instances) == 3
	})
	upAt := time.Now()
	eventually(t, "back to 1 copy once traffic stopped", 15*time.Second, func() bool {
		return appInfo(t, s, "busy").Replicas == 1
	})
	if d := time.Since(upAt); d < 1500*time.Millisecond {
		t.Errorf("scaled down after %v, inside the 2 s stabilisation window", d)
	}
	evs, _ := s.Audit("busy", 50)
	n := 0
	for _, e := range evs {
		if e.Action == "app.scaled" {
			n++
		}
	}
	if n < 2 {
		t.Errorf("%d app.scaled audit events", n)
	}
	if post("/v1/apps/busy/autoscale", map[string]bool{"off": true}) != 200 || post("/v1/apps/busy/scale", map[string]int{"replicas": 2}) != 200 {
		t.Error("turning autoscaling off did not free manual scaling")
	}
}
