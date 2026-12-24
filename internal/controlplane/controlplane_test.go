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
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Kanchi11/haven/internal/agent"
	"github.com/Kanchi11/haven/internal/archive"
	"github.com/Kanchi11/haven/internal/store"
)

const pyServer = "web: exec python3 -m http.server \"$PORT\" --bind 127.0.0.1\n"

// testLog discards logs unless HAVEN_TEST_LOG is set.
func testLog() *slog.Logger {
	if os.Getenv("HAVEN_TEST_LOG") != "" {
		return slog.New(slog.NewTextHandler(os.Stderr, nil))
	}
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// testConfig has short timings so failures are noticed in tests quickly.
func testConfig(dataDir string) Config {
	return Config{DataDir: dataDir, StartTimeout: 15 * time.Second, BuildTimeout: 2 * time.Minute,
		LeaseTTL: time.Second, SyncGrace: 300 * time.Millisecond, ScheduleEvery: 100 * time.Millisecond,
		Log: testLog()}
}

// node is an agent running in the test, standing in for a machine.
type testNode struct {
	agent   *agent.Agent
	dataDir string
	cancel  context.CancelFunc
	done    chan struct{}
}

// startNode starts an agent called name against the control plane at url.
func startNode(t *testing.T, s *Server, url, name string) *testNode {
	t.Helper()
	dir := t.TempDir()
	a, err := agent.New(agent.Config{Name: name, ControlPlane: url, Token: s.secrets.NodeToken, DataDir: dir,
		Heartbeat: 100 * time.Millisecond, StartTimeout: 15 * time.Second, CapacityMB: 1024,
		Log: testLog()})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	n := &testNode{agent: a, dataDir: dir, cancel: cancel, done: make(chan struct{})}
	go func() { a.Run(ctx); close(n.done) }()
	t.Cleanup(n.stop)
	return n
}

// stop shuts the node down on purpose (Ctrl-C): it stops its apps and says
// goodbye to the control plane.
func (n *testNode) stop() {
	n.cancel()
	<-n.done
}

// crash takes the node down without a word, as a machine dying would: only
// the lease running out tells the control plane.
func (n *testNode) crash() {
	n.agent.Partition()
	n.cancel()
	<-n.done
}

func newServer(t *testing.T, dataDir string) (*Server, *httptest.Server) {
	t.Helper()
	s, api := newControlPlane(t, dataDir)
	startNode(t, s, api.URL, "node-1")
	return s, api
}

// newControlPlane starts a control plane with no nodes.
func newControlPlane(t *testing.T, dataDir string) (*Server, *httptest.Server) {
	t.Helper()
	s, err := New(testConfig(dataDir))
	if err != nil {
		t.Fatal(err)
	}
	api := httptest.NewServer(s.Handler())
	t.Cleanup(func() { api.Close(); s.Close() })
	apiToken = tokenFor(t, s, owner)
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

func tokenFor(t *testing.T, s *Server, email string) string {
	t.Helper()
	tok, err := s.MintToken(email)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

const owner = "kay@example.com"

// call makes an API request as the holder of tok ("" for none).
func call(t *testing.T, api *httptest.Server, tok, method, path string, body io.Reader) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest(method, api.URL+path, body)
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func upload(t *testing.T, api *httptest.Server, app string, body io.Reader) (int, map[string]any) {
	t.Helper()
	return uploadAs(t, api, apiToken, app, body)
}

// apiToken is the owner's token for the server under test; newServer sets it.
var apiToken string

func uploadAs(t *testing.T, api *httptest.Server, tok, app string, body io.Reader) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, api.URL+"/v1/apps/"+app+"/releases", body)
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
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
	backends, ok := routes[s.Host(app)]
	if !ok || len(backends) == 0 {
		return "", fmt.Errorf("no route for %s", app)
	}
	resp, err := http.Get(backends[0] + path)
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
	oldBackend := routes[s.Host("site")][0]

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
	s, api := newControlPlane(t, t.TempDir())
	n := startNode(t, s, api.URL, "node-1")
	deploy(t, s, api, "crashy", map[string]string{"Procfile": pyServer, "index.html": "alive"})
	routes, _ := s.Routes()
	first := routes[s.Host("crashy")][0]

	if !n.agent.Kill("crashy") { // simulate a crash
		t.Fatal("no process to kill")
	}
	eventually(t, "route removed after crash", 3*time.Second, func() bool {
		r, _ := s.Routes()
		return len(r[s.Host("crashy")]) == 0
	})
	eventually(t, "restarted on a new port", 10*time.Second, func() bool {
		r, _ := s.Routes()
		b := r[s.Host("crashy")]
		return len(b) == 1 && b[0] != first
	})
	if body, err := fetch(t, s, "crashy", "/"); err != nil || body != "alive" {
		t.Fatalf("after restart: %q %v", body, err)
	}
	if info, _ := s.App("crashy"); info.Restarts != 1 {
		t.Errorf("restarts = %d", info.Restarts)
	}
}

func TestControlPlaneRestartAdoptsRunningApps(t *testing.T) {
	data := t.TempDir()
	// A fixed address, so the node finds the restarted control plane.
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := ln.Addr().String()
	s1, err := New(testConfig(data))
	if err != nil {
		t.Fatal(err)
	}
	api1 := &httptest.Server{Listener: ln, Config: &http.Server{Handler: s1.Handler()}}
	api1.Start()
	apiToken = tokenFor(t, s1, owner)
	startNode(t, s1, api1.URL, "node-1")
	deploy(t, s1, api1, "keep", map[string]string{"index.html": "still here"})
	routes, _ := s1.Routes()
	before := routes[s1.Host("keep")]
	// Stop the control plane before its HTTP server: closing the server
	// waits for the node's open long poll, and a still-running scheduler
	// would meanwhile (rightly) declare the silent node lost.
	s1.Close()
	api1.Close()

	// Down for longer than a lease: the node keeps the app running.
	time.Sleep(1500 * time.Millisecond)
	if resp, err := http.Get(before[0]); err != nil {
		t.Fatalf("app stopped while the control plane was down: %v", err)
	} else {
		resp.Body.Close()
	}

	s2, err := New(testConfig(data))
	if err != nil {
		t.Fatal(err)
	}
	ln2, err := net.Listen("tcp", addr)
	if err != nil {
		t.Skip("port was taken meanwhile: ", err)
	}
	api2 := &httptest.Server{Listener: ln2, Config: &http.Server{Handler: s2.Handler()}}
	api2.Start()
	t.Cleanup(func() { api2.Close(); s2.Close() })
	eventually(t, "app routed again after control plane restart", 5*time.Second, func() bool {
		body, err := fetch(t, s2, "keep", "/")
		return err == nil && body == "still here"
	})
	after, _ := s2.Routes()
	if after[s2.Host("keep")][0] != before[0] {
		t.Errorf("the app was restarted instead of adopted: %v -> %v", before, after[s2.Host("keep")])
	}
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
	if len(s.Apps(owner)) != 0 {
		t.Error("rejected upload created an app")
	}
}

func TestWaitRoutesLongPoll(t *testing.T) {
	s, api := newControlPlane(t, t.TempDir()) // no node yet: nothing changes on its own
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
	startNode(t, s, api.URL, "node-1")
	done := make(chan map[string][]string)
	go func() {
		// Like the router: keep long-polling from the last version seen.
		after := v
		for {
			r, got := s.WaitRoutes(context.Background(), s.Epoch(), after)
			if _, ok := r[s.Host("watched")]; ok {
				done <- r
				return
			}
			after = got
		}
	}()
	deploy(t, s, api, "watched", map[string]string{"index.html": "x"})
	select {
	case r := <-done:
		if len(r[s.Host("watched")]) == 0 {
			t.Fatalf("woke without the new route: %v", r)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("long poll never woke")
	}
}

func TestDeleteApp(t *testing.T) {
	s, api := newServer(t, t.TempDir())
	deploy(t, s, api, "gone", map[string]string{"index.html": "x"})
	if code, _ := call(t, api, apiToken, http.MethodDelete, "/v1/apps/gone", nil); code != http.StatusNoContent {
		t.Fatalf("delete: %d", code)
	}
	if r, _ := s.Routes(); len(r) != 0 {
		t.Errorf("routes left: %v", r)
	}
	if code, _ := call(t, api, apiToken, http.MethodGet, "/v1/apps/gone", nil); code != http.StatusNotFound {
		t.Errorf("get after delete: %d", code)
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

func TestAppURLs(t *testing.T) {
	for port, want := range map[int]string{80: "http://notes.example.com", 443: "https://notes.example.com", 8080: "http://notes.example.com:8080"} {
		s := &Server{cfg: Config{Domain: "example.com", PublicPort: port}}
		if got := s.URL("notes"); got != want {
			t.Errorf("port %d: %s, want %s", port, got, want)
		}
	}
}

// A deploy carrying a credential still goes live, with a warning in its log.
func TestDeployWarnsAboutCredentials(t *testing.T) {
	s, api := newServer(t, t.TempDir())
	rel := deploy(t, s, api, "leaky", map[string]string{
		"index.html": "<script>const key = 'AKIAIOSFODNN7EXAMPLE'</script>",
	})
	log, err := os.ReadFile(filepath.Join(s.releaseDir("leaky", rel.ID), "build.log"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Warning: 1 findings", "index.html:1: AWS access key in the code", "haven secrets set"} {
		if !strings.Contains(string(log), want) {
			t.Errorf("log lacks %q:\n%s", want, log)
		}
	}
	if strings.Contains(string(log), "IOSFODNN7EXAMPLE") {
		t.Error("the log repeats the credential")
	}
}
