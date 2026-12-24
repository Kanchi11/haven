// Package agent is Haven's node agent: one runs on every machine that runs
// apps. It owns those apps' processes; the control plane only decides.
//
// The agent keeps three loops going, all of them requests from the agent, so
// a node needs no open ports for the control plane:
//
//   - heartbeat: every second, "I am alive, these are my apps and their
//     states". If heartbeats stop, the control plane's lease on this node
//     runs out and its apps are placed elsewhere.
//   - assignments: a long poll for the set of app copies this node should
//     run; the agent starts what is new and stops what is gone.
//   - logs: app output, shipped in batches.
//
// If the control plane is unreachable, the agent keeps every app running
// ("fail static"): losing the brain must not take the apps down.
package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Kanchi11/haven/internal/endpoints"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	goruntime "runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Kanchi11/haven/internal/agentapi"
	"github.com/Kanchi11/haven/internal/archive"
	"github.com/Kanchi11/haven/internal/logstore"
	"github.com/Kanchi11/haven/internal/oci"
	"github.com/Kanchi11/haven/internal/runtime"
	"github.com/Kanchi11/haven/internal/sandbox"
)

// Config configures an agent.
type Config struct {
	Name         string // unique node name
	ControlPlane string // e.g. http://127.0.0.1:8090
	Token        string // the node token
	DataDir      string // builds, app data
	Addr         string // host routers use to reach this node's apps
	CapacityMB   int    // memory the scheduler may place here
	Heartbeat    time.Duration
	BuildTimeout time.Duration
	StartTimeout time.Duration
	MaxLine      int
	Log          *slog.Logger
	// Isolate runs builds and apps in sandboxes (M6; Linux, as root).
	Isolate bool
	// Registry pulls container images (default: public registries over HTTPS).
	Registry *oci.Client
	// Hide lists folders under visible system folders that sandboxes must
	// not see, such as /etc/haven.
	Hide []string
}

func (c *Config) defaults() {
	if c.Addr == "" {
		c.Addr = "127.0.0.1"
	}
	if c.CapacityMB == 0 {
		c.CapacityMB = 2048
	}
	if c.Heartbeat == 0 {
		c.Heartbeat = time.Second
	}
	if c.BuildTimeout == 0 {
		c.BuildTimeout = 10 * time.Minute
	}
	if c.StartTimeout == 0 {
		c.StartTimeout = 60 * time.Second
	}
	if c.Registry == nil {
		c.Registry = &oci.Client{HTTP: &http.Client{Timeout: 10 * time.Minute}}
	}
	if c.MaxLine == 0 {
		c.MaxLine = 16 << 10
	}
	if c.Log == nil {
		c.Log = slog.Default()
	}
}

