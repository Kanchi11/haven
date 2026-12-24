//go:build linux

package sandbox

import (
	"bytes"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	MaybeInit()
	os.Exit(m.Run())
}

// needRoot skips unless the sandbox tests were asked for and can run
// (they need root; CI runs them with sudo).
func needRoot(t *testing.T) {
	t.Helper()
	if os.Getenv("HAVEN_TEST_SANDBOX") == "" {
		t.Skip("set HAVEN_TEST_SANDBOX=1 and run as root")
	}
	if err := Supported(); err != nil {
		t.Skip(err)
	}
}

type env struct {
	app, data, secretDir, base string
	cfg                        Config
}

func setup(t *testing.T, uid int) env {
	t.Helper()
	top := t.TempDir()
	os.Chmod(top, 0o755)
	e := env{app: filepath.Join(top, "app"), data: filepath.Join(top, "data"), secretDir: filepath.Join(top, "control-plane"), base: filepath.Join(top, "root")}
	for _, d := range []string{e.app, e.data, e.secretDir, e.base} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	os.WriteFile(filepath.Join(e.secretDir, "master.key"), []byte("TOP SECRET"), 0o644)
	os.Chown(e.data, uid, uid)
	e.cfg = Config{UID: uid, GID: uid, Hostname: "notes", Writable: []string{e.app, e.data}, RootBase: e.base}
	return e
}

func run(t *testing.T, e env, script string) (string, int) {
	t.Helper()
	cmd, err := Command(e.cfg, e.app, []string{"/bin/sh", "-c", script}, []string{"PATH=/usr/bin:/bin", "HOME=/tmp", "DATA=" + e.data, "SECRET=" + e.secretDir})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err = cmd.Run()
	Release(cmd)
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatalf("run: %v\n%s", err, out.String())
	}
	return out.String(), code
}

func TestIsolation(t *testing.T) {
	needRoot(t)
	e := setup(t, RunUID+7)
	out, code := run(t, e, `
echo "pid=$$"
echo "host=$(hostname)"
echo "uid=$(id -u) gid=$(id -g)"
grep NoNewPrivs /proc/self/status
echo "init=$(tr -d '\0' < /proc/1/cmdline)"
test -e "$SECRET/master.key" && echo "SAW_CONTROL_PLANE" || echo "control plane: absent"
cat /etc/shadow >/dev/null 2>&1 && echo "READ_SHADOW" || echo "shadow: denied"
touch /usr/evil 2>/dev/null && echo "WROTE_USR" || echo "usr: read-only"
echo hi > "$DATA/note" && echo "data: writable"
echo hi > /tmp/x && echo "tmp: writable"
echo "reopened stdout" > /proc/self/fd/1 && echo "stdout: reopenable"
ls /dev | tr '\n' ' '; echo
exit 3`)
	if code != 3 {
		t.Errorf("exit code %d, want the app's own 3\n%s", code, out)
	}
	for _, want := range []string{"init=" + InitName, "host=notes", fmt.Sprintf("uid=%d gid=%d", RunUID+7, RunUID+7), "NoNewPrivs:\t1",
		"control plane: absent", "shadow: denied", "usr: read-only", "data: writable", "tmp: writable", "reopened stdout", "stdout: reopenable"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	for _, bad := range []string{"SAW_CONTROL_PLANE", "READ_SHADOW", "WROTE_USR", "sda", "mem "} {
		if strings.Contains(out, bad) {
			t.Errorf("isolation broken (%s):\n%s", bad, out)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(e.data, "note")); string(b) != "hi\n" {
		t.Error("the write to the data folder did not reach the host")
	}
}

func TestRefusesRoot(t *testing.T) {
	if _, err := Command(Config{UID: 0, GID: 0, RootBase: "/tmp"}, "/", []string{"true"}, nil); err == nil {
		t.Error("accepted uid 0")
	}
}

func TestHide(t *testing.T) {
	needRoot(t)
	e := setup(t, RunUID+8)
	// A folder under a visible system folder is hidden.
	os.MkdirAll("/etc/haven-sandbox-test", 0o755)
	os.WriteFile("/etc/haven-sandbox-test/router.env", []byte("SECRET=1"), 0o644)
	defer os.RemoveAll("/etc/haven-sandbox-test")
	e.cfg.Hide = []string{"/etc/haven-sandbox-test"}
	out, _ := run(t, e, `ls -A /etc/haven-sandbox-test; cat /etc/haven-sandbox-test/router.env 2>&1 || true; echo done`)
	if strings.Contains(out, "SECRET") || strings.Contains(out, "router.env\n") {
		t.Errorf("hidden folder visible:\n%s", out)
	}
}

func TestStopAndOrphans(t *testing.T) {
	needRoot(t)
	e := setup(t, RunUID+9)
	cmd, err := Command(e.cfg, e.app, []string{"/bin/sh", "-c",
		`sleep 300 & trap 'echo stopping > "$DATA/stopped"; exit 0' TERM; while true; do sleep 0.1; done`},
		[]string{"PATH=/usr/bin:/bin", "DATA=" + e.data})
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	Release(cmd)
	time.Sleep(500 * time.Millisecond)
	syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM) // what runtime.Stop does
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		cmd.Process.Kill()
		t.Fatal("SIGTERM did not reach the app")
	}
	if b, _ := os.ReadFile(filepath.Join(e.data, "stopped")); string(b) != "stopping\n" {
		t.Error("the app's TERM handler did not run")
	}
	// The background sleep died with the namespace.
	time.Sleep(200 * time.Millisecond)
	if out, _ := exec.Command("pgrep", "-u", fmt.Sprint(RunUID+9)).Output(); len(bytes.TrimSpace(out)) > 0 {
		t.Errorf("orphans still running: %s", out)
	}
}

