package controlplane

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"time"

	"github.com/Kanchi11/haven/internal/store"
)

// Autoscaling. Routers report request counts per app every few seconds; the
// control plane keeps the last minute of them, turns them into a rate, and
// sets each autoscaled app's copies to rate / target, between min and max.
// It scales up at once, and down only to the most copies any decision in the
// last StabilizeFor asked for, so a brief dip does not remove copies that a
// moment later are needed again (as the Kubernetes autoscaler does).

type sample struct {
	at time.Time
	n  int
}

type decision struct {
	at     time.Time
	copies int
}

// recordRequests notes n requests to app, reported now.
func (s *Server) recordRequests(app string, n int, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	h := append(s.traffic[app], sample{now, n})
	cut := 0
	for cut < len(h) && now.Sub(h[cut].at) > s.cfg.RateWindow+time.Minute {
		cut++
	}
	s.traffic[app] = h[cut:]
}

// requestRate is app's requests per second over the rate window.
func (s *Server) requestRate(app string, now time.Time) float64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	total := 0
	for _, x := range s.traffic[app] {
		if now.Sub(x.at) <= s.cfg.RateWindow {
			total += x.n
		}
	}
	return float64(total) / s.cfg.RateWindow.Seconds()
}

// wantCopies is the pure decision: how many copies app should have now.
func wantCopies(current int, rate float64, as store.Autoscale, recent []decision, now time.Time, stabilize time.Duration) (int, int) {
	want := int(math.Ceil(rate / as.TargetRPS))
	want = min(max(want, as.Min, 1), as.Max)
	next := want
	if want < current {
		// Down only as far as every decision in the window allows.
		for _, d := range recent {
			if now.Sub(d.at) <= stabilize && d.copies > next {
				next = d.copies
			}
		}
		next = min(next, current)
	}
	return want, next
}

// autoscale runs one round of decisions.
func (s *Server) autoscale() {
	now := time.Now()
	type change struct {
		app      string
		from, to int
		rate     float64
		target   float64
	}
	var changes []change
	s.store.View(func(st *store.State) {
		for name, a := range st.Apps {
			if a.Autoscale == nil || a.Asleep || a.Current == "" || a.Pending != "" {
				continue
			}
			rate := s.requestRate(name, now)
			s.mu.Lock()
			want, next := wantCopies(a.Copies(), rate, *a.Autoscale, s.decisions[name], now, s.cfg.StabilizeFor)
			h := append(s.decisions[name], decision{now, want})
			for len(h) > 0 && now.Sub(h[0].at) > s.cfg.StabilizeFor {
				h = h[1:]
			}
			s.decisions[name] = h
			s.mu.Unlock()
			if next != a.Copies() {
				changes = append(changes, change{name, a.Copies(), next, rate, a.Autoscale.TargetRPS})
			}
		}
	})
	for _, c := range changes {
		err := s.store.Update(func(st *store.State) error {
			a := st.Apps[c.app]
			if a == nil || a.Autoscale == nil {
				return store.ErrNotFound
			}
			a.Replicas = c.to
			return nil
		})
		if err != nil {
			continue
		}
		s.auditf(c.app, "", "app.scaled", "%d to %d copies: %.1f requests/s, target %.4g per copy", c.from, c.to, c.rate, c.target)
		s.cfg.Log.Info("autoscaled", "app", c.app, "from", c.from, "to", c.to, "rps", math.Round(c.rate*10)/10)
		s.kick()
	}
}

// autoscaleLoop decides every AutoscaleEvery until the server closes.
func (s *Server) autoscaleLoop() {
	defer s.wg.Done()
	t := time.NewTicker(s.cfg.AutoscaleEvery)
	defer t.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-t.C:
			s.autoscale()
		}
	}
}

// handleAutoscale: POST /v1/apps/{app}/autoscale {"min":1,"max":5,"target_rps":50} or {"off":true}.
func (s *Server) handleAutoscale(w http.ResponseWriter, r *http.Request, email string) {
	app := r.PathValue("app")
	if !s.allow(w, email, app, "deploy") {
		return
	}
	var req struct {
		Off       bool    `json:"off"`
		Min       int     `json:"min"`
		Max       int     `json:"max"`
		TargetRPS float64 `json:"target_rps"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad request body"})
		return
	}
	if !req.Off && (req.Min < 1 || req.Max < req.Min || req.Max > MaxReplicas || req.TargetRPS <= 0 || req.TargetRPS > 1e6) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("need 1 <= min <= max <= %d and target_rps > 0", MaxReplicas)})
		return
	}
	err := s.store.Update(func(st *store.State) error {
		a := st.Apps[app]
		if a == nil {
			return store.ErrNotFound
		}
		if req.Off {
			a.Autoscale = nil
			return nil
		}
		a.Autoscale = &store.Autoscale{Min: req.Min, Max: req.Max, TargetRPS: req.TargetRPS}
		a.Replicas = min(max(a.Copies(), req.Min), req.Max)
		return nil
	})
	if err != nil {
		writeError(w, err)
		return
	}
	if req.Off {
		s.auditf(app, email, "app.autoscale", "off")
	} else {
		s.auditf(app, email, "app.autoscale", "%d to %d copies, %.4g requests/s per copy", req.Min, req.Max, req.TargetRPS)
	}
	s.kick()
	info, _ := s.App(app)
	writeJSON(w, http.StatusOK, info)
}