var (
	nodeName     = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	artifactName = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// Agent runs the app copies assigned to one node.
type Agent struct {
	cfg  Config
	http *http.Client
	ship *shipper

	partitioned atomic.Bool     // chaos drill: the network to the control plane is cut
	beat        chan struct{}   // an app changed state: report it now, not at the next tick
	cps         *endpoints.List // control planes: only the leader answers

	iso   *isolation   // nil: apps run as plain processes
	slots map[int]bool // network slots in use (sandbox.NetFor), under mu

	mu      sync.Mutex
	insts   map[string]*instance
	builds  map[string]*sync.Mutex // per artifact: one build at a time
	epoch   string
	version uint64
	wg      sync.WaitGroup
}

// New checks cfg and prepares the agent's folders.
func New(cfg Config) (*Agent, error) {
	cfg.defaults()
	if !nodeName.MatchString(cfg.Name) {
		return nil, fmt.Errorf("agent: node name %q must be lowercase letters, digits and -", cfg.Name)
	}
	cps, err := endpoints.Parse(cfg.ControlPlane)
	if err != nil {
		return nil, fmt.Errorf("agent: %w", err)
	}
	for _, d := range []string{"artifacts", "builds", "apps", "run"} {
		if err := os.MkdirAll(filepath.Join(cfg.DataDir, d), 0o700); err != nil {
			return nil, err
		}
	}
	a := &Agent{cfg: cfg, http: &http.Client{}, insts: map[string]*instance{}, builds: map[string]*sync.Mutex{},
		beat: make(chan struct{}, 1), cps: cps}
	a.ship = &shipper{a: a, max: 10_000}
	if cfg.Isolate {
		if a.iso, err = newIsolation(cfg.DataDir, cfg.Hide, cfg.Log); err != nil {
			return nil, err // never fall back to running untrusted code unisolated
		}
		cfg.Log.Info("apps run isolated", "limits", a.iso.cg != nil)
	}
	a.reapOrphans()
	return a, nil
}

// Each running app's process group is recorded in run/<instance>, and the
// record removed when the app stops. Records left at start-up belong to an
// agent that crashed: its apps are still running, unknown to anyone, holding
// ports. They are stopped before this agent starts its own, so nothing runs
// twice. (Process groups are numbered like processes, and a number is not
// reused while the group exists; one freed and reused in the short window
// of an agent restart is the remaining, accepted risk.)
func (a *Agent) reapOrphans() {
	entries, _ := os.ReadDir(filepath.Join(a.cfg.DataDir, "run"))
	for _, e := range entries {
		path := filepath.Join(a.cfg.DataDir, "run", e.Name())
		b, _ := os.ReadFile(path)
		pgid, err := strconv.Atoi(strings.TrimSpace(string(b)))
		if err == nil && pgid > 1 && syscall.Kill(-pgid, 0) == nil {
			a.cfg.Log.Warn("stopping an app left running by a previous agent", "instance", e.Name(), "pgid", pgid)
			syscall.Kill(-pgid, syscall.SIGTERM)
			for i := 0; i < 30 && syscall.Kill(-pgid, 0) == nil; i++ {
				time.Sleep(100 * time.Millisecond)
			}
			syscall.Kill(-pgid, syscall.SIGKILL)
		}
		os.Remove(path)
	}
}

func (a *Agent) runFile(id string) string { return filepath.Join(a.cfg.DataDir, "run", id) }

// Run works until ctx ends, then stops every app copy on this node.
func (a *Agent) Run(ctx context.Context) error {
	a.cfg.Log.Info("agent started", "node", a.cfg.Name, "control_plane", a.cfg.ControlPlane, "capacity_mb", a.cfg.CapacityMB)
	var loops sync.WaitGroup
	loops.Add(2)
	go func() { defer loops.Done(); a.ship.run(ctx) }()
	go func() { defer loops.Done(); a.heartbeatLoop(ctx) }()
	a.assignmentsLoop(ctx)
	loops.Wait()
	a.stopAll()
	// A planned shutdown says goodbye, so the control plane moves this
	// node's apps now instead of waiting for the lease to run out (only a
	// crash should cost that wait).
	lctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := a.do(lctx, http.MethodPost, "/v1/nodes/"+a.cfg.Name+"/leave", struct{}{}, nil); err == nil {
		a.cfg.Log.Info("left the cluster")
	}
	return nil
}

// Status lists this node's app copies (for tests and diagnostics).
func (a *Agent) Status() []agentapi.InstanceStatus {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]agentapi.InstanceStatus, 0, len(a.insts))
	for _, in := range a.insts {
		out = append(out, in.snapshot())
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// ---- talking to the control plane

// Partition cuts this agent off from the control plane, as a network
// failure or a crashed machine would (for tests and chaos drills).
func (a *Agent) Partition() { a.partitioned.Store(true) }

func (a *Agent) do(ctx context.Context, method, path string, body, out any) error {
	if a.partitioned.Load() {
		return fmt.Errorf("%s %s: network partitioned", method, path)
	}
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	base := a.cps.Base()
	req, err := http.NewRequestWithContext(ctx, method, base+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+a.cfg.Token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := a.http.Do(req)
	if err != nil {
		if endpoints.Unreachable(err) {
			a.cps.Failed(base) // a standby, or a control plane that stopped: try the next
		}
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("%s %s: %s %s", method, path, resp.Status, strings.TrimSpace(string(msg)))
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func (a *Agent) heartbeatLoop(ctx context.Context) {
	t := time.NewTicker(a.cfg.Heartbeat)
	defer t.Stop()
	failing := false
	for {
		// Logs first: once the control plane hears a copy is ready, a deploy can
		// report "live", and its start-up lines should already be readable.
		a.ship.flush(ctx)
		hb := agentapi.Heartbeat{Addr: a.cfg.Addr, CapacityMB: a.cfg.CapacityMB, Instances: a.Status()}
		cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		err := a.do(cctx, http.MethodPost, "/v1/nodes/"+a.cfg.Name+"/heartbeat", hb, &agentapi.HeartbeatReply{})
		cancel()
		if err != nil && ctx.Err() == nil && !failing {
			a.cfg.Log.Warn("control plane unreachable; apps keep running", "err", err)
		}
		failing = err != nil
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-a.beat: // a copy became ready, crashed or failed: tell the control plane at once
		}
	}
}

// nudge asks the heartbeat loop to report now. Changes that arrive while a
// report is being sent are folded into the next one.
func (a *Agent) nudge() {
	select {
	case a.beat <- struct{}{}:
	default:
	}
}

func (a *Agent) assignmentsLoop(ctx context.Context) {
	delay := time.Second
	for ctx.Err() == nil {
		a.mu.Lock()
		q := url.Values{"epoch": {a.epoch}, "after": {fmt.Sprint(a.version)}}
		a.mu.Unlock()
		cctx, cancel := context.WithTimeout(ctx, 40*time.Second) // longer than the server's hold
		var as agentapi.Assignments
		err := a.do(cctx, http.MethodGet, "/v1/nodes/"+a.cfg.Name+"/assignments?"+q.Encode(), nil, &as)
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(delay):
			}
			delay = min(delay*2, 10*time.Second)
			continue
		}
		delay = time.Second
		a.apply(ctx, as)
	}
}

// apply makes this node run exactly the assigned copies.
func (a *Agent) apply(ctx context.Context, as agentapi.Assignments) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if as.Epoch == a.epoch && as.Version == a.version {
		return
	}
	a.epoch, a.version = as.Epoch, as.Version
	want := map[string]agentapi.Assignment{}
	for _, asg := range as.Assignments {
		want[asg.ID] = asg
	}
	for id, in := range a.insts {
		if _, ok := want[id]; !ok {
			close(in.stop) // its supervisor stops the process and exits
			delete(a.insts, id)
		}
	}
	for id, asg := range want {
		if _, ok := a.insts[id]; ok {
			continue
		}
		in := &instance{asg: asg, stop: make(chan struct{}), done: make(chan struct{}),
			status:  agentapi.InstanceStatus{ID: id, App: asg.App, Release: asg.Release, Gen: asg.Gen, State: agentapi.Building},
			changed: a.nudge}
		a.insts[id] = in
		a.wg.Add(1)
		go a.supervise(ctx, in)
	}
	a.purgeData(as.Apps)
}

