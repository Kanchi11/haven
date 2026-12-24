package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Kanchi11/haven/internal/agentapi"
	"github.com/Kanchi11/haven/internal/store"
)

// node is a machine running an agent, as the control plane knows it.
type node struct {
	name       string
	addr       string
	capacityMB int
	lastSeen   time.Time
	alive      bool
	statuses   map[string]agentapi.InstanceStatus // by instance ID, from the last heartbeat
}

// placement is one app copy assigned to a node.
type placement struct {
	id      string
	app     string
	release string
	gen     int
	node    string
	memMB   int
	created time.Time
}

// want is what should run for one app.
type want struct {
	app      string
	copies   int
	gen      int
	releases []string // [current] or [current, pending] or [pending]: each gets `copies` copies

	// During a canary deploy the pending release runs canaryCopies copies
	// and gets canaryPercent of the requests.
	canaryPercent, canaryCopies int
}

// DefaultMemoryMB is reserved on a node for each app copy.
const DefaultMemoryMB = 256

func (s *Server) kick() {
	select {
	case s.kickCh <- struct{}{}:
	default:
	}
}

// signal wakes everyone waiting for placements or instance states to change.
func (s *Server) signalLocked() {
	close(s.stateChanged)
	s.stateChanged = make(chan struct{})
}

func (s *Server) scheduleLoop() {
	defer s.wg.Done()
	t := time.NewTicker(s.cfg.ScheduleEvery)
	defer t.Stop()
	for {
		s.sleepIdle()
		s.schedule()
		select {
		case <-s.ctx.Done():
			return
		case <-t.C:
		case <-s.kickCh:
		}
	}
}

func (s *Server) wants() map[string]want {
	out := map[string]want{}
	s.store.View(func(st *store.State) {
		for name, a := range st.Apps {
			w := want{app: name, copies: a.Copies(), gen: a.Gen}
			if a.Pending != "" && a.Current != "" && a.Pending != a.Current && a.CanaryPercent > 0 {
				w.canaryPercent = a.CanaryPercent
				w.canaryCopies = canaryCopies(w.copies, a.CanaryPercent)
			}
			if a.Asleep {
				w.copies = 0 // scaled to zero until a request wakes it
			}
			if a.Current != "" {
				w.releases = append(w.releases, a.Current)
			}
			if a.Pending != "" && a.Pending != a.Current {
				w.releases = append(w.releases, a.Pending)
			}
			out[name] = w
		}
	})
	return out
}

// schedule moves placements toward what the store wants. It is the
// control plane's reconciliation loop: idempotent, safe to run any time.
func (s *Server) schedule() {
	now := time.Now()
	wants := s.wants()
	s.mu.Lock()
	changed := false

	// 1. Nodes whose lease ran out are gone; their copies must go elsewhere.
	for _, n := range s.nodes {
		alive := now.Sub(n.lastSeen) <= s.cfg.LeaseTTL
		if n.alive && !alive {
			s.cfg.Log.Warn("node lost: lease expired", "node", n.name, "last_seen", n.lastSeen)
			s.auditf("_platform", "", "node.lost", "%s missed its heartbeats; moving its apps", n.name)
			for id, p := range s.placements {
				if p.node == n.name {
					delete(s.placements, id)
					changed = true
				}
			}
		}
		n.alive = alive
	}

	// 2. Right after a start, learn what already runs before deciding anything.
	if now.Before(s.syncedAt) {
		s.finishLocked(changed)
		return
	}

	// 3. Copies of deleted apps go.
	for id, p := range s.placements {
		if _, ok := wants[p.app]; !ok {
			delete(s.placements, id)
			changed = true
		}
	}

	// 4. Each wanted (release, gen) gets exactly `copies` copies.
	names := make([]string, 0, len(wants))
	for name := range wants {
		names = append(names, name)
	}
	sort.Strings(names) // a stable order makes placement repeatable
	for _, name := range names {
		w := wants[name]
		delete(s.unschedulable, name)
		for i, rel := range w.releases {
			copies := w.copies
			if i > 0 && w.canaryCopies > 0 {
				copies = w.canaryCopies // a canary runs only enough copies for its share
			}
			ps := s.placementsForLocked(name, rel, w.gen)
			for len(ps) < copies {
				n := s.pickNodeLocked(name, DefaultMemoryMB)
				if n == nil {
					s.unschedulable[name] = "no node has room for another copy"
					break
				}
				p := &placement{id: name + "-" + instanceSuffix(), app: name, release: rel, gen: w.gen,
					node: n.name, memMB: DefaultMemoryMB, created: now}
				s.placements[p.id] = p
				ps = append(ps, p)
				changed = true
			}
			for len(ps) > copies { // scale down: drop copies that are not ready first
				sort.Slice(ps, func(i, j int) bool { return !s.readyLocked(ps[i]) && s.readyLocked(ps[j]) })
				delete(s.placements, ps[0].id)
				ps = ps[1:]
				changed = true
			}
		}
		// 5. Retire other copies (an old release or configuration) once the
		// serving set is fully ready, so there is never a gap; copies that
		// are not serving anyway go at once.
		if len(w.releases) == 0 {
			continue
		}
		serving := s.placementsForLocked(name, w.releases[0], w.gen)
		readyServing := 0
		for _, p := range serving {
			if s.readyLocked(p) {
				readyServing++
			}
		}
		for id, p := range s.placements {
			if p.app != name || (p.gen == w.gen && contains(w.releases, p.release)) {
				continue
			}
			if readyServing >= w.copies || !s.readyLocked(p) {
				delete(s.placements, id)
				changed = true
			}
		}
	}
	s.finishLocked(changed)
}

