package router

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// sleepingSetup: a table where app.localhost is asleep, a backend that will
// become its copy, and a wake function that brings it up after a delay.
func sleepingSetup(t *testing.T, delay time.Duration) (*Table, *Handler, *atomic.Int64, *Activity) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "good morning") }))
	t.Cleanup(backend.Close)
	u, _ := url.Parse(backend.URL)
	tbl := NewTable()
	tbl.ReplaceAll(nil, []string{"app.localhost"})
	var wakes atomic.Int64
	h := NewHandler(tbl, slog.New(slog.NewTextHandler(io.Discard, nil)))
	act := NewActivity()
	h.EnableSleep(func(ctx context.Context, host string) error {
		wakes.Add(1)
		go func() {
			time.Sleep(delay) // the app starting
			tbl.ReplaceAll(map[string][]*url.URL{"app.localhost": {u}}, nil)
		}()
		return nil
	}, 2*time.Second, act)
	return tbl, h, &wakes, act
}

func TestRequestWakesAppAndIsHeld(t *testing.T) {
	_, h, wakes, act := sleepingSetup(t, 300*time.Millisecond)
	srv := httptest.NewServer(h)
	defer srv.Close()
	var wg sync.WaitGroup
	results := make(chan string, 20)
	start := time.Now()
	for i := 0; i < 20; i++ { // a crowd arrives at a sleeping app
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, _ := http.NewRequest(http.MethodGet, srv.URL, nil)
			req.Host = "app.localhost"
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				results <- err.Error()
				return
			}
			b, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			results <- string(b)
		}()
	}
	wg.Wait()
	close(results)
	for r := range results {
		if r != "good morning" {
			t.Fatalf("a held request got %q", r)
		}
	}
	if n := wakes.Load(); n != 1 {
		t.Errorf("%d wake calls for one app, want 1", n)
	}
	if d := time.Since(start); d < 300*time.Millisecond {
		t.Errorf("answered in %v, before the app could have started", d)
	}
	if got := act.Drain(); len(got) != 1 || got[0] != "app.localhost" {
		t.Errorf("activity: %v", got)
	}
}

func TestWakeThatNeverFinishesGets503(t *testing.T) {
	_, h, _, _ := sleepingSetup(t, time.Hour)
	srv := httptest.NewServer(h)
	defer srv.Close()
	req, _ := http.NewRequest(http.MethodGet, srv.URL, nil)
	req.Host = "app.localhost"
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("got %d, Retry-After %q", resp.StatusCode, resp.Header.Get("Retry-After"))
	}
}

func TestStrangersCannotWakeAnApp(t *testing.T) {
	// The gate checks permission before the proxy ever sees the request.
	var wakes atomic.Int64
	env := newGate(t, nil)
	_ = env
	tbl := NewTable()
	tbl.ReplaceAll(nil, []string{"secret.localhost"})
	h := NewHandler(tbl, slog.New(slog.NewTextHandler(io.Discard, nil)))
	h.EnableSleep(func(context.Context, string) error { wakes.Add(1); return nil }, time.Second, NewActivity())
	g := &Gate{Key: env.gate.Key, Domain: "localhost", Port: env.port, Access: env.access, DevLogin: true,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	srv := httptest.NewServer(g.Wrap(h))
	defer srv.Close()
	for _, signedIn := range []bool{false, true} {
		req, _ := http.NewRequest(http.MethodGet, srv.URL, nil)
		req.Host = "secret.localhost"
		if signedIn { // signed in, but the app is not shared with eve
			req.AddCookie(&http.Cookie{Name: sessionCookie, Value: signSession(g.Key, "eve@x.com", "secret.localhost")})
		}
		c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	if n := wakes.Load(); n != 0 {
		t.Fatalf("unauthorised requests woke the app %d times", n)
	}
}

func signSession(key []byte, email, host string) string {
	return authSign(key, email, host)
}