// purgeData deletes the data of apps that no longer exist anywhere.
func (a *Agent) purgeData(apps []string) {
	exists := map[string]bool{}
	for _, app := range apps {
		exists[app] = true
	}
	entries, _ := os.ReadDir(filepath.Join(a.cfg.DataDir, "apps"))
	for _, e := range entries {
		if !exists[e.Name()] {
			a.cfg.Log.Info("deleting data of a deleted app", "app", e.Name())
			os.RemoveAll(filepath.Join(a.cfg.DataDir, "apps", e.Name()))
		}
	}
}

func (a *Agent) stopAll() {
	a.mu.Lock()
	for id, in := range a.insts {
		close(in.stop)
		delete(a.insts, id)
	}
	a.mu.Unlock()
	a.wg.Wait()
	a.ship.flush(context.Background())
}

// ---- one app copy

type instance struct {
	asg  agentapi.Assignment
	stop chan struct{}
	done chan struct{}

	mu      sync.Mutex
	status  agentapi.InstanceStatus
	proc    runtime.Instance
	changed func() // reports a state change without waiting for the heartbeat tick
}

func (in *instance) snapshot() agentapi.InstanceStatus {
	in.mu.Lock()
	defer in.mu.Unlock()
	return in.status
}

func (in *instance) set(f func(*agentapi.InstanceStatus)) {
	in.mu.Lock()
	f(&in.status)
	in.mu.Unlock()
	if in.changed != nil {
		in.changed()
	}
}