func (s *Server) finishLocked(changed bool) {
	if changed {
		s.assignVersion++
		close(s.assignChanged)
		s.assignChanged = make(chan struct{})
		s.signalLocked()
	}
	s.mu.Unlock()
	if changed {
		s.publishRoutes()
	}
}

// instanceSuffix is 8 random lowercase hex characters.
func instanceSuffix() string {
	return strings.ToLower(hex8())
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func (s *Server) placementsForLocked(app, release string, gen int) []*placement {
	var out []*placement
	for _, p := range s.placements {
		if p.app == app && p.release == release && p.gen == gen {
			out = append(out, p)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].id < out[j].id })
	return out
}

func (s *Server) readyLocked(p *placement) bool {
	n := s.nodes[p.node]
	return n != nil && n.alive && n.statuses[p.id].State == agentapi.Ready
}

// pickNodeLocked chooses where a new copy of app goes: among live nodes with
// room, prefer one running the fewest copies of this app (so one machine
// failing cannot take every copy down), then the tightest fit (best-fit bin
// packing keeps big gaps free for later), then the name, for determinism.
func (s *Server) pickNodeLocked(app string, memMB int) *node {
	used := map[string]int{}
	same := map[string]int{}
	for _, p := range s.placements {
		used[p.node] += p.memMB
		if p.app == app {
			same[p.node]++
		}
	}
	var best *node
	var bestSame, bestLeft int
	for _, n := range s.nodes {
		left := n.capacityMB - used[n.name] - memMB
		if !n.alive || left < 0 {
			continue
		}
		if best == nil || same[n.name] < bestSame ||
			(same[n.name] == bestSame && (left < bestLeft || (left == bestLeft && n.name < best.name))) {
			best, bestSame, bestLeft = n, same[n.name], left
		}
	}
	return best
}

// waitRollout waits until app has `copies` ready copies of (release, gen),
// a copy fails to start, or the timeout passes.
func (s *Server) waitRollout(app, release string, gen, copies int, timeout time.Duration) error {
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for {
		s.mu.Lock()
		ready, total := 0, 0
		var failure string
		for _, p := range s.placementsForLocked(app, release, gen) {
			total++
			if s.readyLocked(p) {
				ready++
			}
			if st := s.nodes[p.node].statuses[p.id]; st.State == agentapi.Failed && failure == "" {
				failure = fmt.Sprintf("on node %s: %s", p.node, st.Error)
			}
		}
		why := s.unschedulable[app]
		ch := s.stateChanged
		s.mu.Unlock()
		switch {
		case ready >= copies:
			return nil
		case failure != "":
			return fmt.Errorf("the release did not start %s", failure)
		}
		select {
		case <-ch:
		case <-s.ctx.Done():
			return s.ctx.Err()
		case <-deadline.C:
			if total == 0 && why != "" {
				return fmt.Errorf("could not place the app: %s", why)
			}
			return fmt.Errorf("timed out: %d of %d copies ready", ready, copies)
		}
	}
}

// ---- routes

// Routes returns the routing table (host -> URLs of the app's ready copies)
// and its version. Traffic goes to the serving release's ready copies; if
// none is ready (it is being replaced or restarted), to any ready copy.
func (s *Server) Routes() (map[string][]string, uint64) {
	routes, _, v := s.RoutesWithCanaries()
	return routes, v
}

