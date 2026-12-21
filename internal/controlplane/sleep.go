package controlplane

import (
	"encoding/json"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/Kanchi11/haven/internal/store"
)

// Scale to zero. Only the router sees traffic, so it reports which apps had
// requests; an app quiet for its sleep period is scaled to zero copies (its
// machines' memory freed) and marked asleep, keeping its route so that the
// router wakes it on the next request instead of answering 404.

func (s *Server) sleepAfter(a *store.App) time.Duration {
	switch {
	case a.SleepAfter < 0 || s.cfg.SleepAfter < 0:
		return 0 // never
	case a.SleepAfter > 0:
		return time.Duration(a.SleepAfter) * time.Second
	}
	return s.cfg.SleepAfter
}

// touch records activity for app.
func (s *Server) touch(app string, at time.Time) {
	s.mu.Lock()
	if at.After(s.lastActive[app]) {
		s.lastActive[app] = at
	}
	s.mu.Unlock()
}

// sleepIdle puts to sleep every app quiet for longer than its sleep period.
// Right after a control plane start the quiet clock starts at the start, so
// a restart never puts everything to sleep at once.
func (s *Server) sleepIdle() {
	now := time.Now()
	type cand struct {
		app  string
		idle time.Duration
	}
	var due []cand
	s.store.View(func(st *store.State) {
		s.mu.Lock()
		defer s.mu.Unlock()
		for name, a := range st.Apps {
			after := s.sleepAfter(a)
			if a.Asleep || a.Current == "" || a.Pending != "" || after == 0 {
				continue
			}
			last := s.lastActive[name]
			if last.Before(s.started) {
				last = s.started
			}
			if idle := now.Sub(last); idle >= after {
				due = append(due, cand{name, idle})
			}
		}
	})
	for _, c := range due {
		if err := s.setAsleep(c.app, true); err == nil {
			s.auditf(c.app, "", "app.slept", "no requests for %s", c.idle.Round(time.Second))
		}
	}
}

// setAsleep changes whether app is asleep, and has the scheduler act on it.
func (s *Server) setAsleep(app string, asleep bool) error {
	changed := false
	err := s.store.Update(func(st *store.State) error {
		a := st.Apps[app]
		if a == nil {
			return store.ErrNotFound
		}
		changed = a.Asleep != asleep
		a.Asleep = asleep
		return nil
	})
	if err != nil || !changed {
		return err
	}
	if !asleep {
		s.mu.Lock()
		s.lastActive[app] = time.Now()
		s.wakeStarted[app] = time.Now()
		s.mu.Unlock()
	}
	s.kick()
	s.publishRoutes()
	return nil
}

// Wake starts a sleeping app. It returns at once; the router holds the
// request that caused it until a copy answers.
func (s *Server) Wake(app, by string) error {
	var asleep bool
	s.store.View(func(st *store.State) {
		if a := st.Apps[app]; a != nil {
			asleep = a.Asleep
		}
	})
	if !asleep {
		s.touch(app, time.Now())
		return nil
	}
	if err := s.setAsleep(app, false); err != nil {
		return err
	}
	who := by
	if who == "" {
		who = "a request"
	}
	s.auditf(app, by, "app.woke", "woken by %s", who)
	return nil
}

// AsleepHosts lists the hosts of sleeping apps, for the routers.
func (s *Server) AsleepHosts() []string {
	out := []string{}
	s.store.View(func(st *store.State) {
		for name, a := range st.Apps {
			if a.Asleep {
				out = append(out, s.Host(name))
			}
		}
	})
	sort.Strings(out)
	return out
}

// noteColdStarts records how long woken apps took to answer, once they do.
func (s *Server) noteColdStarts(routes map[string][]string) {
	s.mu.Lock()
	var done []string
	var took []time.Duration
	for app, started := range s.wakeStarted {
		if len(routes[s.Host(app)]) > 0 {
			done = append(done, app)
			took = append(took, time.Since(started))
			delete(s.wakeStarted, app)
		}
	}
	s.mu.Unlock()
	for i, app := range done {
		s.cfg.Log.Info("app woke", "app", app, "cold_start_ms", took[i].Milliseconds())
		s.auditf(app, "", "app.ready", "answering %s after waking", took[i].Round(time.Millisecond))
	}
}

