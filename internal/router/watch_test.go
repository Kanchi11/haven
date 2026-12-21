package router

import (
	"context"
	"encoding/json"
	"github.com/Kanchi11/haven/internal/endpoints"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeControlPlane serves /v1/routes from a table the test changes.
type fakeControlPlane struct {
	mu      sync.Mutex
	epoch   string
	version uint64
	routes  map[string][]string
	down    bool
}

func (f *fakeControlPlane) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer tok" {
		http.Error(w, "no", http.StatusUnauthorized)
		return
	}
	if f.down {
		http.Error(w, "down", http.StatusServiceUnavailable)
		return
	}
	json.NewEncoder(w).Encode(map[string]any{"epoch": f.epoch, "version": f.version, "routes": f.routes})
}

func (f *fakeControlPlane) set(epoch string, version uint64, routes map[string][]string, down bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.epoch, f.version, f.routes, f.down = epoch, version, routes, down
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if ok() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestWatchFollowsControlPlane(t *testing.T) {
	cp := &fakeControlPlane{}
	cp.set("e1", 1, map[string][]string{"a.localhost": {"http://127.0.0.1:9001"}}, false)
	srv := httptest.NewServer(cp)
	defer srv.Close()

	table := NewTable()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var changes sync.WaitGroup
	changes.Add(1)
	var once sync.Once
	go Watch(ctx, srv.URL, "tok", table, slog.New(slog.NewTextHandler(io.Discard, nil)), func() { once.Do(changes.Done) })

	waitFor(t, "first table", func() bool { _, err := table.Lookup("a.localhost"); return err == nil })
	changes.Wait() // onChange ran

	cp.set("e1", 2, map[string][]string{"b.localhost": {"http://127.0.0.1:9002", "http://127.0.0.1:9012"}}, false)
	waitFor(t, "update replaces the table", func() bool {
		_, errA := table.Lookup("a.localhost")
		_, errB := table.Lookup("b.localhost")
		return errA != nil && errB == nil
	})

	// Control plane down: keep serving the last table.
	cp.set("e1", 2, nil, true)
	time.Sleep(300 * time.Millisecond)
	if _, err := table.Lookup("b.localhost"); err != nil {
		t.Fatal("routes dropped while the control plane was down")
	}

	// Control plane restarted: new epoch, versions from zero again.
	cp.set("e2", 1, map[string][]string{"c.localhost": {"http://127.0.0.1:9003"}}, false)
	waitFor(t, "table from the restarted control plane", func() bool { _, err := table.Lookup("c.localhost"); return err == nil })
}

func TestReplaceSkipsInvalid(t *testing.T) {
	table := NewTable()
	err := table.Replace(map[string][]*url.URL{"ok.localhost": {mustURL(t, "http://127.0.0.1:1")}, "bad.localhost": {{}}})
	if err == nil || table.Len() != 1 {
		t.Fatalf("err = %v, len = %d", err, table.Len())
	}
}

// With every control plane silent (a takeover in progress), the watch tries
// each once, then waits, instead of spinning between them.
func TestWatchWaitsWhenNoControlPlaneAnswers(t *testing.T) {
	addrs := []string{}
	for i := 0; i < 2; i++ {
		ln, _ := net.Listen("tcp", "127.0.0.1:0")
		addrs = append(addrs, "http://"+ln.Addr().String())
		ln.Close()
	}
	var logs strings.Builder
	log := slog.New(slog.NewTextHandler(&lockedWriter{w: &logs}, nil))
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	WatchEndpoints(ctx, endpoints.MustParse(strings.Join(addrs, ",")), "t", NewTable(), log, nil)
	tries := strings.Count(logs.String(), "trying the next") + strings.Count(logs.String(), "keeping current routes")
	if tries > 8 {
		t.Fatalf("%d attempts in 1.5 s: spinning", tries)
	}
}

type lockedWriter struct {
	mu sync.Mutex
	w  *strings.Builder
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}
