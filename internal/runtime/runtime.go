// Package runtime starts and stops app instances on this machine.
//
// Each app runs as a process in its own process group, so stopping it also
// stops anything it spawned (gunicorn workers, npm's child node). With a
// sandbox (M6, Linux), that process is the sandbox's init: the app runs as
// its own user, in its own namespaces and private root, under cgroup limits
// and the firewall. Static sites are served by a small file server inside
// the agent and run no app code. Nothing above this package changes.
package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Kanchi11/haven/internal/sandbox"
)

// Instance is one running copy of an app.
type Instance interface {
	Port() int
	// Done is closed when the instance has exited; Err then says why.
	Done() <-chan struct{}
	Err() error
	// Stop asks the instance to exit and waits, forcing it after ctx ends.
	Stop(ctx context.Context) error
}

// Spec describes an instance to start.
type Spec struct {
	Dir     string // the app's folder
	Command string // shell command; empty serves Dir as a static site
	Port    int
	Env     []string  // extra KEY=VALUE pairs
	Log     io.Writer // stdout (and stderr, unless Stderr is set); nil discards
	Stderr  io.Writer
	Sandbox *sandbox.Config // nil: an ordinary process
	// Argv, if set, is run as it is instead of Command through a shell (a
	// container image's entrypoint and command).
	Argv []string
	// InnerPort, if set, is the PORT the app is told: with a network of its
	// own (Sandbox.NewNet) it listens there, and the caller forwards Port
	// to it.
	InnerPort int
	// Setup runs after a NewNet sandbox has started and before its app
	// does: it wires the copy's network.
	Setup func(pid int) error
}

// Start launches an instance. It does not wait for the app to be ready; use
// WaitReady for that.
func Start(spec Spec) (Instance, error) {
	if spec.Port <= 0 {
		return nil, errors.New("runtime: no port")
	}
	if spec.Log == nil {
		spec.Log = io.Discard
	}
	if spec.Command == "" && len(spec.Argv) == 0 {
		return startStatic(spec)
	}
	return startProcess(spec)
}

// Env returns the environment apps and builds get: a short allow-list from
// the control plane's own environment (never all of it, which may hold the
// operator's secrets), plus extra.
func Env(extra ...string) []string {
	env := []string{"PYTHONUNBUFFERED=1", "PIP_NO_INPUT=1", "npm_config_update_notifier=false"}
	for _, k := range []string{"PATH", "HOME", "LANG", "TMPDIR", "USER", "SSL_CERT_FILE"} {
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	return append(env, extra...)
}

// ---- processes

type process struct {
	cmd  *exec.Cmd
	port int
	done chan struct{}
	err  error
}

func startProcess(spec Spec) (*process, error) {
	argv := []string{"/bin/sh", "-c", spec.Command}
	if len(spec.Argv) > 0 {
		argv = spec.Argv
	}
	port := spec.Port
	if spec.InnerPort != 0 {
		port = spec.InnerPort
	}
	env := append([]string{fmt.Sprintf("PORT=%d", port)}, spec.Env...)
	cmd, err := command(spec.Sandbox, spec.Dir, argv, env)
	if err != nil {
		return nil, err
	}
	cmd.Stdout, cmd.Stderr = spec.Log, spec.Log
	if spec.Stderr != nil {
		cmd.Stderr = spec.Stderr
	}
	// If the main process exits while a child still holds its output open,
	// stop waiting for that output after a moment.
	cmd.WaitDelay = 500 * time.Millisecond
	err = cmd.Start()
	sandbox.Release(cmd)
	if err != nil {
		sandbox.Abandon(cmd)
		return nil, fmt.Errorf("runtime: start: %w", err)
	}
	if spec.Sandbox != nil && spec.Sandbox.NewNet {
		if spec.Setup != nil {
			err = spec.Setup(cmd.Process.Pid)
		}
		if err != nil {
			sandbox.Abandon(cmd) // the init exits without starting the app
			syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			cmd.Wait()
			return nil, fmt.Errorf("runtime: %w", err)
		}
		sandbox.Proceed(cmd)
	}
	p := &process{cmd: cmd, port: spec.Port, done: make(chan struct{})}
	go func() {
		err := cmd.Wait()
		// The app is over when its main process is: kill anything it left
		// in its group, so no orphan keeps running or holds the port (what a
		// container runtime does when PID 1 exits).
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if err == nil || errors.Is(err, exec.ErrWaitDelay) {
			if st := cmd.ProcessState; st != nil && !st.Success() {
				err = errors.New(st.String())
			} else {
				err = errors.New("exited with status 0")
			}
		}
		p.err = err
		close(p.done)
	}()
	return p, nil
}

func (p *process) Port() int { return p.port }

// Pgid is the process group the app and everything it started run in.
func (p *process) Pgid() int             { return p.cmd.Process.Pid }
func (p *process) Done() <-chan struct{} { return p.done }
func (p *process) Err() error {
	select {
	case <-p.done:
		return p.err
	default:
		return nil
	}
}

// Stop sends SIGTERM to the whole process group (what Docker and Kubernetes
// do), then SIGKILL if it is still running when ctx ends.
func (p *process) Stop(ctx context.Context) error {
	pgid := -p.cmd.Process.Pid
	select {
	case <-p.done:
		return nil
	default:
	}
	_ = syscall.Kill(pgid, syscall.SIGTERM)
	select {
	case <-p.done:
		return nil
	case <-ctx.Done():
	}
	_ = syscall.Kill(pgid, syscall.SIGKILL)
	<-p.done
	return nil
}

// ---- static sites

type static struct {
	srv  *http.Server
	port int
	done chan struct{}
	err  error
	once sync.Once
}

func startStatic(spec Spec) (*static, error) {
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", spec.Port))
	if err != nil {
		return nil, fmt.Errorf("runtime: %w", err)
	}
	s := &static{port: spec.Port, done: make(chan struct{})}
	s.srv = &http.Server{
		Handler:           http.FileServer(noDotFiles{http.Dir(spec.Dir)}),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		err := s.srv.Serve(ln)
		if errors.Is(err, http.ErrServerClosed) {
			err = errors.New("stopped")
		}
		s.err = err
		close(s.done)
	}()
	return s, nil
}

func (s *static) Port() int             { return s.port }
func (s *static) Done() <-chan struct{} { return s.done }
func (s *static) Err() error {
	select {
	case <-s.done:
		return s.err
	default:
		return nil
	}
}
func (s *static) Stop(ctx context.Context) error {
	err := s.srv.Shutdown(ctx)
	<-s.done
	return err
}

// noDotFiles hides names starting with "." (.git leftovers, .htpasswd).
type noDotFiles struct{ fs http.FileSystem }

func (n noDotFiles) Open(name string) (http.File, error) {
	for _, part := range strings.Split(name, "/") {
		if strings.HasPrefix(part, ".") {
			return nil, os.ErrNotExist
		}
	}
	return n.fs.Open(name)
}

// ---- helpers

// FreePort asks the kernel for an unused TCP port on 127.0.0.1. Another
// process could take it before the app binds it; Start then fails and the
// deploy is retried by the caller.
func FreePort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port, nil
}

