// Package controlplane is Haven's brain on one machine (M1): it accepts
// uploads, builds and starts releases, swaps traffic to a new release only
// once it answers, keeps the current release of every app running, and
// publishes the routing table that the edge router watches.
//
// Design in one paragraph: the store holds desired state (each app's current
// release). A reconciler compares it with actual state (running instances)
// every second and fixes any difference: it starts what should run, restarts
// what crashed (with exponential backoff), and stops what should not run.
// Deploys are the only other writer; a per-app lock keeps a deploy and the
// reconciler from acting on the same app at once.
package controlplane

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"sync"
	"time"

	"github.com/Kanchi11/haven/internal/auth"
	"github.com/Kanchi11/haven/internal/authz"
	"github.com/Kanchi11/haven/internal/detect"
	"github.com/Kanchi11/haven/internal/logstore"
	"github.com/Kanchi11/haven/internal/runtime"
	"github.com/Kanchi11/haven/internal/store"
	"github.com/Kanchi11/haven/internal/vault"
)

// Config configures a Server.
type Config struct {
	DataDir      string        // state.json and every release's files
	Domain       string        // apps are served at <app>.<Domain>
	PublicPort   int           // the router's port, for URLs shown to users
	BuildTimeout time.Duration // per build step
	StartTimeout time.Duration // for a new instance to answer HTTP
	KeepReleases int           // release folders kept per app, current included
	DevLogin     bool          // allow password-less sign-in from this machine (development only)
	Log          *slog.Logger
}

func (c *Config) defaults() {
	if c.Domain == "" {
		c.Domain = "localhost"
	}
	if c.PublicPort == 0 {
		c.PublicPort = 8080
	}
	if c.BuildTimeout == 0 {
		c.BuildTimeout = 10 * time.Minute
	}
	if c.StartTimeout == 0 {
		c.StartTimeout = 60 * time.Second
	}
	if c.KeepReleases == 0 {
		c.KeepReleases = 3
	}
	if c.Log == nil {
		c.Log = slog.Default()
	}
}

// running is the instance serving an app's current release.
type running struct {
	release  string
	inst     runtime.Instance
	closeLog func() // flushes the app's last partial line
	started  time.Time
	restarts int       // consecutive crashes
	retryAt  time.Time // earliest restart after a crash
	crashed  bool
}