// backoff: 1 s doubling to 60 s, like Kubernetes' CrashLoopBackOff.
func backoff(n int) time.Duration {
	return min(time.Second<<min(n, 6), time.Minute)
}

// sleep waits d, or returns false if the copy is being stopped meanwhile.
func (in *instance) sleep(ctx context.Context, d time.Duration) bool {
	select {
	case <-in.stop:
		return false
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

func (a *Agent) supervise(ctx context.Context, in *instance) {
	defer a.wg.Done()
	defer close(in.done)
	asg := in.asg
	system := func(format string, args ...any) {
		a.ship.add(agentapi.LogLine{App: asg.App, Release: asg.Release, Time: time.Now(), Stream: logstore.System,
			Line: fmt.Sprintf("[%s] ", a.cfg.Name) + fmt.Sprintf(format, args...)})
	}

	var dir string
	var img oci.Image
	for attempt := 0; ; attempt++ {
		var err error
		if asg.Image != "" {
			img, err = a.pullImage(ctx, asg)
		} else {
			dir, err = a.prepare(ctx, asg)
		}
		if err == nil {
			break
		}
		in.set(func(s *agentapi.InstanceStatus) { s.State, s.Error = agentapi.Failed, err.Error() })
		system("build failed: %v", err)
		if !in.sleep(ctx, backoff(attempt+2)) {
			return
		}
	}

	everReady := false
	healthySince := time.Time{}
	for crashes := 0; ; {
		port, err := runtime.FreePort()
		if err != nil {
			in.set(func(s *agentapi.InstanceStatus) { s.State, s.Error = agentapi.Failed, err.Error() })
			return
		}
		in.set(func(s *agentapi.InstanceStatus) { s.State, s.Port, s.Error = agentapi.Starting, 0, "" })
		data := filepath.Join(a.cfg.DataDir, "apps", asg.App)
		os.MkdirAll(data, 0o700)
		stdout := logstore.NewLineWriter(a.ship.appender(asg.App, false), a.cfg.MaxLine, logstore.Stdout, asg.Release, asg.Redact)
		stderr := logstore.NewLineWriter(a.ship.appender(asg.App, false), a.cfg.MaxLine, logstore.Stderr, asg.Release, asg.Redact)
		env := append(append([]string{}, asg.Env...), "HAVEN_DATA_DIR="+data, "HAVEN_SQLITE_PATH="+filepath.Join(data, "app.db"),
			"HAVEN_NODE="+a.cfg.Name, "HAVEN_INSTANCE="+asg.ID)
		system("starting release %s on port %d", asg.Release, port)
		spec := runtime.Spec{Dir: dir, Command: asg.Start, Port: port, Env: env, Log: stdout, Stderr: stderr}
		if asg.Image != "" {
			// The image's own command, environment and folder; the data
			// folder appears at /data inside it.
			spec.Argv, spec.Dir = img.Config.Argv(), img.Config.Config.WorkingDir
			if spec.Dir == "" {
				spec.Dir = "/"
			}
			spec.Env = append(append(append([]string{}, img.Config.Config.Env...), asg.Env...),
				"HAVEN_DATA_DIR=/data", "HAVEN_SQLITE_PATH=/data/app.db", "HAVEN_NODE="+a.cfg.Name, "HAVEN_INSTANCE="+asg.ID)
		}
		unlimit := func() int { return 0 }
		if a.iso != nil && asg.Image != "" {
			spec.Sandbox, err = a.iso.forImage(asg.App, img.Rootfs, data)
			if err == nil {
				spec.Sandbox.Scratch = asg.Scratch
				unlimit, err = a.iso.limit(spec.Sandbox, asg.ID, sandbox.Limits{MemoryMB: asg.MemoryMB, PIDs: 512})
			}
			if err != nil {
				in.set(func(s *agentapi.InstanceStatus) { s.State, s.Error = agentapi.Failed, err.Error() })
				system("cannot isolate the app: %v", err)
				return
			}
			// Its own network: it listens on its own port (the image's, or
			// 8080) and the host's port forwards to it.
			slot, serr := a.netSlot()
			if serr != nil {
				unlimit()
				in.set(func(s *agentapi.InstanceStatus) { s.State, s.Error = agentapi.Failed, serr.Error() })
				system("cannot give the app a network: %v", serr)
				return
			}
			nw := sandbox.NetFor(slot)
			inner := imagePort(img.Config)
			spec.Sandbox.NewNet, spec.InnerPort, spec.Setup = true, inner, nw.Setup
			var fwd *forwarder
			limitDone := unlimit
			unlimit = func() int {
				if fwd != nil {
					fwd.Close()
				}
				nw.Remove()
				a.freeSlot(slot)
				return limitDone()
			}
			startFwd := func() error {
				var ferr error
				fwd, ferr = forward(port, fmt.Sprintf("%s:%d", nw.IP, inner))
				return ferr
			}
			spec.Setup = func(pid int) error {
				if err := nw.Setup(pid); err != nil {
					return err
				}
				return startFwd()
			}
			if len(asg.Egress) > 0 {
				stopEgress, eerr := a.startEgress(asg, &spec, 0, nw, system)
				if eerr != nil {
					unlimit()
					in.set(func(s *agentapi.InstanceStatus) { s.State, s.Error = agentapi.Failed, eerr.Error() })
					system("cannot set up the egress allow list: %v", eerr)
					return
				}
				prev := unlimit
				unlimit = func() int { stopEgress(); return prev() }
			}
		} else if a.iso != nil && asg.Start != "" {
			spec.Sandbox, err = a.iso.forRun(asg.App, dir, data)
			if err == nil {
				unlimit, err = a.iso.limit(spec.Sandbox, asg.ID, sandbox.Limits{MemoryMB: asg.MemoryMB, PIDs: 512})
			}
			if err == nil && len(asg.Egress) > 0 {
				var stopEgress func()
				if stopEgress, err = a.startEgress(asg, &spec, spec.Sandbox.UID, sandbox.Net{}, system); err == nil {
					prev := unlimit
					unlimit = func() int { stopEgress(); return prev() }
				} else {
					unlimit()
				}
			}
			if err != nil {
				in.set(func(s *agentapi.InstanceStatus) { s.State, s.Error = agentapi.Failed, err.Error() })
				system("cannot isolate the app: %v", err)
				return
			}
		}
		if asg.Image == "" && !loopback(a.cfg.Addr) {
			// Apps listen on 127.0.0.1 only; routers on other machines
			// reach this copy at this machine's address, through a
			// forwarder on the same port (image copies have theirs).
			fw, ferr := forwardOn(net.JoinHostPort(a.cfg.Addr, strconv.Itoa(port)), fmt.Sprintf("127.0.0.1:%d", port))
			if ferr != nil {
				unlimit()
				in.set(func(s *agentapi.InstanceStatus) { s.State, s.Error = agentapi.Failed, ferr.Error() })
				system("cannot open the app to other machines: %v", ferr)
				return
			}
			prev := unlimit
			unlimit = func() int { fw.Close(); return prev() }
		}
		proc, err := runtime.Start(spec)
		if err == nil {
			wctx, cancel := context.WithTimeout(ctx, a.cfg.StartTimeout)
			go func() { // being removed while starting ends the wait
				select {
				case <-in.stop:
					cancel()
				case <-wctx.Done():
				}
			}()
			err = runtime.WaitReady(wctx, proc)
			cancel()
			if err != nil {
				stopCtx, c := context.WithTimeout(context.Background(), 5*time.Second)
				proc.Stop(stopCtx)
				c()
			}
		}
		if err != nil {
			stdout.Close()
			stderr.Close()
			if unlimit() > 0 {
				system("stopped by the kernel: over its memory limit of %d MB", asg.MemoryMB)
			}
			select {
			case <-in.stop:
				return
			default:
			}
			state := agentapi.Failed // never answered: a bad release, not a crash
			if everReady {
				state = agentapi.Crashed
			}
			in.set(func(s *agentapi.InstanceStatus) {
				s.State, s.Error, s.Port = state, err.Error(), 0
				s.Restarts = crashes
			})
			system("did not start: %v", err)
			crashes++
			if !in.sleep(ctx, backoff(crashes)) {
				return
			}
			continue
		}

		if pg, ok := proc.(interface{ Pgid() int }); ok {
			os.WriteFile(a.runFile(asg.ID), []byte(strconv.Itoa(pg.Pgid())), 0o600)
		}
		everReady = true
		healthySince = time.Now()
		in.mu.Lock()
		in.proc = proc
		in.status.State, in.status.Port, in.status.Error, in.status.Restarts = agentapi.Ready, port, "", crashes
		in.mu.Unlock()
		a.nudge()

		select {
		case <-in.stop:
			stopCtx, c := context.WithTimeout(context.Background(), 10*time.Second)
			proc.Stop(stopCtx)
			c()
			stdout.Close()
			stderr.Close()
			os.Remove(a.runFile(asg.ID))
			unlimit()
			return
		case <-ctx.Done(): // the node is shutting down
			stopCtx, c := context.WithTimeout(context.Background(), 10*time.Second)
			proc.Stop(stopCtx)
			c()
			stdout.Close()
			stderr.Close()
			os.Remove(a.runFile(asg.ID))
			unlimit()
			return
		case <-proc.Done():
			stdout.Close()
			stderr.Close()
			os.Remove(a.runFile(asg.ID))
			if unlimit() > 0 {
				system("stopped by the kernel: over its memory limit of %d MB", asg.MemoryMB)
			}
			if time.Since(healthySince) > time.Minute {
				crashes = 0 // it had been healthy: start the back-off over
			}
			crashes++
			wait := backoff(crashes - 1)
			in.set(func(s *agentapi.InstanceStatus) {
				s.State, s.Error, s.Port, s.Restarts = agentapi.Crashed, fmt.Sprint(proc.Err()), 0, crashes
			})
			system("exited: %v; restarting in %s", proc.Err(), wait)
			if !in.sleep(ctx, wait) {
				return
			}
		}
	}
}

// Kill ends an app copy's process without stopping its supervisor, as a
// crash would (for tests and chaos drills).
func (a *Agent) Kill(app string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, in := range a.insts {
		in.mu.Lock()
		p := in.proc
		in.mu.Unlock()
		if in.asg.App == app && p != nil {
			p.Stop(context.Background())
			return true
		}
	}
	return false
}

// ---- artifacts and builds

// prepare returns a built copy of the assignment's release: the artifact is
// downloaded once, its SHA-256 checked against the name the control plane
// gave, unpacked with the same untrusted-archive rules as uploads, and built
// once per node. Copies of the same release on this node share the build.
func (a *Agent) prepare(ctx context.Context, asg agentapi.Assignment) (string, error) {
	if !artifactName.MatchString(asg.Artifact) {
		return "", fmt.Errorf("bad artifact name %q", asg.Artifact)
	}
	a.mu.Lock()
	lock := a.builds[asg.App+"/"+asg.Artifact]
	if lock == nil {
		lock = &sync.Mutex{}
		a.builds[asg.App+"/"+asg.Artifact] = lock
	}
	a.mu.Unlock()
	lock.Lock()
	defer lock.Unlock()

	// Per app: two apps with identical code still never share a build
	// folder (each app's users own its own).
	build := filepath.Join(a.cfg.DataDir, "builds", asg.App, asg.Artifact)
	src := filepath.Join(build, "src")
	if _, err := os.Stat(filepath.Join(build, ".built")); err == nil {
		return src, nil
	}
	archivePath, err := a.download(ctx, asg.Artifact)
	if err != nil {
		return "", err
	}
	os.RemoveAll(build)
	if err := os.MkdirAll(src, 0o755); err != nil {
		return "", err
	}
	f, err := os.Open(archivePath)
	if err != nil {
		return "", err
	}
	err = archive.Extract(f, src, archive.DefaultLimits)
	f.Close()
	if err != nil {
		return "", err
	}
	out := logstore.NewLineWriter(a.ship.appender(asg.App, true), a.cfg.MaxLine, logstore.Stdout, asg.Release, nil)
	defer out.Close()
	var sb *sandbox.Config
	if a.iso != nil && len(asg.Build) > 0 {
		if sb, err = a.iso.forBuild(asg.App, src); err != nil {
			return "", err
		}
		fmt.Fprintf(out, "==> [%s] Building isolated: own user, no access to metadata or private networks\n", a.cfg.Name)
	}
	for _, step := range asg.Build {
		fmt.Fprintf(out, "==> [%s] Running: %s\n", a.cfg.Name, strings.Join(step, " "))
		bctx, cancel := context.WithTimeout(ctx, a.cfg.BuildTimeout)
		unlimit := func() int { return 0 }
		if sb != nil {
			if unlimit, err = a.iso.limit(sb, "build-"+asg.ID, sandbox.Limits{MemoryMB: 1024, PIDs: 1024}); err != nil {
				cancel()
				return "", err
			}
		}
		err := runtime.RunIn(bctx, sb, src, step, out)
		if unlimit() > 0 {
			fmt.Fprintf(out, "==> [%s] The build went over its memory limit of 1024 MB\n", a.cfg.Name)
		}
		cancel()
		if err != nil {
			fmt.Fprintf(out, "==> [%s] Build failed: %v\n", a.cfg.Name, err)
			return "", fmt.Errorf("build step failed: %w", err)
		}
	}
	return src, os.WriteFile(filepath.Join(build, ".built"), nil, 0o644)
}

// download fetches an artifact and checks it is exactly what was assigned.
func (a *Agent) download(ctx context.Context, sha string) (string, error) {
	final := filepath.Join(a.cfg.DataDir, "artifacts", sha+".tar.gz")
	if _, err := os.Stat(final); err == nil {
		return final, nil
	}
	base := a.cps.Base()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/v1/artifacts/"+sha, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+a.cfg.Token)
	resp, err := a.http.Do(req)
	if err != nil && endpoints.Unreachable(err) {
		a.cps.Failed(base)
	}
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("downloading artifact: %s", resp.Status)
	}
	tmp, err := os.CreateTemp(filepath.Dir(final), ".download-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	h := sha256.New()
	_, err = io.Copy(io.MultiWriter(tmp, h), io.LimitReader(resp.Body, 500<<20))
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != sha {
		return "", fmt.Errorf("artifact checksum mismatch: got %s, want %s", got, sha)
	}
	return final, os.Rename(tmp.Name(), final)
}

// ---- log shipping

// shipper batches log lines to the control plane. Its buffer is bounded: if
// the control plane is unreachable for long, the oldest lines are dropped
// (and counted) rather than letting a chatty app exhaust the node's memory.
type shipper struct {
	a   *Agent
	max int

	sending sync.Mutex // one batch in flight at a time, so lines arrive in order

	mu      sync.Mutex
	buf     []agentapi.LogLine
	dropped int
}

func (s *shipper) add(l agentapi.LogLine) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.buf) >= s.max {
		s.buf = s.buf[1:]
		s.dropped++
	}
	s.buf = append(s.buf, l)
}

