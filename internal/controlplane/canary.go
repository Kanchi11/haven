package controlplane

// Canary deploys (M5.6). With a canary policy, a new release does not
// replace the old one at once: it first runs next to it on a small share of
// the requests. Routers count each release's requests and failures (errors
// and 5xx answers) and report them every few seconds; the control plane
// compares the two error rates on the same live traffic. If the new
// release's rate is worse by more than the policy allows, the deploy rolls
// back on its own: the canary copies stop and the old release keeps
// serving everyone. Otherwise the share steps up (10% -> 50% by default)
// and finally the new release takes all the traffic, as an ordinary deploy.
//
// Comparing with the serving release, rather than against a fixed
// threshold, matters: if a database is down both releases fail, and that is
// no reason to blame the new code.

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"slices"
	"time"

	"github.com/Kanchi11/haven/internal/store"
)

// Outcome counts requests and failures to an app's serving release
// (stable) and to the release being tried (canary).
type Outcome struct {
	StableRequests int `json:"stable_requests"`
	StableErrors   int `json:"stable_errors"`
	CanaryRequests int `json:"canary_requests"`
	CanaryErrors   int `json:"canary_errors"`
}

func (o *Outcome) add(x Outcome) {
	o.StableRequests += x.StableRequests
	o.StableErrors += x.StableErrors
	o.CanaryRequests += x.CanaryRequests
	o.CanaryErrors += x.CanaryErrors
}

func (o Outcome) valid() bool {
	ok := func(n int) bool { return n >= 0 && n < 1<<30 }
	return ok(o.StableRequests) && ok(o.StableErrors) && ok(o.CanaryRequests) && ok(o.CanaryErrors) &&
		o.StableErrors <= o.StableRequests && o.CanaryErrors <= o.CanaryRequests
}

// DefaultCanary is used for any field a policy leaves at zero.
var DefaultCanary = store.Canary{Steps: []int{10, 50}, BakeSeconds: 60, MaxErrorIncrease: 0.05, MinRequests: 20}

func withDefaults(c store.Canary) store.Canary {
	if len(c.Steps) == 0 {
		c.Steps = DefaultCanary.Steps
	}
	if c.BakeSeconds == 0 {
		c.BakeSeconds = DefaultCanary.BakeSeconds
	}
	if c.MaxErrorIncrease == 0 {
		c.MaxErrorIncrease = DefaultCanary.MaxErrorIncrease
	}
	if c.MinRequests == 0 {
		c.MinRequests = DefaultCanary.MinRequests
	}
	return c
}

func validCanary(c store.Canary) error {
	if len(c.Steps) > 5 {
		return fmt.Errorf("at most 5 steps")
	}
	for i, p := range c.Steps {
		if p < 1 || p > 99 || (i > 0 && p <= c.Steps[i-1]) {
			return fmt.Errorf("steps must be increasing percentages between 1 and 99")
		}
	}
	if c.BakeSeconds < 0 || c.BakeSeconds > 3600 {
		return fmt.Errorf("bake must be between 1 second and 1 hour")
	}
	if c.MaxErrorIncrease < 0 || c.MaxErrorIncrease >= 1 {
		return fmt.Errorf("max_error_increase must be between 0 and 1")
	}
	if c.MinRequests < 0 || c.MinRequests > 1_000_000 {
		return fmt.Errorf("min_requests must be between 1 and 1,000,000")
	}
	return nil
}

// canaryCopies is how many copies a canary needs for its share: the same
// load per copy as the serving release, and at least one.
func canaryCopies(copies, percent int) int {
	return max(1, int(math.Ceil(float64(copies)*float64(percent)/100)))
}

// canaryVerdict judges an outcome under a policy: whether the canary must be
// rolled back, and why. Too few canary requests is not a verdict either way.
func canaryVerdict(o Outcome, c store.Canary) (rollback bool, why string) {
	if o.CanaryRequests < c.MinRequests {
		return false, ""
	}
	canary := float64(o.CanaryErrors) / float64(o.CanaryRequests)
	stable := 0.0
	if o.StableRequests > 0 {
		stable = float64(o.StableErrors) / float64(o.StableRequests)
	}
	if canary-stable > c.MaxErrorIncrease {
		return true, fmt.Sprintf("the new release failed %.1f%% of %d requests; the serving release %.1f%% of %d",
			100*canary, o.CanaryRequests, 100*stable, o.StableRequests)
	}
	return false, ""
}