// Server is the control plane.
type Server struct {
	cfg     Config
	store   store.Store
	secrets *auth.Secrets

	authz    *authz.Engine
	tuplesMu sync.Mutex // serialises permission writes and their saving

	vault *vault.Vault
	logs  *logstore.Store // each app's output
	audit *logstore.Store // who did what, per app, plus "_platform" for all

	mu      sync.Mutex
	running map[string]*running // by app
	locks   map[string]*sync.Mutex

	routesMu      sync.Mutex
	epoch         string // random per start; versions restart at 0 with it
	routesVersion uint64
	routesChanged chan struct{} // closed and replaced on every change

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// New opens the store in cfg.DataDir, marks deploys interrupted by a restart
// as failed, and starts the reconciler (which restarts every app's current
// release). Call Close to stop everything.
func New(cfg Config) (*Server, error) {
	cfg.defaults()
	if err := os.MkdirAll(cfg.DataDir, 0o755); err != nil {
		return nil, err
	}
	st, err := store.OpenFile(filepath.Join(cfg.DataDir, "state.json"))
	if err != nil {
		return nil, err
	}
	err = st.Update(func(s *store.State) error {
		for _, r := range s.Releases {
			if r.Status == store.Building || r.Status == store.Starting {
				r.Status, r.Error, r.Finished = store.Failed, "control plane restarted during the deploy", time.Now()
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	secrets, err := auth.LoadOrCreateSecrets(cfg.DataDir)
	if err != nil {
		return nil, err
	}
	engine := authz.New(authz.HavenSchema)
	var saved []authz.Tuple
	st.View(func(s *store.State) { saved = s.Tuples })
	if _, err := engine.Write(saved, nil); err != nil {
		return nil, fmt.Errorf("saved permissions do not fit the schema: %w", err)
	}
	v, err := vault.New(secrets.MasterKey)
	if err != nil {
		return nil, err
	}
	logs, err := logstore.Open(filepath.Join(cfg.DataDir, "logs"), logstore.DefaultLimits)
	if err != nil {
		return nil, err
	}
	audit, err := logstore.Open(filepath.Join(cfg.DataDir, "audit"),
		logstore.Limits{SegmentBytes: 8 << 20, MaxBytes: 256 << 20, MaxLine: 4 << 10})
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Server{
		cfg: cfg, store: st, secrets: secrets, authz: engine, vault: v, logs: logs, audit: audit,
		running: map[string]*running{}, locks: map[string]*sync.Mutex{},
		routesChanged: make(chan struct{}),
		epoch:         newEpoch(),
		ctx:           ctx, cancel: cancel,
	}
	s.wg.Add(1)
	go s.reconcileLoop()
	return s, nil
}

// Close stops the reconciler, waits for deploys in progress, and stops every
// app gracefully.
func (s *Server) Close() {
	s.cancel()
	s.wg.Wait()
	s.mu.Lock()
	defer s.mu.Unlock()
	var stops sync.WaitGroup
	for app, r := range s.running {
		stops.Add(1)
		go func(r *running) {
			defer stops.Done()
			s.stopInstance(r)
		}(r)
		delete(s.running, app)
	}
	stops.Wait()
	s.logs.Close()
	s.audit.Close()
}

func (s *Server) appLock(app string) *sync.Mutex {
	s.mu.Lock()
	defer s.mu.Unlock()
	l, ok := s.locks[app]
	if !ok {
		l = &sync.Mutex{}
		s.locks[app] = l
	}
	return l
}

// ---- names, paths, URLs

var appName = regexp.MustCompile(`^[a-z]([a-z0-9-]{0,38}[a-z0-9])?$`)

var reserved = map[string]bool{"www": true, "api": true, "admin": true, "haven": true, "login": true, "auth": true, "console": true}

// ValidName reports whether name can be an app name (a DNS label: it becomes
// part of a hostname).
func ValidName(name string) error {
	if !appName.MatchString(name) {
		return fmt.Errorf("app name %q must be 1-40 lowercase letters, digits or '-', starting with a letter", name)
	}
	if reserved[name] {
		return fmt.Errorf("app name %q is reserved", name)
	}
	return nil
}

func (s *Server) appDir(app string) string { return filepath.Join(s.cfg.DataDir, "apps", app) }
func (s *Server) releaseDir(app, id string) string {
	return filepath.Join(s.appDir(app), "releases", id)
}

// Host is the hostname an app is served at.
func (s *Server) Host(app string) string { return app + "." + s.cfg.Domain }

// URL is the address shown to users.
func (s *Server) URL(app string) string {
	if s.cfg.PublicPort == 80 {
		return "http://" + s.Host(app)
	}
	return fmt.Sprintf("http://%s:%d", s.Host(app), s.cfg.PublicPort)
}

func newEpoch() string {
	b := make([]byte, 8)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func newReleaseID() string {
	b := make([]byte, 3)
	rand.Read(b)
	return time.Now().UTC().Format("20060102-150405") + "-" + hex.EncodeToString(b)
}

// ---- deploys

// CreateRelease registers a new release whose source is already unpacked in
// srcDir (inside its release folder) and builds it in the background.
// It returns the release as created.
func (s *Server) CreateRelease(app, id string) (*store.Release, error) {
	rel := &store.Release{ID: id, App: app, Status: store.Building, Created: time.Now()}
	err := s.store.Update(func(st *store.State) error {
		if st.Apps[app] == nil {
			st.Apps[app] = &store.App{Name: app, Created: time.Now()}
		}
		st.Releases[id] = rel
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.deploy(app, id)
	}()
	return rel, nil
}

// NewReleaseDir returns a fresh release ID and its (empty) source folder.
func (s *Server) NewReleaseDir(app string) (id, srcDir string, err error) {
	id = newReleaseID()
	srcDir = filepath.Join(s.releaseDir(app, id), "src")
	return id, srcDir, os.MkdirAll(srcDir, 0o755)
}

func (s *Server) deploy(app, id string) {
	lock := s.appLock(app)
	lock.Lock()
	defer lock.Unlock()

	dir := s.releaseDir(app, id)
	src := filepath.Join(dir, "src")
	buildLog, err := os.OpenFile(filepath.Join(dir, "build.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		s.fail(id, nil, err)
		return
	}
	defer buildLog.Close()
	say := func(format string, args ...any) { fmt.Fprintf(buildLog, "==> "+format+"\n", args...) }

	plan, err := detect.Detect(src)
	if err != nil {
		s.fail(id, say, err)
		return
	}
	say("Detected %s app: %s", plan.Kind, plan.Reason)
	if err := s.setRelease(id, func(r *store.Release) { r.Plan = &plan }); err != nil {
		s.fail(id, say, err)
		return
	}
	for _, step := range plan.Build {
		say("Running: %s", joinArgs(step))
		ctx, cancel := context.WithTimeout(s.ctx, s.cfg.BuildTimeout)
		err := runtime.Run(ctx, src, step, buildLog)
		cancel()
		if err != nil {
			s.fail(id, say, fmt.Errorf("build step failed: %w", err))
			return
		}
	}
	if err := s.setRelease(id, func(r *store.Release) { r.Status = store.Starting }); err != nil {
		s.fail(id, say, err)
		return
	}
	if plan.Start == "" {
		say("Starting static file server")
	} else {
		say("Starting: %s", plan.Start)
	}
	r, err := s.startInstance(app, id, plan)
	if err != nil {
		s.fail(id, say, err)
		return
	}

	if err := s.swapIn(app, id, r); err != nil {
		s.fail(id, say, err)
		return
	}
	say("Live at %s", s.URL(app))
	s.auditf(app, "", "deploy.live", "release %s is live", id)
	s.prune(app)
}

// swapIn makes instance r (of release id) the one serving app: record it as
// current, publish the route, and stop the old instance once the router has
// switched. The caller holds the app's lock.
func (s *Server) swapIn(app, id string, r *running) error {
	s.mu.Lock()
	old := s.running[app]
	s.running[app] = r
	s.mu.Unlock()
	err := s.store.Update(func(st *store.State) error {
		a := st.Apps[app]
		if prev := st.Releases[a.Current]; prev != nil && prev.ID != id {
			prev.Status = store.Superseded
		}
		a.Current = id
		rel := st.Releases[id]
		if rel.Status != store.Live {
			rel.Status, rel.Finished = store.Live, time.Now()
		}
		return nil
	})
	if err != nil {
		s.mu.Lock()
		s.running[app] = old
		s.mu.Unlock()
		s.stopInstance(r)
		return err
	}
	s.publishRoutes()
	if old != nil {
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			time.Sleep(2 * time.Second) // let the router switch and in-flight requests finish
			s.stopInstance(old)
		}()
	}
	return nil
}

// Restart starts a fresh instance of the current release (to pick up new
// secrets) and swaps it in without downtime. An app not running yet is left
// to the reconciler.
func (s *Server) Restart(app string) error {
	lock := s.appLock(app)
	lock.Lock()
	defer lock.Unlock()
	var current string
	var plan *detect.Plan
	s.store.View(func(st *store.State) {
		if a := st.Apps[app]; a != nil {
			current = a.Current
			if r := st.Releases[current]; r != nil {
				plan = r.Plan
			}
		}
	})
	if current == "" || plan == nil {
		return nil
	}
	r, err := s.startInstance(app, current, *plan)
	if err != nil {
		return err
	}
	return s.swapIn(app, current, r)
}

func (s *Server) fail(id string, say func(string, ...any), err error) {
	if say != nil {
		say("Deploy failed: %v", err)
	}
	if rel, e := s.releaseByID(id); e == nil {
		s.auditf(rel.App, "", "deploy.failed", "release %s: %v", id, err)
	}
	s.cfg.Log.Warn("deploy failed", "release", id, "err", err)
	_ = s.setRelease(id, func(r *store.Release) {
		r.Status, r.Error, r.Finished = store.Failed, err.Error(), time.Now()
	})
}

func (s *Server) setRelease(id string, fn func(*store.Release)) error {
	return s.store.Update(func(st *store.State) error {
		r := st.Releases[id]
		if r == nil {
			return store.ErrNotFound
		}
		fn(r)
		return nil
	})
}

// DataDir is an app's persistent folder: it survives redeploys and is
// deleted with the app.
func (s *Server) DataDir(app string) string { return filepath.Join(s.appDir(app), "data") }

// startInstance starts a release with the app's secrets and data folder and
// waits until it answers HTTP. Output goes to the app's log, with secret
// values redacted.
func (s *Server) startInstance(app, id string, plan detect.Plan) (*running, error) {
	port, err := runtime.FreePort()
	if err != nil {
		return nil, err
	}
	secrets, err := s.secretValues(app)
	if err != nil {
		return nil, fmt.Errorf("reading secrets: %w", err)
	}
	data := s.DataDir(app)
	if err := os.MkdirAll(data, 0o700); err != nil {
		return nil, err
	}
	log, err := s.logs.Log(app)
	if err != nil {
		return nil, err
	}
	log.Append(time.Now(), logstore.System, id, fmt.Sprintf("starting release %s on port %d", id, port))
	stdout := logstore.NewLineWriter(log, logstore.Stdout, id, secrets)
	stderr := logstore.NewLineWriter(log, logstore.Stderr, id, secrets)
	closeLog := func() { stdout.Close(); stderr.Close(); log.Flush() }

	env := []string{"HAVEN_APP=" + app, "HAVEN_RELEASE=" + id, "HAVEN_URL=" + s.URL(app),
		"HAVEN_DATA_DIR=" + data, "HAVEN_SQLITE_PATH=" + filepath.Join(data, "app.db")}
	for name, value := range secrets {
		env = append(env, name+"="+value)
	}
	inst, err := runtime.Start(runtime.Spec{
		Dir: filepath.Join(s.releaseDir(app, id), "src"), Command: plan.Start, Port: port,
		Log: stdout, Stderr: stderr, Env: env,
	})
	if err != nil {
		closeLog()
		return nil, err
	}
	ctx, cancel := context.WithTimeout(s.ctx, s.cfg.StartTimeout)
	defer cancel()
	if err := runtime.WaitReady(ctx, inst); err != nil {
		stopCtx, c := context.WithTimeout(context.Background(), 5*time.Second)
		inst.Stop(stopCtx)
		c()
		closeLog()
		return nil, fmt.Errorf("%w (see: haven logs %s)", err, app)
	}
	return &running{release: id, inst: inst, closeLog: closeLog, started: time.Now()}, nil
}

func (s *Server) stopInstance(r *running) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = r.inst.Stop(ctx)
	if r.closeLog != nil {
		r.closeLog()
	}
}

// prune deletes the folders of all but the newest KeepReleases releases that
// are not current. Their records stay in the store.
func (s *Server) prune(app string) {
	var current string
	var ids []string
	s.store.View(func(st *store.State) {
		current = st.Apps[app].Current
		for _, r := range st.ReleasesOf(app) {
			if r.Status != store.Building && r.Status != store.Starting {
				ids = append(ids, r.ID)
			}
		}
	})
	sort.Sort(sort.Reverse(sort.StringSlice(ids)))
	kept := 0
	for _, id := range ids {
		if id == current || kept < s.cfg.KeepReleases-1 {
			if id != current {
				kept++
			}
			continue
		}
		_ = os.RemoveAll(s.releaseDir(app, id))
	}
}

// DeleteApp stops an app and removes it and all its releases.
func (s *Server) DeleteApp(app string) error {
	lock := s.appLock(app)
	lock.Lock()
	defer lock.Unlock()
	err := s.store.Update(func(st *store.State) error {
		if st.Apps[app] == nil {
			return store.ErrNotFound
		}
		delete(st.Apps, app)
		delete(st.Secrets, app)
		for id, r := range st.Releases {
			if r.App == app {
				delete(st.Releases, id)
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	s.mu.Lock()
	r := s.running[app]
	delete(s.running, app)
	s.mu.Unlock()
	s.publishRoutes()
	if r != nil {
		s.stopInstance(r)
	}
	var remove []authz.Tuple
	for _, t := range s.authz.Tuples() {
		if t.Object == appObject(app) {
			remove = append(remove, t)
		}
	}
	if err := s.writeTuples(nil, remove); err != nil {
		return err
	}
	// The app's own audit trail goes with it, so whoever takes the name next
	// cannot read it; the platform audit log keeps a record of the deletion.
	s.logs.Remove(app)
	s.audit.Remove(app)
	return os.RemoveAll(s.appDir(app))
}

// ---- reconciler

func (s *Server) reconcileLoop() {
	defer s.wg.Done()
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		s.reconcile()
		select {
		case <-s.ctx.Done():
			return
		case <-t.C:
		}
	}
}

// backoff is the wait before restart number n (1, 2, 4 ... 60 seconds), like
// Kubernetes' CrashLoopBackOff.
func backoff(n int) time.Duration {
	d := time.Second << min(n-1, 6)
	return min(d, 60*time.Second)
}

func (s *Server) reconcile() {
	desired := map[string]string{} // app -> release
	plans := map[string]detect.Plan{}
	s.store.View(func(st *store.State) {
		for name, a := range st.Apps {
			if r := st.Releases[a.Current]; r != nil && r.Plan != nil {
				desired[name] = a.Current
				plans[name] = *r.Plan
			}
		}
	})
	for app, release := range desired {
		lock := s.appLock(app)
		if !lock.TryLock() { // a deploy or delete is working on this app
			continue
		}
		s.reconcileApp(app, release, plans[app])
		lock.Unlock()
	}
}

func (s *Server) reconcileApp(app, release string, plan detect.Plan) {
	now := time.Now()
	restarts := 0
	s.mu.Lock()
	r := s.running[app]
	if r != nil && r.release == release {
		if !isDone(r.inst) {
			s.mu.Unlock()
			return // running as desired
		}
		justCrashed := !r.crashed
		if justCrashed {
			r.crashed = true
			if now.Sub(r.started) > time.Minute {
				r.restarts = 0 // it had been healthy; start the backoff over
			}
			r.restarts++
			r.retryAt = now.Add(backoff(r.restarts))
		}
		restarts = r.restarts
		retryAt := r.retryAt
		s.mu.Unlock()
		if justCrashed {
			if r.closeLog != nil {
				r.closeLog()
			}
			if l, err := s.logs.Log(app); err == nil {
				l.Append(time.Now(), logstore.System, release, fmt.Sprintf("app exited: %v; restarting in %s", r.inst.Err(), backoff(restarts)))
			}
			s.cfg.Log.Warn("app crashed", "app", app, "release", release, "err", r.inst.Err(), "restart_in", backoff(restarts))
			s.publishRoutes() // stop sending traffic to a dead port
		}
		if now.Before(retryAt) {
			return
		}
	} else {
		s.mu.Unlock()
	}

	nr, err := s.startInstance(app, release, plan)
	s.mu.Lock()
	if err != nil {
		if r != nil && r.release == release {
			r.restarts++
			r.retryAt = time.Now().Add(backoff(r.restarts))
		} else {
			s.running[app] = &running{release: release, inst: deadInstance{err}, crashed: true,
				restarts: 1, retryAt: time.Now().Add(backoff(1))}
		}
		s.mu.Unlock()
		s.cfg.Log.Warn("start failed", "app", app, "release", release, "err", err)
		return
	}
	nr.restarts = restarts
	old := s.running[app]
	s.running[app] = nr
	s.mu.Unlock()
	if old != nil && old.release != release && !isDone(old.inst) {
		s.stopInstance(old)
	}
	s.cfg.Log.Info("app started", "app", app, "release", release, "port", nr.inst.Port())
	s.publishRoutes()
}

func isDone(inst runtime.Instance) bool {
	select {
	case <-inst.Done():
		return true
	default:
		return false
	}
}

// deadInstance stands in for an instance that failed to start.
type deadInstance struct{ err error }

func (d deadInstance) Port() int { return 0 }
func (d deadInstance) Done() <-chan struct{} {
	c := make(chan struct{})
	close(c)
	return c
}
func (d deadInstance) Err() error                   { return d.err }
func (d deadInstance) Stop(_ context.Context) error { return nil }

// ---- routes

// Routes returns the routing table (host -> URLs of the app's running
// copies) and its version.
func (s *Server) Routes() (map[string][]string, uint64) {
	s.routesMu.Lock()
	v := s.routesVersion
	s.routesMu.Unlock()
	routes := map[string][]string{}
	s.mu.Lock()
	defer s.mu.Unlock()
	for app, r := range s.running {
		if isDone(r.inst) {
			continue
		}
		routes[s.Host(app)] = append(routes[s.Host(app)], fmt.Sprintf("http://127.0.0.1:%d", r.inst.Port()))
	}
	return routes, v
}

// Epoch identifies this run of the control plane. Route versions count from
// zero again after a restart, so a watcher that sees a new epoch must take the
// table it is given instead of waiting for a higher version.
func (s *Server) Epoch() string { return s.epoch }

// WaitRoutes blocks until the routes version is above after, ctx ends, or the
// server stops, then returns the current table. This is a long poll: the
// router keeps one request open and hears about changes at once. A caller
// with a different epoch gets the table at once.
func (s *Server) WaitRoutes(ctx context.Context, epoch string, after uint64) (map[string][]string, uint64) {
	s.routesMu.Lock()
	v, ch := s.routesVersion, s.routesChanged
	s.routesMu.Unlock()
	if epoch == s.epoch && v <= after {
		select {
		case <-ch:
		case <-ctx.Done():
		case <-s.ctx.Done():
		}
	}
	return s.Routes()
}

func (s *Server) publishRoutes() {
	s.routesMu.Lock()
	defer s.routesMu.Unlock()
	s.routesVersion++
	close(s.routesChanged)
	s.routesChanged = make(chan struct{})
}

// ---- reads for the API

// AppInfo is an app as the API shows it.
type AppInfo struct {
	Name     string         `json:"name"`
	URL      string         `json:"url"`
	Current  string         `json:"current,omitempty"`
	Running  bool           `json:"running"`
	Restarts int            `json:"restarts"`
	Releases []ReleaseBrief `json:"releases,omitempty"`
}

// ReleaseBrief is a release in an app listing.
type ReleaseBrief struct {
	ID     string `json:"id"`
	Status string `json:"status"`
	Error  string `json:"error,omitempty"`
}

// Apps lists the apps email can view.
func (s *Server) Apps(email string) []AppInfo {
	out := []AppInfo{} // [] not null in JSON
	s.store.View(func(st *store.State) {
		for name, a := range st.Apps {
			if s.Can(email, name, "view") {
				out = append(out, s.info(st, name, a, false))
			}
		}
	})
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// App returns one app with its recent releases.
func (s *Server) App(name string) (AppInfo, error) {
	var info AppInfo
	err := store.ErrNotFound
	s.store.View(func(st *store.State) {
		if a := st.Apps[name]; a != nil {
			info, err = s.info(st, name, a, true), nil
		}
	})
	return info, err
}

func (s *Server) info(st *store.State, name string, a *store.App, withReleases bool) AppInfo {
	info := AppInfo{Name: name, URL: s.URL(name), Current: a.Current}
	s.mu.Lock()
	if r := s.running[name]; r != nil {
		info.Running = !isDone(r.inst)
		info.Restarts = r.restarts
	}
	s.mu.Unlock()
	if withReleases {
		for i, r := range st.ReleasesOf(name) {
			if i == 10 {
				break
			}
			info.Releases = append(info.Releases, ReleaseBrief{ID: r.ID, Status: r.Status, Error: r.Error})
		}
	}
	return info
}

func (s *Server) releaseByID(id string) (store.Release, error) {
	var rel store.Release
	err := store.ErrNotFound
	s.store.View(func(st *store.State) {
		if r := st.Releases[id]; r != nil {
			rel, err = *r, nil
		}
	})
	return rel, err
}

// Release returns one release.
func (s *Server) Release(app, id string) (store.Release, error) {
	var rel store.Release
	err := store.ErrNotFound
	s.store.View(func(st *store.State) {
		if r := st.Releases[id]; r != nil && r.App == app {
			rel, err = *r, nil
		}
	})
	return rel, err
}

// ReadLog returns a release's build log from byte offset on, and the offset
// to ask for next time.
func (s *Server) ReadLog(app, id string, offset int64) ([]byte, int64, error) {
	return readFrom(filepath.Join(s.releaseDir(app, id), "build.log"), offset, 1<<20)
}

func readFrom(path string, offset, limit int64) ([]byte, int64, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, offset, nil
	}
	if err != nil {
		return nil, offset, err
	}
	defer f.Close()
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return nil, offset, err
	}
	b, err := io.ReadAll(io.LimitReader(f, limit))
	return b, offset + int64(len(b)), err
}

func joinArgs(argv []string) string {
	out := ""
	for i, a := range argv {
		if i > 0 {
			out += " "
		}
		out += a
	}
	return out
}
