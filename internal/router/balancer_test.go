package router

import (
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func targetsOf(n int) *Pool {
	var us []*url.URL
	for i := 0; i < n; i++ {
		u, _ := url.Parse(fmt.Sprintf("http://127.0.0.1:%d", 10000+i))
		us = append(us, u)
	}
	return NewPool(us...)
}

func TestPickSpreadsAndAvoidsBusyTargets(t *testing.T) {
	p := targetsOf(3)
	now := time.Now()
	counts := map[*Target]int{}
	for i := 0; i < 3000; i++ {
		counts[p.Pick(nil, now)]++
	}
	for _, tg := range p.targets {
		if counts[tg] < 800 || counts[tg] > 1200 {
			t.Fatalf("idle targets not picked evenly: %v", counts)
		}
	}
	// One busy target: with two random choices it loses every comparison, so
	// it is picked only when both choices are... never, with three targets.
	p.targets[0].inflight.Store(50)
	busy := 0
	for i := 0; i < 3000; i++ {
		if p.Pick(nil, now) == p.targets[0] {
			busy++
		}
	}
	if busy != 0 {
		t.Fatalf("busy target picked %d times", busy)
	}
}

func TestEjectionAndPanicMode(t *testing.T) {
	p := targetsOf(2)
	now := time.Now()
	p.targets[0].fail(now)
	for i := 0; i < 100; i++ {
		if p.Pick(nil, now) != p.targets[1] {
			t.Fatal("ejected target picked while a healthy one exists")
		}
	}
	if p.Pick(nil, now.Add(baseEjection+time.Millisecond)) == nil {
		t.Fatal("nothing picked after ejection ended")
	}
	// Back-off grows with consecutive failures.
	p.targets[0].fail(now)
	if !p.targets[0].Ejected(now.Add(3 * time.Second)) {
		t.Error("second ejection not longer than the first")
	}
	// Everything ejected: still try something rather than refuse.
	p.targets[1].fail(now)
	if p.Pick(nil, now) == nil {
		t.Fatal("panic mode refused all targets")
	}
	if p.Pick(p.targets[0], now) != p.targets[1] {
		t.Fatal("skip ignored")
	}
	p.targets[1].succeed()
	if p.targets[1].Ejected(now) {
		t.Fatal("success did not clear ejection")
	}
}

// deadURL is an address nothing listens on.
func deadURL(t *testing.T) *url.URL {
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := ln.Addr().String()
	ln.Close()
	u, _ := url.Parse("http://" + addr)
	return u
}

func liveBackend(t *testing.T, name string, hits *atomic.Int64) *url.URL {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		io.Copy(io.Discard, r.Body)
		fmt.Fprint(w, name)
	}))
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	return u
}

func proxyFor(t *testing.T, backends ...*url.URL) (*httptest.Server, *Table) {
	tbl := NewTable()
	if err := tbl.Set("app.localhost", backends...); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(NewHandler(tbl, slog.New(slog.NewTextHandler(io.Discard, nil))))
	t.Cleanup(srv.Close)
	return srv, tbl
}

func send(t *testing.T, srv *httptest.Server, method string, body io.Reader) (int, string) {
	req, _ := http.NewRequest(method, srv.URL+"/", body)
	req.Host = "app.localhost"
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestDeadCopyIsRetriedAroundAndEjected(t *testing.T) {
	var hits atomic.Int64
	srv, tbl := proxyFor(t, deadURL(t), liveBackend(t, "live", &hits))
	for i := 0; i < 50; i++ {
		if code, body := send(t, srv, http.MethodGet, nil); code != 200 || body != "live" {
			t.Fatalf("GET %d: %d %q", i, code, body)
		}
	}
	pool, _ := tbl.Lookup("app.localhost")
	if !pool.targets[0].Ejected(time.Now()) {
		t.Error("dead copy not ejected")
	}
	// A body-less POST that never connected is safe to retry too.
	for i := 0; i < 10; i++ {
		pool.targets[0].ejectedUntil.Store(0) // force the dead copy back into play
		if code, _ := send(t, srv, http.MethodPost, nil); code != 200 {
			t.Fatalf("body-less POST: %d", code)
		}
	}
}

func TestRequestsWithABodyAreNeverRetried(t *testing.T) {
	// Two dead copies: a GET fails over and still fails (502); a POST with a
	// body must reach exactly one copy and never be replayed.
	srv, _ := proxyFor(t, deadURL(t), deadURL(t))
	if code, _ := send(t, srv, http.MethodGet, nil); code != http.StatusBadGateway {
		t.Fatalf("GET with no live copy: %d", code)
	}
	var hits atomic.Int64
	// The live copy fails mid-request for POSTs; it must see each POST once.
	flaky := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		io.Copy(io.Discard, r.Body)
		hj, _ := w.(http.Hijacker)
		c, _, _ := hj.Hijack()
		c.Close() // drop the connection after the app has done the work
	}))
	defer flaky.Close()
	u, _ := url.Parse(flaky.URL)
	srv2, _ := proxyFor(t, u, liveBackend(t, "other", &atomic.Int64{}))
	for i := 0; i < 20; i++ {
		before := hits.Load()
		code, body := send(t, srv2, http.MethodPost, strings.NewReader("charge=100"))
		if body == "other" && hits.Load() > before {
			t.Fatal("a POST that reached one copy was replayed on another")
		}
		_ = code
	}
}

