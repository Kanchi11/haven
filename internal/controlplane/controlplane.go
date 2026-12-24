// Package controlplane is Haven's brain. It accepts uploads, decides what
// should run where, and publishes the routing table the edge routers watch;
// node agents (package agent) run the apps.
//
// Design in one paragraph: the store holds desired state (each app's current
// release, a release being rolled out, how many copies, a configuration
// generation). A scheduler turns that into placements, one per app copy on a
// node, and agents long-poll for theirs. Agents report each copy's state in
// heartbeats; a node whose heartbeats stop loses its lease and its copies
// are placed elsewhere. New releases start next to the old ones, and the old
// copies stop only once the new ones answer, so deploys have no downtime.
package controlplane

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"sync"
	"time"

	"github.com/Kanchi11/haven/internal/archive"
	"github.com/Kanchi11/haven/internal/auth"
	"github.com/Kanchi11/haven/internal/authz"
	"github.com/Kanchi11/haven/internal/detect"
	"github.com/Kanchi11/haven/internal/jobs"
	"github.com/Kanchi11/haven/internal/logstore"
	"github.com/Kanchi11/haven/internal/metrics"
	"github.com/Kanchi11/haven/internal/oci"
	"github.com/Kanchi11/haven/internal/scan"
	"github.com/Kanchi11/haven/internal/store"
	"github.com/Kanchi11/haven/internal/vault"
)

// Config configures a Server.
type Config struct {
	DataDir string      // state.json and every release's files
	Store   store.Store // where state lives; nil: state.json in DataDir
	Blobs   Blobs       // shared artifact storage (Postgres); nil: local disk only
	Jobs    jobs.Queue  // where deploys wait for a worker; nil: in memory
	// Vulns looks up pinned dependencies in a vulnerability database
	// before each build; nil: not looked up (credentials are still checked).
	Vulns *scan.OSV
	// DeployWorkers: deploys run at once (default 2; negative: none, for tests).
	DeployWorkers int
	// Autoscaling: the request rate is measured over RateWindow; copies are
	// removed only when no decision in the last StabilizeFor wanted them.
	RateWindow, StabilizeFor, AutoscaleEvery time.Duration
	// CanaryCheckEvery: how often a canary's error rate is judged (default 1s).
	CanaryCheckEvery time.Duration
	// AlertEvery: how often SLO burn-rate alerts are evaluated (default 30s).
	AlertEvery time.Duration
	// Registry pins container images to digests on deploy (default: public registries over HTTPS).
	Registry     *oci.Client
	Domain       string        // apps are served at <app>.<Domain>
	PublicPort   int           // the router's port, for URLs shown to users
	BuildTimeout time.Duration // per build step
	StartTimeout time.Duration // for a new instance to answer HTTP
	KeepReleases int           // release folders kept per app, current included
	DevLogin     bool          // allow password-less sign-in from this machine (development only)
	// LeaseTTL: a node that has not sent a heartbeat for this long is gone.
	LeaseTTL time.Duration
	// SyncGrace: after starting, wait this long to hear from nodes before
	// placing or stopping anything.
	SyncGrace     time.Duration
	ScheduleEvery time.Duration
	// SleepAfter: apps with no requests for this long are scaled to zero
	// until the next request (default 15 minutes; negative: never).
	SleepAfter time.Duration
	Log        *slog.Logger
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
	if c.LeaseTTL == 0 {
		c.LeaseTTL = 5 * time.Second
	}
	if c.SyncGrace == 0 {
		c.SyncGrace = 3 * time.Second
	}
	if c.RateWindow == 0 {
		c.RateWindow = 30 * time.Second
	}
	if c.StabilizeFor == 0 {
		c.StabilizeFor = time.Minute
	}
	if c.Registry == nil {
		c.Registry = &oci.Client{HTTP: &http.Client{Timeout: 30 * time.Second}}
	}
	if c.AlertEvery == 0 {
		c.AlertEvery = 30 * time.Second
	}
	if c.CanaryCheckEvery == 0 {
		c.CanaryCheckEvery = time.Second
	}
	if c.AutoscaleEvery == 0 {
		c.AutoscaleEvery = 5 * time.Second
	}
	if c.SleepAfter == 0 {
		c.SleepAfter = 15 * time.Minute
	}
	if c.ScheduleEvery == 0 {
		c.ScheduleEvery = 500 * time.Millisecond
	}
	if c.Log == nil {
		c.Log = slog.Default()
	}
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

	mu            sync.Mutex
	locks         map[string]*sync.Mutex
	nodes         map[string]*node
	placements    map[string]*placement // by instance ID
	unschedulable map[string]string     // app -> why a copy could not be placed
	assignVersion uint64
	assignChanged chan struct{} // closed and replaced when placements change
	stateChanged  chan struct{} // closed and replaced when placements or copy states change
	syncedAt      time.Time
	kickCh        chan struct{}
	started       time.Time
	lastActive    map[string]time.Time  // app -> last request the routers reported
	traffic       map[string][]sample   // app -> request counts reported in the last minute or so
	decisions     map[string][]decision // app -> autoscaling decisions in the stabilisation window
	wakeStarted   map[string]time.Time  // app -> when it was woken, until a copy answers

	canaryMu      sync.Mutex
	canaryWindows map[string]*Outcome // app -> outcomes since its canary step began

	obsMu   sync.Mutex
	series  map[string]*ring  // app -> six hours of request stats
	alerts  map[string]Alert  // firing, by alertKey
	metrics *metrics.Registry // the control plane's own, for Prometheus
	events  metrics.Counter

	routesMu      sync.Mutex
	epoch         string // random per start; versions restart at 0 with it
	routesVersion uint64
	routesChanged chan struct{} // closed and replaced on every change

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	jobsCh chan struct{} // a deploy was queued
}