// CanaryRoute is a new release's ready copies and their share of requests.
type CanaryRoute struct {
	URLs    []string `json:"urls"`
	Percent int      `json:"percent"`
}

// RoutesWithCanaries is Routes plus, for apps trying a new release, that
// release's copies and share of requests.
func (s *Server) RoutesWithCanaries() (map[string][]string, map[string]CanaryRoute, uint64) {
	s.routesMu.Lock()
	v := s.routesVersion
	s.routesMu.Unlock()
	wants := s.wants()
	routes := map[string][]string{}
	canaries := map[string]CanaryRoute{}
	s.mu.Lock()
	defer s.mu.Unlock()
	for app, w := range wants {
		if len(w.releases) == 0 {
			continue
		}
		var preferred, canary, any []string
		for _, p := range s.placements {
			if p.app != app || !s.readyLocked(p) {
				continue
			}
			n := s.nodes[p.node]
			u := fmt.Sprintf("http://%s:%d", n.addr, n.statuses[p.id].Port)
			any = append(any, u)
			switch {
			case p.gen != w.gen:
			case p.release == w.releases[0]:
				preferred = append(preferred, u)
			case w.canaryPercent > 0 && len(w.releases) > 1 && p.release == w.releases[1]:
				canary = append(canary, u)
			}
		}
		if len(preferred) == 0 {
			preferred, canary = any, nil
		}
		if len(preferred) > 0 {
			sort.Strings(preferred)
			routes[s.Host(app)] = preferred
		}
		if len(canary) > 0 {
			sort.Strings(canary)
			canaries[s.Host(app)] = CanaryRoute{URLs: canary, Percent: w.canaryPercent}
		}
	}
	return routes, canaries, v
}

// ---- the node API

var nodeNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

func (s *Server) nodeOnly(h func(w http.ResponseWriter, r *http.Request, name string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.identify(r).Node {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "node token required"})
			return
		}
		name := r.PathValue("name")
		if r.PathValue("name") != "" && !nodeNameRE.MatchString(name) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad node name"})
			return
		}
		h(w, r, name)
	}
}

func (s *Server) handleHeartbeat(w http.ResponseWriter, r *http.Request, name string) {
	var hb agentapi.Heartbeat
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&hb); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad heartbeat"})
		return
	}
	wants := s.wants()
	s.mu.Lock()
	n := s.nodes[name]
	if n == nil {
		n = &node{name: name}
		s.nodes[name] = n
		s.cfg.Log.Info("node joined", "node", name, "addr", hb.Addr, "capacity_mb", hb.CapacityMB)
	}
	revived := !n.alive
	n.addr, n.capacityMB, n.lastSeen, n.alive = hb.Addr, hb.CapacityMB, time.Now(), true
	statuses := map[string]agentapi.InstanceStatus{}
	changed := revived
	for _, st := range hb.Instances {
		statuses[st.ID] = st
		if n.statuses[st.ID].State != st.State || n.statuses[st.ID].Port != st.Port {
			changed = true
		}
		// Adoption: a copy the control plane does not know (it restarted, or
		// this node came back) is kept if it is still wanted and its set is
		// not full, instead of being stopped and started again elsewhere.
		if _, known := s.placements[st.ID]; !known {
			wt, ok := wants[st.App]
			if ok && st.Gen == wt.gen && contains(wt.releases, st.Release) &&
				len(s.placementsForLocked(st.App, st.Release, st.Gen)) < wt.copies {
				s.placements[st.ID] = &placement{id: st.ID, app: st.App, release: st.Release, gen: st.Gen,
					node: name, memMB: DefaultMemoryMB, created: time.Now()}
				s.cfg.Log.Info("adopted a running copy", "node", name, "instance", st.ID, "app", st.App)
				s.assignVersion++
				close(s.assignChanged)
				s.assignChanged = make(chan struct{})
				changed = true
			}
		}
	}
	if len(statuses) != len(n.statuses) {
		changed = true
	}
	n.statuses = statuses
	if changed {
		s.signalLocked()
	}
	s.mu.Unlock()
	if changed {
		s.publishRoutes()
	}
	writeJSON(w, http.StatusOK, agentapi.HeartbeatReply{LeaseMS: s.cfg.LeaseTTL.Milliseconds()})
}

