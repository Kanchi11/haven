package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Kanchi11/haven/internal/agentapi"
	"github.com/Kanchi11/haven/internal/archive"
)

// fakeCP serves one assignment and an artifact whose bytes the test chooses.
type fakeCP struct {
	mu       sync.Mutex
	as       agentapi.Assignments
	artifact []byte
	statuses []agentapi.InstanceStatus
	lines    []agentapi.LogLine
}

func (f *fakeCP) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer node-token" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case strings.HasSuffix(r.URL.Path, "/heartbeat"):
		var hb agentapi.Heartbeat
		json.NewDecoder(r.Body).Decode(&hb)
		f.statuses = hb.Instances
		json.NewEncoder(w).Encode(agentapi.HeartbeatReply{LeaseMS: 5000})
	case strings.HasSuffix(r.URL.Path, "/assignments"):
		if r.URL.Query().Get("after") == "1" { // nothing new: hold briefly
			f.mu.Unlock()
			time.Sleep(200 * time.Millisecond)
			f.mu.Lock()
		}
		json.NewEncoder(w).Encode(f.as)
	case strings.HasSuffix(r.URL.Path, "/logs"):
		var b agentapi.LogBatch
		json.NewDecoder(r.Body).Decode(&b)
		f.lines = append(f.lines, b.Lines...)
		w.Write([]byte("{}"))
	case strings.HasPrefix(r.URL.Path, "/v1/artifacts/"):
		w.Write(f.artifact)
	}
}

func (f *fakeCP) status() []agentapi.InstanceStatus {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]agentapi.InstanceStatus(nil), f.statuses...)
}

func site(t *testing.T) ([]byte, string) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "index.html"), []byte("from the artifact"), 0o644)
	var buf bytes.Buffer
	if _, err := archive.Pack(dir, &buf, archive.DefaultLimits); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(buf.Bytes())
	return buf.Bytes(), hex.EncodeToString(sum[:])
}

func runAgent(t *testing.T, cp *fakeCP) (*Agent, string) {
	return runAgentAt(t, cp, "")
}