func TestFirewall(t *testing.T) {
	needRoot(t)
	if _, err := exec.LookPath("nft"); err != nil {
		t.Skip("no nft")
	}
	if err := InstallFirewall(); err != nil {
		t.Fatal(err)
	}
	defer exec.Command("nft", "delete", "table", "inet", "haven").Run()
	if err := InstallFirewall(); err != nil { // idempotent
		t.Fatalf("second install: %v", err)
	}

	// A listener on the host, standing in for another app, the control plane
	// or the metadata service.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	accepted := make(chan struct{}, 10)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			accepted <- struct{}{}
			c.Close()
		}
	}()
	port := ln.Addr().(*net.TCPAddr).Port
	probe := fmt.Sprintf(`python3 -c "
import socket,sys
for host in ['127.0.0.1','169.254.169.254','10.1.2.3']:
    s=socket.socket(); s.settimeout(2)
    try:
        s.connect((host,%d)); print(host,'CONNECTED')
    except Exception as e:
        print(host,'blocked',type(e).__name__)
"`, port)
	for _, who := range []struct {
		name string
		uid  int
	}{{"running app", RunUID + 10}, {"build", BuildUID + 10}} {
		e := setup(t, who.uid)
		out, _ := run(t, e, probe)
		if strings.Contains(out, "CONNECTED") || strings.Count(out, "blocked") != 3 {
			t.Errorf("%s reached a private address:\n%s", who.name, out)
		}
	}
	select {
	case <-accepted:
		t.Error("the host listener accepted a connection from a sandbox")
	default:
	}

	// A running app still answers requests made to it: replies pass.
	e := setup(t, RunUID+11)
	srv, err := Command(e.cfg, e.app, []string{"python3", "-m", "http.server", "--bind", "127.0.0.1", "18731"}, []string{"PATH=/usr/bin:/bin", "HOME=/tmp"})
	if err != nil {
		t.Fatal(err)
	}
	var srvOut bytes.Buffer
	srv.Stdout, srv.Stderr = &srvOut, &srvOut
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	Release(srv)
	defer func() { syscall.Kill(-srv.Process.Pid, syscall.SIGKILL); srv.Wait() }()
	var got error = fmt.Errorf("never tried")
	for range 50 {
		c, err := net.DialTimeout("tcp", "127.0.0.1:18731", time.Second)
		if got = err; err == nil {
			fmt.Fprintf(c, "GET / HTTP/1.0\r\n\r\n")
			buf := make([]byte, 64)
			c.SetReadDeadline(time.Now().Add(2 * time.Second))
			n, _ := c.Read(buf)
			c.Close()
			if !strings.HasPrefix(string(buf[:n]), "HTTP/1.0 200") {
				t.Errorf("reply %q", buf[:n])
			}
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if got != nil {
		t.Errorf("could not reach the sandboxed server: %v\n%s", got, srvOut.String())
	}
}

func TestLimits(t *testing.T) {
	needRoot(t)
	cg, err := SetupCgroups()
	if err != nil {
		t.Skip(err) // machines without cgroup v2; CI runners have it
	}
	e := setup(t, RunUID+12)
	dir, err := cg.Create("test-limits", Limits{MemoryMB: 64, PIDs: 32})
	if err != nil {
		t.Fatal(err)
	}
	defer Remove(dir)
	e.cfg.Cgroup = dir

	// A memory hog is stopped by the kernel, not the machine.
	out, code := run(t, e, `python3 -c "b = bytearray(300 * 1024 * 1024); print('ALLOCATED')"`)
	if strings.Contains(out, "ALLOCATED") || code == 0 {
		t.Errorf("300 MB allocated under a 64 MB limit (exit %d):\n%s", code, out)
	}
	if OOMKills(dir) == 0 {
		t.Error("no OOM kill recorded")
	}

	// A fork bomb stops at the process limit.
	out, _ = run(t, e, `n=0; for i in $(seq 100); do sleep 3 & n=$((n+1)); done 2>/dev/null; echo "started=$(ls /proc | grep -c '^[0-9]')"`)
	if !strings.Contains(out, "started=") {
		t.Fatalf("no output:\n%s", out)
	}
	var started int
	fmt.Sscanf(out[strings.Index(out, "started=")+8:], "%d", &started)
	if started > 32 {
		t.Errorf("%d processes under a limit of 32", started)
	}
}

func TestOwnNetwork(t *testing.T) {
	needRoot(t)
	if _, err := exec.LookPath("ip"); err != nil {
		t.Skip("no ip command")
	}
	if err := InstallFirewall(); err != nil {
		t.Fatal(err)
	}
	defer exec.Command("nft", "delete", "table", "inet", "haven").Run()

	start := func(e env, slot int, argv ...string) (*exec.Cmd, Net, *syncBuffer) {
		t.Helper()
		e.cfg.NewNet = true
		cmd, err := Command(e.cfg, e.app, argv, []string{"PATH=/usr/bin:/bin", "HOME=/tmp"})
		if err != nil {
			t.Fatal(err)
		}
		out := &syncBuffer{}
		cmd.Stdout, cmd.Stderr = out, out
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		Release(cmd)
		n := NetFor(slot)
		if err := n.Setup(cmd.Process.Pid); err != nil {
			Abandon(cmd)
			cmd.Process.Kill()
			t.Fatal(err)
		}
		Proceed(cmd)
		t.Cleanup(func() { syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); cmd.Wait(); n.Remove() })
		return cmd, n, out
	}

	// Port 80, as an unprivileged user, reachable at the copy's address.
	// (Not http.server: it looks up the host's name before listening, and
	// DNS is unreachable from in here, as it should be.)
	srv, n, srvOut := start(setup(t, RunUID+20), 3, "python3", "-c", `
import socket
s = socket.socket(); s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
s.bind(("0.0.0.0", 80)); s.listen()
while True:
    c, _ = s.accept(); c.recv(1024); c.sendall(b"HTTP/1.0 200 OK\r\n\r\nhi"); c.close()
`)
	_ = srv
	var reached error = fmt.Errorf("never tried")
	for range 50 {
		c, err := net.DialTimeout("tcp", n.IP+":80", time.Second)
		if reached = err; err == nil {
			fmt.Fprintf(c, "GET / HTTP/1.0\r\n\r\n")
			buf := make([]byte, 16)
			c.SetReadDeadline(time.Now().Add(2 * time.Second))
			k, _ := c.Read(buf)
			c.Close()
			if !strings.HasPrefix(string(buf[:k]), "HTTP/1.0 200") {
				t.Errorf("reply %q", buf[:k])
			}
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if reached != nil {
		ns := "--net=/proc/" + fmt.Sprint(srv.Process.Pid) + "/ns/net"
		dbg, _ := exec.Command("sh", "-c", "nsenter "+ns+" ip addr; nsenter "+ns+" ss -ltn; nsenter "+ns+" sysctl net.ipv4.ip_unprivileged_port_start; ps -ef | grep http.server | grep -v grep").CombinedOutput()
		t.Fatalf("could not reach port 80 in the copy's network: %v\n%s\n%s", reached, srvOut, dbg)
	}

	// From inside its own network, a copy reaches nothing: not the host,
	// not the metadata address, not the internet.
	ln, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port
	probeNet := NetFor(4)
	_, _, out := start(setup(t, RunUID+21), 4, "python3", "-c", fmt.Sprintf(`
import socket
for host in ['%s', '169.254.169.254', '1.1.1.1']:
    s=socket.socket(); s.settimeout(2)
    try:
        s.connect((host,%d)); print(host,'CONNECTED')
    except Exception as e:
        print(host,'blocked',type(e).__name__)
`, probeNet.HostIP, port))
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) && strings.Count(out.String(), "\n") < 3 {
		time.Sleep(100 * time.Millisecond)
	}
	if strings.Contains(out.String(), "CONNECTED") || strings.Count(out.String(), "blocked") != 3 {
		t.Errorf("a copy with its own network reached out:\n%s", out)
	}
}

// syncBuffer is a bytes.Buffer safe to read while a process writes to it.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}
func (s *syncBuffer) String() string { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

// tinyImage makes an image root holding the host's /bin/sh and the
// libraries it needs, laid out like a container image, with /var/run a
// link to /run as in Alpine.
func tinyImage(t *testing.T, top string) string {
	t.Helper()
	root := filepath.Join(top, "image")
	sh, err := filepath.EvalSymlinks("/bin/sh")
	if err != nil {
		t.Skip("no /bin/sh")
	}
	files := []string{sh}
	out, err := exec.Command("ldd", sh).Output()
	if err != nil {
		t.Skipf("ldd: %v", err)
	}
	for _, f := range strings.Fields(string(out)) {
		if strings.HasPrefix(f, "/") {
			files = append(files, f)
		}
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		dst := filepath.Join(root, f)
		os.MkdirAll(filepath.Dir(dst), 0o755)
		if err := os.WriteFile(dst, b, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if sh != "/bin/sh" {
		os.MkdirAll(filepath.Join(root, "bin"), 0o755)
		os.Symlink(sh, filepath.Join(root, "bin/sh"))
	}
	for _, d := range []string{"tmp", "dev", "proc", "data", "run", "etc", "var/cache/app"} {
		os.MkdirAll(filepath.Join(root, d), 0o755)
	}
	os.Symlink("/run", filepath.Join(root, "var/run"))
	os.WriteFile(filepath.Join(root, "etc/readme"), []byte("x"), 0o644)
	return root
}

func TestScratchFolders(t *testing.T) {
	needRoot(t)
	e := setup(t, RunUID+9)
	root := tinyImage(t, filepath.Dir(e.app))
	cfg := e.cfg
	cfg.Writable = nil
	cfg.Rootfs = root
	cfg.Mounts = []Mount{{Src: e.data, Dst: "/data"}}
	cfg.Scratch = []string{"/var/cache/app", "/var/run"}
	marker := fmt.Sprintf("haven-scratch-%d", os.Getpid())
	script := `
echo hi > /var/cache/app/f && echo "cache: writable"
echo hi > /var/run/` + marker + ` && echo "var/run: writable"
test -e /run/` + marker + ` && echo "lands in the image's /run"
echo hi > /etc/x 2>/dev/null && echo "WROTE_ETC" || echo "etc: read-only"
echo hi > /data/note && echo "data: writable"`
	cmd, err := Command(cfg, "/", []string{"/bin/sh", "-c", script}, []string{"PATH=/bin:/usr/bin"})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err = cmd.Run()
	Release(cmd)
	if err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	for _, want := range []string{"cache: writable", "var/run: writable", "lands in the image's /run", "etc: read-only", "data: writable"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("missing %q in:\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String(), "WROTE_ETC") {
		t.Error("the image's /etc was writable")
	}
	// The link /var/run -> /run stayed inside the image: nothing reached
	// the host's /run, nor the image's files on disk.
	if _, err := os.Stat("/run/" + marker); err == nil {
		os.Remove("/run/" + marker)
		t.Fatal("a scratch folder escaped onto the host's /run")
	}
	if _, err := os.Stat(filepath.Join(root, "var/cache/app/f")); err == nil {
		t.Fatal("a scratch write reached the image on disk")
	}

	// A scratch path that is a file, or missing, is refused.
	for _, bad := range []string{"/etc/readme", "/nowhere"} {
		cfg.Scratch = []string{bad}
		cmd, _ := Command(cfg, "/", []string{"/bin/sh", "-c", "true"}, nil)
		var o bytes.Buffer
		cmd.Stdout, cmd.Stderr = &o, &o
		err := cmd.Run()
		Release(cmd)
		if err == nil || !strings.Contains(o.String(), "not a folder in the image") {
			t.Errorf("scratch %s: %v %s", bad, err, o.String())
		}
	}
}

// An app with an egress allow list may reach its own proxy port, and only
// that port, until the exception is taken away.
func TestEgressException(t *testing.T) {
	needRoot(t)
	if _, err := exec.LookPath("nft"); err != nil {
		t.Skip("no nft")
	}
	if err := InstallFirewall(); err != nil {
		t.Fatal(err)
	}
	defer exec.Command("nft", "delete", "table", "inet", "haven").Run()
	listen := func() int {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { ln.Close() })
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				c.Close()
			}
		}()
		return ln.Addr().(*net.TCPAddr).Port
	}
	proxy, other := listen(), listen()
	uid := RunUID + 12
	probe := fmt.Sprintf(`python3 -c "
import socket
for port in [%d, %d]:
    s=socket.socket(); s.settimeout(2)
    try:
        s.connect(('127.0.0.1',port)); print(port,'CONNECTED')
    except Exception as e:
        print(port,'blocked')
"`, proxy, other)
	e := setup(t, uid)
	undo, err := AllowEgress(uid, proxy)
	if err != nil {
		t.Fatal(err)
	}
	out, _ := run(t, e, probe)
	if !strings.Contains(out, fmt.Sprintf("%d CONNECTED", proxy)) || !strings.Contains(out, fmt.Sprintf("%d blocked", other)) {
		t.Fatalf("with the exception:\n%s", out)
	}
	// Another app may not use this app's proxy.
	out, _ = run(t, setup(t, uid+1), probe)
	if strings.Contains(out, "CONNECTED") {
		t.Fatalf("another app used the proxy:\n%s", out)
	}
	undo()
	out, _ = run(t, e, probe)
	if strings.Contains(out, "CONNECTED") {
		t.Fatalf("after taking the exception away:\n%s", out)
	}
}