// WaitReady polls the instance until it answers any HTTP request, it exits,
// or ctx ends.
func WaitReady(ctx context.Context, inst Instance) error {
	client := &http.Client{Timeout: 2 * time.Second}
	url := fmt.Sprintf("http://127.0.0.1:%d/", inst.Port())
	// Poll quickly at first: most apps answer within a few hundred milliseconds,
	// and every poll interval adds to a cold start. Back off to 200 ms after 2 s.
	start := time.Now()
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	slowed := false
	for {
		if !slowed && time.Since(start) > 2*time.Second {
			tick.Reset(200 * time.Millisecond)
			slowed = true
		}
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if resp, err := client.Do(req); err == nil {
			resp.Body.Close()
			return nil
		}
		select {
		case <-inst.Done():
			return fmt.Errorf("app exited before answering on port %d: %v", inst.Port(), inst.Err())
		case <-ctx.Done():
			return fmt.Errorf("app did not answer on port %d in time (it must listen on $PORT)", inst.Port())
		case <-tick.C:
		}
	}
}

// command builds the command for argv in dir: an ordinary process in its
// own group, or the sandbox's init.
func command(sb *sandbox.Config, dir string, argv, extra []string) (*exec.Cmd, error) {
	if sb == nil {
		cmd := exec.Command(argv[0], argv[1:]...)
		cmd.Dir = dir
		cmd.Env = Env(extra...)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		return cmd, nil
	}
	if sb.Rootfs != "" { // an image brings its own environment, in extra
		return sandbox.Command(*sb, dir, argv, extra)
	}
	// Inside, the agent's own HOME and TMPDIR do not exist.
	env := []string{"PATH=/usr/local/bin:/usr/bin:/bin", "HOME=/tmp", "TMPDIR=/tmp", "LANG=C.UTF-8", "USER=" + sb.Hostname,
		"PYTHONUNBUFFERED=1", "PIP_NO_INPUT=1", "npm_config_update_notifier=false"}
	return sandbox.Command(*sb, dir, argv, append(env, extra...))
}

// Run runs one build step (argv) in dir, writing output to log. The step and
// everything it spawned are killed if ctx ends.
func Run(ctx context.Context, dir string, argv []string, log io.Writer) error {
	return RunIn(ctx, nil, dir, argv, log)
}

// RunIn is Run inside a sandbox (nil: none).
func RunIn(ctx context.Context, sb *sandbox.Config, dir string, argv []string, log io.Writer) error {
	cmd, err := command(sb, dir, argv, nil)
	if err != nil {
		return err
	}
	cmd.Stdout, cmd.Stderr = log, log
	cmd.WaitDelay = 5 * time.Second
	err = cmd.Start()
	sandbox.Release(cmd)
	if err != nil {
		return fmt.Errorf("%s: %w", strings.Join(argv, " "), err)
	}
	stop := context.AfterFunc(ctx, func() { syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) })
	defer stop()
	if err := cmd.Wait(); err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("%s: timed out", strings.Join(argv, " "))
		}
		return fmt.Errorf("%s: %w", strings.Join(argv, " "), err)
	}
	return nil
}