// New opens the store in cfg.DataDir, marks deploys interrupted by a restart
// as failed, and starts the scheduler. Apps keep running on their nodes
// across a control plane restart: the scheduler adopts them. Call Close to
// stop.
func New(cfg Config) (*Server, error) {
	cfg.defaults()
	if err := os.MkdirAll(filepath.Join(cfg.DataDir, "artifacts"), 0o755); err != nil {
		return nil, err
	}
	st := cfg.Store
	if st == nil {
		f, err := store.OpenFile(filepath.Join(cfg.DataDir, "state.json"))
		if err != nil {
			return nil, err
		}
		st = f
	}
	if cfg.Jobs == nil {
		cfg.Jobs = jobs.NewMemory()
	}
	queued := (&Server{cfg: cfg}).pendingDeploys()
	err := st.Update(func(s *store.State) error {
		for _, r := range s.Releases {
			if (r.Status == store.Building || r.Status == store.Starting) && !queued[r.ID] {
				r.Status, r.Error, r.Finished = store.Failed, "control plane restarted during the deploy", time.Now()
			}
		}
		for _, a := range s.Apps {
			a.Pending, a.CanaryPercent = "", 0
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
		locks: map[string]*sync.Mutex{}, nodes: map[string]*node{}, placements: map[string]*placement{},
		unschedulable: map[string]string{}, assignChanged: make(chan struct{}), stateChanged: make(chan struct{}),
		syncedAt: time.Now().Add(cfg.SyncGrace), kickCh: make(chan struct{}, 1),
		started: time.Now(), lastActive: map[string]time.Time{}, traffic: map[string][]sample{}, decisions: map[string][]decision{}, wakeStarted: map[string]time.Time{},
		canaryWindows: map[string]*Outcome{},
		series:        map[string]*ring{}, alerts: map[string]Alert{},
		routesChanged: make(chan struct{}),
		epoch:         newEpoch(),
		jobsCh:        make(chan struct{}, 1),
		ctx:           ctx, cancel: cancel,
	}
	if err := s.migrateArtifacts(); err != nil {
		return nil, err
	}
	s.initMetrics()
	s.wg.Add(3)
	go s.scheduleLoop()
	go s.autoscaleLoop()
	go s.alertLoop()
	workers := cfg.DeployWorkers
	if workers == 0 {
		workers = 2
	}
	for range max(workers, 0) {
		s.wg.Add(1)
		go s.deployWorker()
	}
	return s, nil
}

// Close stops the scheduler and waits for deploys in progress. Apps keep
// running on their nodes.
func (s *Server) Close() {
	s.cancel()
	s.wg.Wait()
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
	switch s.cfg.PublicPort {
	case 80:
		return "http://" + s.Host(app)
	case 443: // behind a TLS terminator
		return "https://" + s.Host(app)
	}
	return fmt.Sprintf("http://%s:%d", s.Host(app), s.cfg.PublicPort)
}

func newEpoch() string {
	b := make([]byte, 8)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func hex8() string {
	b := make([]byte, 4)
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
	if err := s.enqueueDeploy(app, id); err != nil {
		s.fail(id, nil, err)
		return nil, err
	}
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
	if plan.Kind != detect.Image {
		s.scanSource(src, say)
	}
	say("Detected %s app: %s", plan.Kind, plan.Reason)
	if plan.Kind == detect.Image {
		// Pinned now, so every copy on every machine runs the same bytes,
		// and the release means the same image forever after.
		ref, err := oci.ParseRef(plan.Image)
		if err == nil {
			ctx, cancel := context.WithTimeout(s.ctx, time.Minute)
			ref, err = s.cfg.Registry.Pin(ctx, ref)
			cancel()
		}
		if err != nil {
			s.fail(id, say, fmt.Errorf("image: %w", err))
			return
		}
		plan.Image = ref.String()
		say("Image pinned to %s", ref.Digest)
	}

	// The source becomes an artifact named by its SHA-256: nodes download it
	// and refuse anything whose checksum differs (an image digest, in
	// container terms).
	sha, err := s.packArtifact(src)
	if err != nil {
		s.fail(id, say, fmt.Errorf("packing the release: %w", err))
		return
	}
	var copies, gen int
	var canary *store.Canary
	err = s.store.Update(func(st *store.State) error {
		r := st.Releases[id]
		r.Plan, r.Artifact, r.Status = &plan, sha, store.Starting
		a := st.Apps[app]
		a.Pending = id
		// A canary needs a release already serving to compare against; a
		// sleeping app has no traffic to try it on.
		if prev := st.Releases[a.Current]; a.Canary != nil && prev != nil && prev.Status == store.Live && !a.Asleep {
			c := withDefaults(*a.Canary)
			canary = &c
			a.CanaryPercent = c.Steps[0]
		}
		a.Asleep = false // a deploy wakes the app: its new release must start and be checked
		copies, gen = a.Copies(), a.Gen
		return nil
	})
	if err != nil {
		s.fail(id, say, err)
		return
	}
	undo := func() {
		s.store.Update(func(st *store.State) error {
			if a := st.Apps[app]; a != nil && a.Pending == id {
				a.Pending, a.CanaryPercent = "", 0
			}
			return nil
		})
		s.kick() // the scheduler removes the new copies; the old release keeps serving
		s.publishRoutes()
	}
	s.touch(app, time.Now())
	if canary != nil {
		say("Artifact %s; trying it on part of the traffic first", sha[:12])
		s.kick()
		if err := s.runCanary(app, id, gen, copies, *canary, say); err != nil {
			undo()
			say("Rolled back: the previous release keeps serving every request")
			s.auditf(app, "", "deploy.rolled_back", "release %s: %v", id, err)
			s.fail(id, say, fmt.Errorf("canary rolled back: %w", err))
			return
		}
		say("Canary passed; starting %d %s", copies, plural(copies, "copy", "copies"))
	} else {
		say("Artifact %s; starting %d %s on the nodes", sha[:12], copies, plural(copies, "copy", "copies"))
	}
	if canary != nil {
		// Full size now. While the remaining copies start, the serving
		// release (still at full size) takes every request; the swap below
		// then moves them all at once, as in an ordinary deploy.
		err = s.store.Update(func(st *store.State) error {
			st.Apps[app].CanaryPercent = 0
			return nil
		})
		if err != nil {
			undo()
			s.fail(id, say, err)
			return
		}
		s.publishRoutes()
	}
	s.kick()

	err = s.waitRollout(app, id, gen, copies, s.cfg.BuildTimeout+s.cfg.StartTimeout)
	if err != nil {
		undo()
		s.fail(id, say, err)
		return
	}
	// The log line goes first: clients read the status, then the log, and stop
	// once the release is live, so the log must be complete by then.
	say("Live at %s", s.URL(app))
	// Swap: the new release becomes current; the scheduler retires the old
	// copies, which keep serving until then.
	err = s.store.Update(func(st *store.State) error {
		a := st.Apps[app]
		if prev := st.Releases[a.Current]; prev != nil && prev.ID != id {
			prev.Status = store.Superseded
		}
		a.Current, a.Pending, a.CanaryPercent = id, "", 0
		rel := st.Releases[id]
		rel.Status, rel.Finished = store.Live, time.Now()
		return nil
	})
	if err != nil {
		s.fail(id, say, err)
		return
	}
	s.kick()
	s.publishRoutes()
	s.auditf(app, "", "deploy.live", "release %s is live", id)
	s.prune(app)
}

// migrateArtifacts packs an artifact for each serving release deployed
// before releases had one (M1 to M4 ran apps inside the control plane), so
// node agents can run it.
func (s *Server) migrateArtifacts() error {
	var need []*store.Release
	s.store.View(func(st *store.State) {
		for _, a := range st.Apps {
			if r := st.Releases[a.Current]; r != nil && r.Artifact == "" {
				c := *r
				need = append(need, &c)
			}
		}
	})
	for _, r := range need {
		src := filepath.Join(s.releaseDir(r.App, r.ID), "src")
		if _, err := os.Stat(src); err != nil {
			s.cfg.Log.Warn("release from before M5 has no source left; redeploy it", "app", r.App, "release", r.ID)
			continue
		}
		// Builds used to happen in place; leave their output out of the artifact.
		os.RemoveAll(filepath.Join(src, ".venv"))
		os.RemoveAll(filepath.Join(src, "node_modules"))
		sha, err := s.packArtifact(src)
		if err != nil {
			return fmt.Errorf("packing an artifact for %s: %w", r.ID, err)
		}
		if err := s.setRelease(r.ID, func(rel *store.Release) { rel.Artifact = sha }); err != nil {
			return err
		}
		s.cfg.Log.Info("packed an artifact for a release from before M5", "app", r.App, "release", r.ID)
	}
	return nil
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// packArtifact archives a release's source into artifacts/<sha256>.tar.gz.
func (s *Server) packArtifact(src string) (string, error) {
	tmp, err := os.CreateTemp(filepath.Join(s.cfg.DataDir, "artifacts"), ".pack-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	h := sha256.New()
	if _, err := archive.Pack(src, io.MultiWriter(tmp, h), archive.DefaultLimits); err != nil {
		tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	sha := hex.EncodeToString(h.Sum(nil))
	if err := os.Rename(tmp.Name(), s.artifactPath(sha)); err != nil {
		return "", err
	}
	return sha, s.shareArtifact(sha)
}

// Blobs keeps artifacts where every control plane can read them.
type Blobs interface {
	PutArtifact(ctx context.Context, sha string, data []byte) error
	GetArtifact(ctx context.Context, sha string) ([]byte, error)
}

// shareArtifact copies a local artifact to shared storage, so a control
// plane that takes over on another machine can serve it.
func (s *Server) shareArtifact(sha string) error {
	if s.cfg.Blobs == nil {
		return nil
	}
	data, err := os.ReadFile(s.artifactPath(sha))
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	return s.cfg.Blobs.PutArtifact(ctx, sha, data)
}

// fetchArtifact brings an artifact from shared storage to local disk,
// checking that its bytes match its name.
func (s *Server) fetchArtifact(ctx context.Context, sha string) error {
	if s.cfg.Blobs == nil {
		return os.ErrNotExist
	}
	data, err := s.cfg.Blobs.GetArtifact(ctx, sha)
	if err != nil {
		return err
	}
	if sum := sha256.Sum256(data); hex.EncodeToString(sum[:]) != sha {
		return fmt.Errorf("artifact %s from shared storage does not match its name", sha)
	}
	tmp, err := os.CreateTemp(filepath.Join(s.cfg.DataDir, "artifacts"), ".pack-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), s.artifactPath(sha))
}

// Restart rolls every copy of app over to a new configuration generation
// (to pick up changed secrets) with no downtime, and waits for it.
func (s *Server) Restart(app string) error {
	var current string
	var gen, copies int
	var asleep bool
	err := s.store.Update(func(st *store.State) error {
		a := st.Apps[app]
		if a == nil {
			return store.ErrNotFound
		}
		a.Gen++
		current, gen, copies, asleep = a.Current, a.Gen, a.Copies(), a.Asleep
		return nil
	})
	if err != nil || current == "" || asleep {
		return err // a sleeping app picks up the new configuration when it wakes
	}
	s.kick()
	return s.waitRollout(app, current, gen, copies, s.cfg.StartTimeout+s.cfg.BuildTimeout)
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
	s.kick() // the scheduler drops the app's copies; agents stop them and delete its data
	s.forgetMetrics(app)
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

// ---- routes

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
	Name          string           `json:"name"`
	URL           string           `json:"url"`
	Current       string           `json:"current,omitempty"`
	Pending       string           `json:"pending,omitempty"`
	Running       bool             `json:"running"`  // at least one copy answers
	Restarts      int              `json:"restarts"` // crashes of the copy that crashed most
	Replicas      int              `json:"replicas"`
	Unschedulable string           `json:"unschedulable,omitempty"`
	Asleep        bool             `json:"asleep"`
	SleepAfter    string           `json:"sleep_after"` // "15m0s", or "never"
	LastActive    time.Time        `json:"last_active,omitzero"`
	Autoscale     *store.Autoscale `json:"autoscale,omitempty"`
	Canary        *store.Canary    `json:"canary,omitempty"`
	CanaryPercent int              `json:"canary_percent,omitempty"` // share of requests the pending release gets now
	Egress        []string         `json:"egress,omitempty"`         // hosts it may connect to
	RequestRate   float64          `json:"request_rate"`             // requests per second, over the rate window
	Instances     []InstanceInfo   `json:"instances,omitempty"`
	Releases      []ReleaseBrief   `json:"releases,omitempty"`
}

// InstanceInfo is one copy of an app.
type InstanceInfo struct {
	ID       string `json:"id"`
	Node     string `json:"node"`
	Release  string `json:"release"`
	State    string `json:"state"`
	Restarts int    `json:"restarts"`
	Error    string `json:"error,omitempty"`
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
	info := AppInfo{Name: name, URL: s.URL(name), Current: a.Current, Pending: a.Pending, Replicas: a.Copies(),
		Instances: []InstanceInfo{}}
	info.Asleep, info.SleepAfter = a.Asleep, sleepLabel(s.sleepAfter(a))
	info.RequestRate = math.Round(s.requestRate(name, time.Now())*10) / 10
	s.mu.Lock()
	info.LastActive = s.lastActive[name]
	info.Autoscale = a.Autoscale
	info.Canary, info.CanaryPercent = a.Canary, a.CanaryPercent
	info.Egress = a.Egress
	info.Unschedulable = s.unschedulable[name]
	for _, p := range s.placements {
		if p.app != name {
			continue
		}
		ii := InstanceInfo{ID: p.id, Node: p.node, Release: p.release, State: "pending"}
		if n := s.nodes[p.node]; n != nil {
			if st, ok := n.statuses[p.id]; ok {
				ii.State, ii.Restarts, ii.Error = st.State, st.Restarts, st.Error
			}
			if !n.alive {
				ii.State = "node lost"
			}
		}
		info.Running = info.Running || s.readyLocked(p)
		info.Restarts = max(info.Restarts, ii.Restarts)
		info.Instances = append(info.Instances, ii)
	}
	s.mu.Unlock()
	sort.Slice(info.Instances, func(i, j int) bool { return info.Instances[i].ID < info.Instances[j].ID })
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

// scanSource reports credentials left in the upload and pinned
// dependencies with known vulnerabilities, in the deploy log. It warns;
// the deploy goes on.
func (s *Server) scanSource(src string, say func(string, ...any)) {
	found := scan.Secrets(src)
	if s.cfg.Vulns != nil {
		pkgs := scan.Pinned(src)
		ctx, cancel := context.WithTimeout(s.ctx, 20*time.Second)
		vulns, err := s.cfg.Vulns.Vulnerable(ctx, pkgs)
		cancel()
		switch {
		case err != nil:
			say("Vulnerability check skipped: %v", err)
		case len(pkgs) > 0 && len(vulns) == 0:
			say("Checked %d pinned dependencies: no known vulnerabilities", len(pkgs))
		}
		found = append(found, vulns...)
	}
	if len(found) == 0 {
		return
	}
	say("Warning: %d findings before the build (the deploy continues):", len(found))
	for _, f := range found {
		say("  %s", f)
	}
	for _, f := range found {
		if f.Kind == "secret" {
			say("Credentials in code are readable by anyone who can read the release: move them to secrets (haven secrets set APP NAME=...) and rotate them.")
			break
		}
	}
}