// handleLeave marks a node gone at once: it is shutting down on purpose and
// has stopped its apps, so there is no reason to wait for its lease.
func (s *Server) handleLeave(w http.ResponseWriter, _ *http.Request, name string) {
	s.mu.Lock()
	if n := s.nodes[name]; n != nil {
		n.lastSeen = time.Time{} // the next scheduling pass finds the lease over
	}
	s.mu.Unlock()
	s.cfg.Log.Info("node left", "node", name)
	s.auditf("_platform", "", "node.left", "%s shut down; moving its apps", name)
	s.kick()
	writeJSON(w, http.StatusOK, map[string]string{})
}

func (s *Server) handleAssignments(w http.ResponseWriter, r *http.Request, name string) {
	q := r.URL.Query()
	after, _ := strconv.ParseUint(q.Get("after"), 10, 64)
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	for {
		s.mu.Lock()
		synced := !time.Now().Before(s.syncedAt)
		v, ch := s.assignVersion, s.assignChanged
		s.mu.Unlock()
		// Before the control plane has learned what runs, an empty answer
		// would tell agents to stop everything: hold the request instead.
		if synced && (q.Get("epoch") != s.epoch || v > after) {
			break
		}
		wait := ch
		var syncTimer <-chan time.Time
		if !synced {
			syncTimer = time.After(time.Until(s.syncedAt) + 10*time.Millisecond)
		}
		select {
		case <-wait:
		case <-syncTimer:
		case <-ctx.Done():
			if !synced {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			s.writeAssignments(w, name) // nothing changed: the same set again
			return
		case <-s.ctx.Done():
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
	}
	s.writeAssignments(w, name)
}

func (s *Server) writeAssignments(w http.ResponseWriter, name string) {
	type relInfo struct {
		artifact string
		build    [][]string
		start    string
		image    string
		scratch  []string
	}
	rels := map[string]relInfo{}
	var apps []string
	egressByApp := map[string][]string{}
	s.store.View(func(st *store.State) {
		for app, a := range st.Apps {
			apps = append(apps, app)
			egressByApp[app] = a.Egress
		}
		for id, r := range st.Releases {
			if r.Plan != nil {
				rels[id] = relInfo{r.Artifact, r.Plan.Build, r.Plan.Start, r.Plan.Image, r.Plan.Scratch}
			}
		}
	})
	sort.Strings(apps)
	s.mu.Lock()
	out := agentapi.Assignments{Epoch: s.epoch, Version: s.assignVersion, Apps: apps, Assignments: []agentapi.Assignment{}}
	var mine []*placement
	for _, p := range s.placements {
		if p.node == name {
			mine = append(mine, p)
		}
	}
	s.mu.Unlock()
	secretsByApp := map[string]map[string]string{}
	for _, p := range mine {
		ri, ok := rels[p.release]
		if !ok {
			continue
		}
		secrets, ok := secretsByApp[p.app]
		if !ok {
			var err error
			if secrets, err = s.secretValues(p.app); err != nil {
				s.cfg.Log.Error("cannot decrypt secrets", "app", p.app, "err", err)
				continue
			}
			secretsByApp[p.app] = secrets
		}
		env := []string{"HAVEN_APP=" + p.app, "HAVEN_RELEASE=" + p.release, "HAVEN_URL=" + s.URL(p.app)}
		for k, v := range secrets {
			env = append(env, k+"="+v)
		}
		sort.Strings(env)
		out.Assignments = append(out.Assignments, agentapi.Assignment{ID: p.id, App: p.app, Release: p.release, Gen: p.gen,
			Artifact: ri.artifact, Build: ri.build, Start: ri.start, Image: ri.image, Scratch: ri.scratch, Egress: egressByApp[p.app], Env: env, Redact: secrets, MemoryMB: p.memMB})
	}
	sort.Slice(out.Assignments, func(i, j int) bool { return out.Assignments[i].ID < out.Assignments[j].ID })
	writeJSON(w, http.StatusOK, out)
}

// handleNodeLogs stores lines an agent shipped. A node may only write logs
// for apps it has been given, so one compromised node cannot forge another
// app's logs.
func (s *Server) handleNodeLogs(w http.ResponseWriter, r *http.Request, name string) {
	var batch agentapi.LogBatch
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<20)).Decode(&batch); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad log batch"})
		return
	}
	s.mu.Lock()
	allowed := map[string]bool{}
	for _, p := range s.placements {
		if p.node == name {
			allowed[p.app+"\x00"+p.release] = true
		}
	}
	s.mu.Unlock()
	if batch.Dropped > 0 {
		s.cfg.Log.Warn("node dropped log lines", "node", name, "lines", batch.Dropped)
	}
	buildLogs := map[string]*os.File{}
	defer func() {
		for _, f := range buildLogs {
			f.Close()
		}
	}()
	for _, l := range batch.Lines {
		if !allowed[l.App+"\x00"+l.Release] {
			continue
		}
		if lg, err := s.logs.Log(l.App); err == nil {
			lg.Append(l.Time, l.Stream, l.Release, l.Line)
		}
		if l.Build {
			f := buildLogs[l.Release]
			if f == nil {
				f, _ = os.OpenFile(filepath.Join(s.releaseDir(l.App, l.Release), "build.log"), os.O_WRONLY|os.O_APPEND, 0o644)
				buildLogs[l.Release] = f
			}
			if f != nil {
				fmt.Fprintln(f, l.Line)
			}
		}
	}
	w.WriteHeader(http.StatusOK)
	w.Write([]byte("{}"))
}

