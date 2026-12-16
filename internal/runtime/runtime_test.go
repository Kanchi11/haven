package runtime

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

func get(t *testing.T, port int, path string) (int, string) {
	t.Helper()
	resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d%s", port, path))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

func needPython(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not installed")
	}
}

func TestProcessServesAndStops(t *testing.T) {
	needPython(t)
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("hi"), 0o644)
	port, _ := FreePort()
	var log syncBuf
	inst, err := Start(Spec{Dir: dir, Command: `exec python3 -m http.server "$PORT" --bind 127.0.0.1`, Port: port, Log: &log})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := WaitReady(ctx, inst); err != nil {
		t.Fatal(err)
	}
	if code, body := get(t, port, "/hello.txt"); code != 200 || body != "hi" {
		t.Fatalf("got %d %q", code, body)
	}
	stopCtx, c2 := context.WithTimeout(context.Background(), 5*time.Second)
	defer c2()
	if err := inst.Stop(stopCtx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-inst.Done():
	default:
		t.Fatal("not done after Stop")
	}
}

func TestStopKillsChildrenAndStubbornProcesses(t *testing.T) {
	// The shell starts a child that ignores SIGTERM; Stop must still end the
	// whole group, child included.
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "child.pid")
	port, _ := FreePort()
	inst, err := Start(Spec{Dir: dir, Port: port,
		Command: `sh -c 'trap "" TERM; echo $$ > child.pid; while :; do sleep 0.1; done' & wait`})
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	var childPid int
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(pidFile); err == nil && len(bytes.TrimSpace(b)) > 0 {
			fmt.Sscan(string(b), &childPid)
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if childPid == 0 {
		t.Fatal("child never started")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	start := time.Now()
	inst.Stop(ctx)
	if time.Since(start) > 3*time.Second {
		t.Fatal("Stop took too long")
	}
	time.Sleep(200 * time.Millisecond)
	if alive(childPid) {
		syscall.Kill(childPid, syscall.SIGKILL)
		t.Fatal("child process survived Stop")
	}
}

func TestWaitReadyReportsCrash(t *testing.T) {
	port, _ := FreePort()
	var log syncBuf
	inst, err := Start(Spec{Dir: t.TempDir(), Command: "echo boom >&2; exit 3", Port: port, Log: &log})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err = WaitReady(ctx, inst)
	if err == nil || !strings.Contains(err.Error(), "exit status 3") {
		t.Fatalf("err = %v", err)
	}
	if !strings.Contains(log.String(), "boom") {
		t.Fatalf("log = %q", log.String())
	}
}

func TestStaticHidesDotFiles(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "index.html"), []byte("<h1>home</h1>"), 0o644)
	os.WriteFile(filepath.Join(dir, ".secret"), []byte("x"), 0o644)
	port, _ := FreePort()
	inst, err := Start(Spec{Dir: dir, Port: port})
	if err != nil {
		t.Fatal(err)
	}
	defer inst.Stop(context.Background())
	if code, body := get(t, port, "/"); code != 200 || !strings.Contains(body, "home") {
		t.Fatalf("index: %d %q", code, body)
	}
	if code, _ := get(t, port, "/.secret"); code != 404 {
		t.Fatalf("dotfile served: %d", code)
	}
}

func TestEnvDoesNotLeakSecrets(t *testing.T) {
	t.Setenv("AWS_SECRET_ACCESS_KEY", "do-not-leak")
	for _, kv := range Env("PORT=1") {
		if strings.Contains(kv, "do-not-leak") {
			t.Fatal("control-plane secret passed to apps")
		}
	}
}

func TestRunTimesOutAndKillsGroup(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := Run(ctx, t.TempDir(), []string{"sh", "-c", "sleep 30 & sleep 30"}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("err = %v", err)
	}
	if time.Since(start) > 7*time.Second {
		t.Fatal("did not stop promptly")
	}
}

// alive reports whether pid is a running process. A killed child whose new
// parent has not reaped it yet is a zombie: it still has a pid but is dead.
func alive(pid int) bool {
	if syscall.Kill(pid, 0) != nil {
		return false
	}
	out, err := exec.Command("ps", "-o", "stat=", "-p", fmt.Sprint(pid)).Output()
	return err == nil && !strings.HasPrefix(strings.TrimSpace(string(out)), "Z")
}

func TestCrashedLeaderTakesGroupWithIt(t *testing.T) {
	// If the app's main process dies (here: the shell, killed with SIGKILL),
	// whatever it started must not live on as an orphan holding the port.
	dir := t.TempDir()
	port, _ := FreePort()
	inst, err := Start(Spec{Dir: dir, Port: port,
		Command: `sh -c 'echo $$ > child.pid; while :; do sleep 0.1; done' & wait`})
	if err != nil {
		t.Fatal(err)
	}
	var childPid int
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && childPid == 0 {
		if b, err := os.ReadFile(filepath.Join(dir, "child.pid")); err == nil {
			fmt.Sscan(string(b), &childPid)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if childPid == 0 {
		t.Fatal("child never started")
	}
	syscall.Kill(inst.(*process).cmd.Process.Pid, syscall.SIGKILL) // crash the leader only
	<-inst.Done()
	time.Sleep(300 * time.Millisecond)
	if alive(childPid) {
		syscall.Kill(childPid, syscall.SIGKILL)
		t.Fatal("orphaned child survived its app's crash")
	}
}