func TestBodylessPostThatReachedTheAppIsNotReplayed(t *testing.T) {
	// POST /charge?amount=100 carries no body, so the body rule does not
	// protect it: only the method rule does. The app does the work, then the
	// connection drops; the router must answer 502 rather than charge twice.
	var charged atomic.Int64
	flaky := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		charged.Add(1)
		c, _, _ := w.(http.Hijacker).Hijack()
		c.Close()
	}))
	defer flaky.Close()
	u, _ := url.Parse(flaky.URL)
	var other atomic.Int64
	srv, tbl := proxyFor(t, u, liveBackend(t, "other", &other))
	pool, _ := tbl.Lookup("app.localhost")
	for i := 0; i < 20; i++ {
		pool.targets[0].ejectedUntil.Store(0)
		pool.targets[0].inflight.Store(-1000) // make the flaky copy the pick
		before := charged.Load()
		code, body := send(t, srv, http.MethodPost, nil)
		if charged.Load() > before && body == "other" {
			t.Fatalf("charged on one copy, then replayed on another (status %d)", code)
		}
	}
	if charged.Load() == 0 {
		t.Fatal("the flaky copy was never tried; the test proves nothing")
	}
}

func TestLoadIsSpreadAcrossCopies(t *testing.T) {
	var a, b atomic.Int64
	srv, _ := proxyFor(t, liveBackend(t, "a", &a), liveBackend(t, "b", &b))
	var wg sync.WaitGroup
	for i := 0; i < 200; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			send(t, srv, http.MethodGet, nil)
		}()
	}
	wg.Wait()
	if a.Load() < 50 || b.Load() < 50 {
		t.Fatalf("uneven: a=%d b=%d", a.Load(), b.Load())
	}
}

func TestInflightCoversStreamingResponses(t *testing.T) {
	release := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		<-release
		fmt.Fprint(w, "done")
	}))
	defer slow.Close()
	u, _ := url.Parse(slow.URL)
	srv, tbl := proxyFor(t, u)
	pool, _ := tbl.Lookup("app.localhost")
	done := make(chan struct{})
	go func() {
		send(t, srv, http.MethodGet, nil)
		close(done)
	}()
	deadline := time.Now().Add(2 * time.Second)
	for pool.targets[0].Inflight() != 1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if pool.targets[0].Inflight() != 1 {
		t.Fatalf("in flight during a streaming response: %d", pool.targets[0].Inflight())
	}
	close(release)
	<-done
	time.Sleep(50 * time.Millisecond)
	if n := pool.targets[0].Inflight(); n != 0 {
		t.Fatalf("in flight after the response: %d", n)
	}
}

func TestReplaceKeepsTargetState(t *testing.T) {
	tbl := NewTable()
	a, _ := url.Parse("http://127.0.0.1:1")
	b, _ := url.Parse("http://127.0.0.1:2")
	tbl.Replace(map[string][]*url.URL{"x.localhost": {a}})
	p1, _ := tbl.Lookup("x.localhost")
	p1.targets[0].fail(time.Now())
	tbl.Replace(map[string][]*url.URL{"x.localhost": {a, b}})
	p2, _ := tbl.Lookup("x.localhost")
	if p2.targets[0] != p1.targets[0] || !p2.targets[0].Ejected(time.Now()) {
		t.Fatal("target state lost across a route update")
	}
	if len(p2.targets) != 2 {
		t.Fatalf("targets: %d", len(p2.targets))
	}
}
