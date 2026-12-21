package loadtest

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestPercentiles(t *testing.T) {
	r := &Result{}
	for i := 1; i <= 100; i++ {
		r.Latencies = append(r.Latencies, time.Duration(i)*time.Millisecond)
	}
	for p, want := range map[float64]time.Duration{50: 50 * time.Millisecond, 99: 99 * time.Millisecond, 100: 100 * time.Millisecond, 0: time.Millisecond} {
		if got := r.Percentile(p); got != want {
			t.Errorf("p%v = %v, want %v", p, got, want)
		}
	}
}

func TestClosedLoopAndHost(t *testing.T) {
	var hosts atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hosts.Store(r.Host) }))
	defer srv.Close()
	res, err := Run(context.Background(), Config{URL: srv.URL, Host: "notes.localhost", Concurrency: 4, Duration: 300 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	if res.Requests < 50 || res.Errors != 0 || res.Status[200] != res.Requests {
		t.Fatalf("%s", res)
	}
	if hosts.Load() != "notes.localhost" {
		t.Errorf("Host header %v", hosts.Load())
	}
}

// The point of open loop: a server that stalls must show the stall in the
// tail. Every request is due at a fixed time; those due while the server is
// stuck wait, and that wait is counted.
func TestOpenLoopCountsTheStall(t *testing.T) {
	var n atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if n.Add(1) == 20 {
			time.Sleep(500 * time.Millisecond) // one long pause
		}
	}))
	defer srv.Close()
	open, _ := Run(context.Background(), Config{URL: srv.URL, Concurrency: 1, Duration: 1500 * time.Millisecond, Rate: 100})
	if open.Requests < 100 {
		t.Fatalf("open loop kept the schedule poorly: %s", open)
	}
	// About 50 requests were due during the pause; at least 1% of samples are
	// then above 200 ms, so p99 shows it.
	if open.Percentile(99) < 200*time.Millisecond {
		t.Errorf("open loop hides the stall: %s", open)
	}
	n.Store(0)
	closed, _ := Run(context.Background(), Config{URL: srv.URL, Concurrency: 1, Duration: 1500 * time.Millisecond})
	// Closed loop: one slow sample among thousands, so p99 stays small.
	if closed.Percentile(99) > 100*time.Millisecond {
		t.Errorf("expected closed loop to understate the tail: %s", closed)
	}
}
