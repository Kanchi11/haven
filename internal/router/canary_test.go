package router

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"
)

func TestCanarySplit(t *testing.T) {
	stable := []*url.URL{mustURL(t, "http://10.0.0.1:1"), mustURL(t, "http://10.0.0.2:1")}
	canary := []*url.URL{mustURL(t, "http://10.0.0.3:1")}
	table := NewTable()
	err := table.ReplaceWithCanaries(map[string][]*url.URL{"a.test": stable},
		map[string]Canary{"a.test": {Backends: canary, Percent: 10}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	pool, _ := table.Lookup("a.test")
	now := time.Now()

	// The roll decides the group: below the percentage, the canary.
	for roll := 0; roll < 100; roll++ {
		tg, isCanary := pool.choose(nil, now, roll)
		if want := roll < 10; isCanary != want || (tg.URL.String() == canary[0].String()) != want {
			t.Fatalf("roll %d: %s canary=%v", roll, tg.URL, isCanary)
		}
	}
	// Pick uses a random roll: about 10% over many requests.
	n, hits := 20000, 0
	for range n {
		if pool.Pick(nil, now).URL.String() == canary[0].String() {
			hits++
		}
	}
	if share := float64(hits) / float64(n); share < 0.085 || share > 0.115 {
		t.Errorf("canary share %.3f, want about 0.10", share)
	}

	// An ejected canary does not fail requests: the serving release takes them.
	cs, _ := pool.Canary()
	cs[0].fail(now)
	if tg, isCanary := pool.choose(nil, now, 0); isCanary || tg == cs[0] {
		t.Errorf("ejected canary still chosen: %s", tg.URL)
	}

	// Targets keep their state when the canary is promoted to serving.
	err = table.ReplaceWithCanaries(map[string][]*url.URL{"a.test": canary}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	pool2, _ := table.Lookup("a.test")
	if pool2.Targets()[0] != cs[0] {
		t.Error("the canary target was rebuilt on promotion; its counters were lost")
	}
	if c, pct := pool2.Canary(); len(c) != 0 || pct != 0 {
		t.Errorf("canary left after promotion: %d targets, %d%%", len(c), pct)
	}

	// A canary with nothing else to serve becomes the serving set.
	table.ReplaceWithCanaries(map[string][]*url.URL{}, map[string]Canary{"b.test": {Backends: canary, Percent: 10}}, nil)
	if _, err := table.Lookup("b.test"); err != ErrNoRoute {
		t.Errorf("host with only a canary and no routes entry: %v", err)
	}
}

// The proxy records each request's outcome per release while an app has a
// canary, and reports them to the control plane.
func TestCanaryOutcomesRecorded(t *testing.T) {
	ok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "ok") }))
	defer ok.Close()
	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer broken.Close()

	table := NewTable()
	h := NewHandler(table, nil)
	act := NewActivity()
	h.EnableSleep(func(context.Context, string) error { return nil }, time.Second, act)
	table.ReplaceWithCanaries(map[string][]*url.URL{"shop.test": {mustURL(t, ok.URL)}},
		map[string]Canary{"shop.test": {Backends: []*url.URL{mustURL(t, broken.URL)}, Percent: 50}}, nil)

	for range 400 {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "http://shop.test:8080/", nil))
	}
	o := act.DrainOutcomes()["shop.test"]
	if o.StableRequests+o.CanaryRequests != 400 || o.StableErrors != 0 || o.CanaryErrors != o.CanaryRequests {
		t.Fatalf("outcomes %+v", o)
	}
	if o.CanaryRequests < 150 || o.CanaryRequests > 250 {
		t.Errorf("canary got %d of 400 requests at 50%%", o.CanaryRequests)
	}
	if len(act.DrainOutcomes()) != 0 {
		t.Error("drain did not reset")
	}

	// Without a canary, nothing is recorded (no cost on the normal path).
	table.ReplaceAll(map[string][]*url.URL{"shop.test": {mustURL(t, ok.URL)}}, nil)
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "http://shop.test/", nil))
	if len(act.DrainOutcomes()) != 0 {
		t.Error("outcomes recorded without a canary")
	}
}