func (s *Server) appFromHost(host string) (string, bool) {
	h := strings.ToLower(host)
	if i := strings.LastIndexByte(h, ':'); i >= 0 {
		h = h[:i]
	}
	return strings.CutSuffix(h, "."+s.cfg.Domain)
}

// ---- API

// handleActivity: the router reports hosts that had requests (internal).
func (s *Server) handleActivity(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Hosts  []string       `json:"hosts"`
		Counts map[string]int `json:"counts"` // requests per host since the router's last report
		// Outcomes per host while its app has a canary.
		Outcomes map[string]Outcome `json:"outcomes"`
		// Request stats per host, for charts and SLOs.
		Stats map[string]Stats `json:"stats"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad request body"})
		return
	}
	now := time.Now()
	for _, h := range req.Hosts {
		if app, ok := s.appFromHost(h); ok {
			s.touch(app, now)
		}
	}
	for h, n := range req.Counts {
		if app, ok := s.appFromHost(h); ok && n > 0 && n < 1<<30 {
			s.touch(app, now)
			s.recordRequests(app, n, now)
		}
	}
	for h, x := range req.Stats {
		if app, ok := s.appFromHost(h); ok && x.valid() {
			s.recordStats(app, x, now)
		}
	}
	for h, o := range req.Outcomes {
		if app, ok := s.appFromHost(h); ok && o.valid() {
			s.recordOutcomes(app, o)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{})
}

// handleWakeHost: the router asks to wake the app at a host (internal). The
// router has already checked the requester may view the app.
func (s *Server) handleWakeHost(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Host string `json:"host"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad request body"})
		return
	}
	app, ok := s.appFromHost(req.Host)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such app"})
		return
	}
	if err := s.Wake(app, ""); err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{})
}

// handleSleep: POST /v1/apps/{app}/sleep {"after": "now" | "never" | "default" | "30m"}.
func (s *Server) handleSleep(w http.ResponseWriter, r *http.Request, email string) {
	app := r.PathValue("app")
	if !s.allow(w, email, app, "deploy") {
		return
	}
	var req struct {
		After string `json:"after"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad request body"})
		return
	}
	var err error
	switch req.After {
	case "now":
		err = s.setAsleep(app, true)
		if err == nil {
			s.auditf(app, email, "app.slept", "put to sleep by hand")
		}
	case "never", "default":
		secs := map[string]int{"never": -1, "default": 0}[req.After]
		err = s.setSleepAfter(app, secs)
		s.auditf(app, email, "app.sleep_after", "%s", req.After)
	default:
		d, perr := time.ParseDuration(req.After)
		if perr != nil || d < time.Minute || d > 30*24*time.Hour {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": `after must be "now", "never", "default" or a duration from 1m to 720h`})
			return
		}
		err = s.setSleepAfter(app, int(d.Seconds()))
		s.auditf(app, email, "app.sleep_after", "%s", d)
	}
	if err != nil {
		writeError(w, err)
		return
	}
	info, _ := s.App(app)
	writeJSON(w, http.StatusOK, info)
}

func (s *Server) setSleepAfter(app string, secs int) error {
	return s.store.Update(func(st *store.State) error {
		a := st.Apps[app]
		if a == nil {
			return store.ErrNotFound
		}
		a.SleepAfter = secs
		return nil
	})
}

func (s *Server) handleWake(w http.ResponseWriter, r *http.Request, email string) {
	app := r.PathValue("app")
	if !s.allow(w, email, app, "deploy") {
		return
	}
	if err := s.Wake(app, email); err != nil {
		writeError(w, err)
		return
	}
	info, _ := s.App(app)
	writeJSON(w, http.StatusOK, info)
}

func sleepLabel(d time.Duration) string {
	if d == 0 {
		return "never"
	}
	return d.String()
}