// runAgentAt runs an agent whose routers reach it at addr ("" = 127.0.0.1).
func runAgentAt(t *testing.T, cp *fakeCP, addr string) (*Agent, string) {
	srv := httptest.NewServer(cp)
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	a, err := New(Config{Name: "n1", ControlPlane: srv.URL, Token: "node-token", DataDir: dir, Addr: addr,
		Heartbeat: 50 * time.Millisecond, StartTimeout: 5 * time.Second, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { a.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	return a, dir
}

func waitState(t *testing.T, cp *fakeCP, want string) agentapi.InstanceStatus {
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		for _, st := range cp.status() {
			if st.State == want {
				return st
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("no instance reached %s; last: %+v", want, cp.status())
	return agentapi.InstanceStatus{}
}

func TestRunsAVerifiedArtifact(t *testing.T) {
	art, sha := site(t)
	cp := &fakeCP{artifact: art, as: agentapi.Assignments{Epoch: "e", Version: 1, Apps: []string{"web"},
		Assignments: []agentapi.Assignment{{ID: "web-1", App: "web", Release: "r1", Artifact: sha}}}}
	_, dir := runAgent(t, cp)
	st := waitState(t, cp, agentapi.Ready)
	resp, err := http.Get("http://127.0.0.1:" + itoa(st.Port) + "/")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "from the artifact" {
		t.Fatalf("served %q", body)
	}
	if _, err := os.Stat(filepath.Join(dir, "apps", "web")); err != nil {
		t.Error("no data folder for the app")
	}

	// The app is deleted everywhere: its copy stops and its data goes.
	cp.mu.Lock()
	cp.as = agentapi.Assignments{Epoch: "e", Version: 2, Apps: []string{}, Assignments: nil}
	cp.mu.Unlock()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(filepath.Join(dir, "apps", "web")); os.IsNotExist(err) && len(cp.status()) == 0 {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("deleted app's copy or data still on the node")
}

func TestRefusesATamperedArtifact(t *testing.T) {
	art, sha := site(t)
	tampered := append([]byte{}, art...)
	tampered[len(tampered)/2] ^= 0xff
	cp := &fakeCP{artifact: tampered, as: agentapi.Assignments{Epoch: "e", Version: 1, Apps: []string{"web"},
		Assignments: []agentapi.Assignment{{ID: "web-1", App: "web", Release: "r1", Artifact: sha}}}}
	runAgent(t, cp)
	st := waitState(t, cp, agentapi.Failed)
	if !strings.Contains(st.Error, "checksum mismatch") {
		t.Fatalf("error %q", st.Error)
	}
}

func TestRejectsBadNames(t *testing.T) {
	for _, n := range []string{"", "Node", "a/b", "-x"} {
		if _, err := New(Config{Name: n, DataDir: t.TempDir()}); err == nil {
			t.Errorf("node name %q accepted", n)
		}
	}
	a, _ := New(Config{Name: "ok", DataDir: t.TempDir()})
	if _, err := a.prepare(context.Background(), agentapi.Assignment{Artifact: "../../etc/passwd"}); err == nil {
		t.Error("artifact name with a path accepted")
	}
}

func itoa(n int) string { return strconv.Itoa(n) }

func TestReapsAppsLeftByACrashedAgent(t *testing.T) {
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "run"), 0o700)
	// An app process group the previous agent started and never stopped.
	orphan := exec.Command("sh", "-c", "sleep 60 & wait")
	orphan.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := orphan.Start(); err != nil {
		t.Fatal(err)
	}
	go orphan.Wait()
	pgid := orphan.Process.Pid
	os.WriteFile(filepath.Join(dir, "run", "web-1"), []byte(strconv.Itoa(pgid)), 0o600)

	if _, err := New(Config{Name: "n1", DataDir: dir, ControlPlane: "http://127.0.0.1:1", Log: slog.New(slog.NewTextHandler(io.Discard, nil))}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for syscall.Kill(-pgid, 0) == nil && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if syscall.Kill(-pgid, 0) == nil {
		syscall.Kill(-pgid, syscall.SIGKILL)
		t.Fatal("the orphaned app is still running")
	}
	if _, err := os.Stat(filepath.Join(dir, "run", "web-1")); err == nil {
		t.Error("run file not removed")
	}
}

// On a real network the router runs on another machine and reaches a copy
// at this machine's address, not 127.0.0.1, where apps listen. (On AWS,
// before the forwarder, every request through another machine's router got
// 502.) This machine's own network address stands in for it.
func TestCopiesAnswerOnTheMachinesAddress(t *testing.T) {
	var host string
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil && !n.IP.IsLoopback() {
			host = n.IP.String()
			break
		}
	}
	if host == "" {
		t.Skip("no network address on this machine")
	}
	art, sha := site(t)
	cp := &fakeCP{artifact: art, as: agentapi.Assignments{Epoch: "e", Version: 1, Apps: []string{"web"},
		Assignments: []agentapi.Assignment{{ID: "web-1", App: "web", Release: "r1", Artifact: sha}}}}
	runAgentAt(t, cp, host)
	st := waitState(t, cp, agentapi.Ready)
	resp, err := http.Get("http://" + host + ":" + itoa(st.Port) + "/")
	if err != nil {
		t.Fatalf("the copy does not answer on the machine's address: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "from the artifact" {
		t.Fatalf("served %q", body)
	}
	// Stopping the copy closes its forwarder too.
	cp.mu.Lock()
	cp.as = agentapi.Assignments{Epoch: "e", Version: 2, Apps: []string{}, Assignments: nil}
	cp.mu.Unlock()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if c, err := net.DialTimeout("tcp", host+":"+itoa(st.Port), time.Second); err != nil {
			return
		} else {
			c.Close()
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("the forwarder outlived its copy")
}