// recordOutcomes adds a router's report to app's current canary window.
func (s *Server) recordOutcomes(app string, o Outcome) {
	s.canaryMu.Lock()
	defer s.canaryMu.Unlock()
	if w := s.canaryWindows[app]; w != nil {
		w.add(o)
	}
}

// openWindow starts counting app's outcomes afresh; closeWindow stops.
func (s *Server) openWindow(app string) {
	s.canaryMu.Lock()
	s.canaryWindows[app] = &Outcome{}
	s.canaryMu.Unlock()
}

func (s *Server) closeWindow(app string) {
	s.canaryMu.Lock()
	delete(s.canaryWindows, app)
	s.canaryMu.Unlock()
}

func (s *Server) window(app string) Outcome {
	s.canaryMu.Lock()
	defer s.canaryMu.Unlock()
	if w := s.canaryWindows[app]; w != nil {
		return *w
	}
	return Outcome{}
}

// runCanary walks a pending release through the policy's steps. It returns
// nil when every step passed, or why the release must be rolled back. The
// caller holds the app's lock and has set Pending and the first step's
// percentage.
func (s *Server) runCanary(app, id string, gen, copies int, c store.Canary, say func(string, ...any)) error {
	defer s.closeWindow(app)
	bake := time.Duration(c.BakeSeconds) * time.Second
	for i, pct := range c.Steps {
		if i > 0 {
			err := s.store.Update(func(st *store.State) error {
				st.Apps[app].CanaryPercent = pct
				return nil
			})
			if err != nil {
				return err
			}
			s.kick()
		}
		n := canaryCopies(copies, pct)
		if err := s.waitRollout(app, id, gen, n, s.cfg.BuildTimeout+s.cfg.StartTimeout); err != nil {
			return err
		}
		s.publishRoutes() // the share changed even when the copies did not
		say("Canary: %d%% of requests go to the new release (%d %s) for %s", pct, n, plural(n, "copy", "copies"), bake)
		s.auditf(app, "", "deploy.canary", "release %s on %d%% of requests", id, pct)
		s.openWindow(app)
		tick := time.NewTicker(s.cfg.CanaryCheckEvery)
		deadline := time.NewTimer(bake)
		baking := true
		for baking {
			select {
			case <-s.ctx.Done():
				tick.Stop()
				deadline.Stop()
				return s.ctx.Err()
			case <-tick.C:
				if bad, why := canaryVerdict(s.window(app), c); bad {
					tick.Stop()
					deadline.Stop()
					return fmt.Errorf("%s", why)
				}
			case <-deadline.C:
				baking = false
			}
		}
		tick.Stop()
		o := s.window(app)
		if bad, why := canaryVerdict(o, c); bad {
			return fmt.Errorf("%s", why)
		}
		say("Canary at %d%%: %d requests, %d failed (serving release: %d requests, %d failed)",
			pct, o.CanaryRequests, o.CanaryErrors, o.StableRequests, o.StableErrors)
		if o.CanaryRequests < c.MinRequests {
			say("Only %d requests reached the new release (the policy wants %d to judge it); going on",
				o.CanaryRequests, c.MinRequests)
		}
	}
	return nil
}

// handleCanary: POST /v1/apps/{app}/canary
// {"steps":[10,50],"bake_seconds":60,"max_error_increase":0.05,"min_requests":20} or {"off":true}.
// Fields left out take the defaults.
func (s *Server) handleCanary(w http.ResponseWriter, r *http.Request, email string) {
	app := r.PathValue("app")
	if !s.allow(w, email, app, "deploy") {
		return
	}
	var req struct {
		Off bool `json:"off"`
		store.Canary
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad request body"})
		return
	}
	policy := withDefaults(req.Canary)
	if !req.Off {
		if err := validCanary(policy); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
	}
	err := s.store.Update(func(st *store.State) error {
		a := st.Apps[app]
		if a == nil {
			return store.ErrNotFound
		}
		if req.Off {
			a.Canary = nil
		} else {
			p := policy
			p.Steps = slices.Clone(policy.Steps)
			a.Canary = &p
		}
		return nil
	})
	if err != nil {
		writeError(w, err)
		return
	}
	if req.Off {
		s.auditf(app, email, "app.canary", "off")
	} else {
		s.auditf(app, email, "app.canary", "steps %v%%, %ds each, roll back above +%.1f points of errors",
			policy.Steps, policy.BakeSeconds, 100*policy.MaxErrorIncrease)
	}
	info, _ := s.App(app)
	writeJSON(w, http.StatusOK, info)
}
