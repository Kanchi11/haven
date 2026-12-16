package controlplane

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Kanchi11/haven/internal/archive"
	"github.com/Kanchi11/haven/internal/store"
)

const pyServer = "web: exec python3 -m http.server \"$PORT\" --bind 127.0.0.1\n"

func newServer(t *testing.T, dataDir string) (*Server, *httptest.Server) {
	t.Helper()
	s, err := New(Config{DataDir: dataDir, StartTimeout: 15 * time.Second,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	api := httptest.NewServer(s.Handler())
	t.Cleanup(func() { api.Close(); s.Close() })
	return s, api
}

func pack(t *testing.T, files map[string]string) *bytes.Buffer {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755)
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	var buf bytes.Buffer
	if _, err := archive.Pack(dir, &buf, archive.DefaultLimits); err != nil {
		t.Fatal(err)
	}
	return &buf
}

func upload(t *testing.T, api *httptest.Server, app string, body io.Reader) (int, map[string]any) {
	t.Helper()
	resp, err := http.Post(api.URL+"/v1/apps/"+app+"/releases", "application/gzip", body)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

// deploy uploads files and waits for the release to finish; it returns the release.
func deploy(t *testing.T, s *Server, api *httptest.Server, app string, files map[string]string) store.Release {
	t.Helper()
	code, out := upload(t, api, app, pack(t, files))
	if code != http.StatusAccepted {
		t.Fatalf("upload: %d %v", code, out)
	}
	id := out["release"].(map[string]any)["id"].(string)
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		rel, err := s.Release(app, id)
		if err != nil {
			t.Fatal(err)
		}
		if rel.Status != store.Building && rel.Status != store.Starting {
			return rel
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("deploy did not finish")
	return store.Release{}
}

// fetch requests path from whatever backend the routing table has for app.
func fetch(t *testing.T, s *Server, app, path string) (string, error) {
	t.Helper()
	routes, _ := s.Routes()
	backend, ok := routes[s.Host(app)]
	if !ok {
		return "", fmt.Errorf("no route for %s", app)
	}
	resp, err := http.Get(backend + path)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return string(b), nil
}

func eventually(t *testing.T, what string, timeout time.Duration, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if ok() {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for: %s", what)
}

func needPython(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not installed")
	}
}

func TestStaticDeploy(t *testing.T) {
	s, api := newServer(t, t.TempDir())
	_, v0 := s.Routes()
	rel := deploy(t, s, api, "notes", map[string]string{"index.html": "<h1>my notes</h1>"})
	if rel.Status != store.Live {
		t.Fatalf("status %s: %s", rel.Status, rel.Error)
	}
	if body, err := fetch(t, s, "notes", "/"); err != nil || !strings.Contains(body, "my notes") {
		t.Fatalf("got %q, %v", body, err)
	}
	if _, v := s.Routes(); v <= v0 {
		t.Error("routes version did not move")
	}
	info, _ := s.App("notes")
	if !info.Running || info.URL != "http://notes.localhost:8080" {
		t.Errorf("info = %+v", info)
	}
	log, _, _ := s.ReadLog("notes", rel.ID, 0)
	if !strings.Contains(string(log), "Detected static app") || !strings.Contains(string(log), "Live at") {
		t.Errorf("build log:\n%s", log)
	}
}

func TestRedeploySwapsWithoutGap(t *testing.T) {
	needPython(t)
	s, api := newServer(t, t.TempDir())
	r1 := deploy(t, s, api, "site", map[string]string{"Procfile": pyServer, "v.txt": "one"})
	if r1.Status != store.Live {
		t.Fatalf("v1: %s %s", r1.Status, r1.Error)
	}
	routes, _ := s.Routes()
	oldBackend := routes[s.Host("site")]

	// Hit the app continuously during the second deploy: every request must
	// succeed with v1 or v2, never fail.
	stop := make(chan struct{})
	failures := make(chan string, 100)
	go func() {
		for {
			select {
			case <-stop:
				close(failures)
				return
			default:
			}
			body, err := fetch(t, s, "site", "/v.txt")
			if err != nil || (body != "one" && body != "two") {
				failures <- fmt.Sprintf("%q %v", body, err)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}()
	r2 := deploy(t, s, api, "site", map[string]string{"Procfile": pyServer, "v.txt": "two"})
	time.Sleep(3 * time.Second) // past the old instance's drain time
	close(stop)
	for f := range failures {
		t.Errorf("request failed during redeploy: %s", f)
	}
	if r2.Status != store.Live {
		t.Fatalf("v2: %s %s", r2.Status, r2.Error)
	}
	if body, _ := fetch(t, s, "site", "/v.txt"); body != "two" {
		t.Errorf("serving %q after redeploy", body)
	}
	if _, err := http.Get(oldBackend + "/v.txt"); err == nil {
		t.Error("old instance still answering after the swap")
	}
	old, _ := s.Release("site", r1.ID)
	if old.Status != store.Superseded {
		t.Errorf("old release status %s", old.Status)
	}
}

func TestFailedDeployKeepsOldRelease(t *testing.T) {
	s, api := newServer(t, t.TempDir())
	good := deploy(t, s, api, "app", map[string]string{"index.html": "good"})
	bad := deploy(t, s, api, "app", map[string]string{"Procfile": "web: echo cannot start >&2; exit 1\n"})
	if bad.Status != store.Failed || !strings.Contains(bad.Error, "exit status 1") {
		t.Fatalf("bad release: %s %q", bad.Status, bad.Error)
	}
	if info, _ := s.App("app"); info.Current != good.ID {
		t.Fatalf("current = %s, want %s", info.Current, good.ID)
	}
	if body, _ := fetch(t, s, "app", "/"); body != "good" {
		t.Fatalf("serving %q", body)
	}
	broken := deploy(t, s, api, "app", map[string]string{"README.md": "no app here"})
	if broken.Status != store.Failed || !strings.Contains(broken.Error, "cannot tell what kind of app") {
		t.Fatalf("undetectable release: %s %q", broken.Status, broken.Error)
	}
	buildFail := deploy(t, s, api, "app", map[string]string{"package.json": `{"scripts":{"build":"exit 7","start":"x"}}`})
	if buildFail.Status != store.Failed {
		t.Fatalf("build failure: %s %q", buildFail.Status, buildFail.Error)
	}
}

func TestCrashedAppIsRestarted(t *testing.T) {
	needPython(t)
	s, api := newServer(t, t.TempDir())
	deploy(t, s, api, "crashy", map[string]string{"Procfile": pyServer, "index.html": "alive"})
	routes, _ := s.Routes()
	first := routes[s.Host("crashy")]

	s.mu.Lock()
	inst := s.running["crashy"].inst
	s.mu.Unlock()
	inst.Stop(context.Background()) // simulate a crash

	eventually(t, "route removed after crash", 3*time.Second, func() bool {
		r, _ := s.Routes()
		return r[s.Host("crashy")] == ""
	})
	eventually(t, "restarted on a new port", 10*time.Second, func() bool {
		r, _ := s.Routes()
		b := r[s.Host("crashy")]
		return b != "" && b != first
	})
	if body, err := fetch(t, s, "crashy", "/"); err != nil || body != "alive" {
		t.Fatalf("after restart: %q %v", body, err)
	}
	if info, _ := s.App("crashy"); info.Restarts != 1 {
		t.Errorf("restarts = %d", info.Restarts)
	}
}

func TestRestartRecoversApps(t *testing.T) {
	data := t.TempDir()
	s1, err := New(Config{DataDir: data, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	api1 := httptest.NewServer(s1.Handler())
	deploy(t, s1, api1, "keep", map[string]string{"index.html": "still here"})
	api1.Close()
	s1.Close()

	s2, _ := newServer(t, data)
	eventually(t, "app back after control plane restart", 5*time.Second, func() bool {
		body, err := fetch(t, s2, "keep", "/")
		return err == nil && body == "still here"
	})
}

func TestUploadRejected(t *testing.T) {
	s, api := newServer(t, t.TempDir())
	if code, _ := upload(t, api, "Bad_Name", pack(t, map[string]string{"index.html": "x"})); code != http.StatusBadRequest {
		t.Errorf("bad name: %d", code)
	}
	if code, _ := upload(t, api, "admin", pack(t, map[string]string{"index.html": "x"})); code != http.StatusBadRequest {
		t.Errorf("reserved name: %d", code)
	}
	// A hand-made archive that tries to write outside its folder.
	var evil bytes.Buffer
	gz := gzip.NewWriter(&evil)
	tw := tar.NewWriter(gz)
	tw.WriteHeader(&tar.Header{Name: "../../escape.txt", Typeflag: tar.TypeReg, Mode: 0o644, Size: 1})
	tw.Write([]byte("x"))
	tw.Close()
	gz.Close()
	code, out := upload(t, api, "evil", &evil)
	if code != http.StatusBadRequest || !strings.Contains(fmt.Sprint(out["error"]), "unsafe") {
		t.Errorf("traversal: %d %v", code, out)
	}
	if len(s.Apps()) != 0 {
		t.Error("rejected upload created an app")
	}
}

func TestWaitRoutesLongPoll(t *testing.T) {
	s, api := newServer(t, t.TempDir())
	_, v := s.Routes()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, got := s.WaitRoutes(ctx, s.Epoch(), v); got != v || time.Since(start) < 150*time.Millisecond {
		t.Fatalf("returned early: version %d after %v", got, time.Since(start))
	}
	if _, got := s.WaitRoutes(context.Background(), "old-epoch", v+100); got != v {
		t.Fatalf("new epoch should answer at once with version %d, got %d", v, got)
	}
	done := make(chan map[string]string)
	go func() {
		r, _ := s.WaitRoutes(context.Background(), s.Epoch(), v)
		done <- r
	}()
	deploy(t, s, api, "watched", map[string]string{"index.html": "x"})
	select {
	case r := <-done:
		if r[s.Host("watched")] == "" {
			t.Fatalf("woke without the new route: %v", r)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("long poll never woke")
	}
}

func TestDeleteApp(t *testing.T) {
	s, api := newServer(t, t.TempDir())
	deploy(t, s, api, "gone", map[string]string{"index.html": "x"})
	req, _ := http.NewRequest(http.MethodDelete, api.URL+"/v1/apps/gone", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete: %v %v", resp.StatusCode, err)
	}
	if r, _ := s.Routes(); len(r) != 0 {
		t.Errorf("routes left: %v", r)
	}
	resp, _ = http.Get(api.URL + "/v1/apps/gone")
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("get after delete: %d", resp.StatusCode)
	}
	if _, err := os.Stat(s.appDir("gone")); err == nil {
		t.Error("files left on disk")
	}
}

func TestPruneKeepsRecentReleases(t *testing.T) {
	s, api := newServer(t, t.TempDir())
	var ids []string
	for i := 0; i < 5; i++ {
		ids = append(ids, deploy(t, s, api, "many", map[string]string{"index.html": fmt.Sprint(i)}).ID)
		time.Sleep(1100 * time.Millisecond) // release IDs sort by the second
	}
	entries, _ := os.ReadDir(filepath.Join(s.appDir("many"), "releases"))
	if len(entries) != 3 {
		t.Fatalf("release folders kept: %d, want 3", len(entries))
	}
	if _, err := os.Stat(s.releaseDir("many", ids[4])); err != nil {
		t.Fatal("current release folder deleted")
	}
}

func TestBackoff(t *testing.T) {
	want := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 32 * time.Second, time.Minute, time.Minute}
	for i, w := range want {
		if got := backoff(i + 1); got != w {
			t.Errorf("backoff(%d) = %v, want %v", i+1, got, w)
		}
	}
}