type appender struct {
	s     *shipper
	app   string
	build bool
}

func (ap appender) Append(t time.Time, stream byte, release, line string) (uint64, error) {
	ap.s.add(agentapi.LogLine{App: ap.app, Release: release, Time: t, Stream: stream, Line: line, Build: ap.build})
	return 0, nil
}

func (s *shipper) appender(app string, build bool) logstore.Appender {
	return appender{s: s, app: app, build: build}
}

func (s *shipper) run(ctx context.Context) {
	t := time.NewTicker(200 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.flush(ctx)
		}
	}
}

func (s *shipper) flush(ctx context.Context) {
	s.sending.Lock()
	defer s.sending.Unlock()
	s.mu.Lock()
	batch := agentapi.LogBatch{Lines: s.buf, Dropped: s.dropped}
	s.buf, s.dropped = nil, 0
	s.mu.Unlock()
	if len(batch.Lines) == 0 && batch.Dropped == 0 {
		return
	}
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := s.a.do(cctx, http.MethodPost, "/v1/nodes/"+s.a.cfg.Name+"/logs", batch, nil); err != nil {
		// Put the lines back in front; add() will drop the oldest if full.
		s.mu.Lock()
		s.buf = append(batch.Lines, s.buf...)
		if over := len(s.buf) - s.max; over > 0 {
			s.buf = s.buf[over:]
			s.dropped += over
		}
		s.dropped += batch.Dropped
		s.mu.Unlock()
	}
}