var artifactRE = regexp.MustCompile(`^[0-9a-f]{64}$`)

func (s *Server) artifactPath(sha string) string {
	return filepath.Join(s.cfg.DataDir, "artifacts", sha+".tar.gz")
}

func (s *Server) handleArtifact(w http.ResponseWriter, r *http.Request, _ string) {
	sha := r.PathValue("sha")
	if !artifactRE.MatchString(sha) {
		http.NotFound(w, r)
		return
	}
	if _, err := os.Stat(s.artifactPath(sha)); errors.Is(err, os.ErrNotExist) {
		// Packed by another control plane (before a takeover): fetch it.
		if err := s.fetchArtifact(r.Context(), sha); err != nil {
			if !errors.Is(err, store.ErrNotFound) && !errors.Is(err, os.ErrNotExist) {
				s.cfg.Log.Error("artifact from shared storage", "sha", sha, "err", err)
			}
			http.NotFound(w, r)
			return
		}
	}
	w.Header().Set("Content-Type", "application/gzip")
	http.ServeFile(w, r, s.artifactPath(sha))
}

// ---- nodes and scale for people

// NodeInfo describes a node to people.
type NodeInfo struct {
	Name       string    `json:"name"`
	Addr       string    `json:"addr"`
	Alive      bool      `json:"alive"`
	CapacityMB int       `json:"capacity_mb"`
	UsedMB     int       `json:"used_mb"`
	Copies     int       `json:"copies"`
	LastSeen   time.Time `json:"last_seen"`
}

// Nodes lists every node.
func (s *Server) Nodes() []NodeInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []NodeInfo{}
	for _, n := range s.nodes {
		ni := NodeInfo{Name: n.name, Addr: n.addr, Alive: n.alive, CapacityMB: n.capacityMB, LastSeen: n.lastSeen}
		for _, p := range s.placements {
			if p.node == n.name {
				ni.UsedMB += p.memMB
				ni.Copies++
			}
		}
		out = append(out, ni)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// MaxReplicas bounds how many copies one app may ask for.
const MaxReplicas = 20

// Scale sets how many copies of app run.
func (s *Server) Scale(app, by string, replicas int) error {
	if replicas < 1 || replicas > MaxReplicas {
		return fmt.Errorf("replicas must be between 1 and %d", MaxReplicas)
	}
	err := s.store.Update(func(st *store.State) error {
		a := st.Apps[app]
		if a == nil {
			return store.ErrNotFound
		}
		if a.Autoscale != nil {
			return fmt.Errorf("autoscaling is on for %s (%d to %d copies): change its limits, or turn it off first", app, a.Autoscale.Min, a.Autoscale.Max)
		}
		a.Replicas = replicas
		return nil
	})
	if err != nil {
		return err
	}
	s.auditf(app, by, "app.scaled", "%d copies", replicas)
	s.kick()
	return nil
}

func (s *Server) handleScale(w http.ResponseWriter, r *http.Request, email string) {
	app := r.PathValue("app")
	if !s.allow(w, email, app, "deploy") {
		return
	}
	var req struct {
		Replicas int `json:"replicas"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad request body"})
		return
	}
	if err := s.Scale(app, email, req.Replicas); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	info, _ := s.App(app)
	writeJSON(w, http.StatusOK, info)
}