// pullImage fetches an image app's image, checking every byte against its
// digest. Images only ever run isolated: their code is a stranger's, and
// they expect to be the whole filesystem.
func (a *Agent) pullImage(ctx context.Context, asg agentapi.Assignment) (oci.Image, error) {
	if a.iso == nil {
		return oci.Image{}, errors.New("container images need an isolated agent (haven-agent --isolate)")
	}
	ref, err := oci.ParseRef(asg.Image)
	if err != nil {
		return oci.Image{}, err
	}
	if ref.Digest == "" {
		return oci.Image{}, errors.New("the image is not pinned to a digest")
	}
	out := logstore.NewLineWriter(a.ship.appender(asg.App, true), a.cfg.MaxLine, logstore.Stdout, asg.Release, nil)
	defer out.Close()
	fmt.Fprintf(out, "==> [%s] Pulling %s\n", a.cfg.Name, ref)
	start := time.Now()
	img, err := oci.Pull(ctx, a.cfg.Registry, ref, goruntime.GOARCH, filepath.Join(a.cfg.DataDir, "oci"))
	if err != nil {
		fmt.Fprintf(out, "==> [%s] Pull failed: %v\n", a.cfg.Name, err)
		return oci.Image{}, err
	}
	if len(img.Config.Argv()) == 0 {
		return oci.Image{}, errors.New("the image has no entrypoint or command")
	}
	fmt.Fprintf(out, "==> [%s] Image %s for linux/%s ready in %s; runs: %s\n", a.cfg.Name, img.Digest[:19], goruntime.GOARCH,
		time.Since(start).Round(time.Millisecond), strings.Join(img.Config.Argv(), " "))
	return img, nil
}
