package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Kanchi11/haven/internal/archive"
	"github.com/Kanchi11/haven/internal/store"
	"github.com/Kanchi11/haven/internal/version"
)

// MaxUpload is the largest compressed upload accepted.
const MaxUpload = 200 << 20

// Handler returns the control plane's HTTP API.
//
// M1 has no authentication, so havend listens on 127.0.0.1 only. M2 adds
// login and per-app permissions.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte("ok " + version.Version + "\n"))
	})
	mux.HandleFunc("POST /v1/apps/{app}/releases", s.user(s.handleUpload))
	mux.HandleFunc("GET /v1/whoami", s.user(func(w http.ResponseWriter, _ *http.Request, email string) {
		writeJSON(w, http.StatusOK, map[string]string{"email": email})
	}))
	mux.HandleFunc("POST /v1/logout", s.user(func(w http.ResponseWriter, r *http.Request, _ string) {
		_, tok, _ := strings.Cut(r.Header.Get("Authorization"), " ")
		if err := s.RevokeToken(tok); err != nil {
			writeError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	mux.HandleFunc("GET /v1/apps", s.user(func(w http.ResponseWriter, _ *http.Request, email string) {
		writeJSON(w, http.StatusOK, map[string]any{"apps": s.Apps(email)})
	}))
	mux.HandleFunc("GET /v1/apps/{app}", s.user(func(w http.ResponseWriter, r *http.Request, email string) {
		app := r.PathValue("app")
		if !s.allow(w, email, app, "view") {
			return
		}
		info, err := s.App(app)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, info)
	}))
	mux.HandleFunc("DELETE /v1/apps/{app}", s.user(func(w http.ResponseWriter, r *http.Request, email string) {
		app := r.PathValue("app")
		if !s.allow(w, email, app, "share") {
			return
		}
		if err := s.DeleteApp(app); err != nil {
			writeError(w, err)
			return
		}
		s.auditf("_platform", email, "app.deleted", "%s", app)
		s.cfg.Log.Info("app deleted", "app", app, "by", email)
		w.WriteHeader(http.StatusNoContent)
	}))
	mux.HandleFunc("GET /v1/apps/{app}/releases/{id}", s.user(func(w http.ResponseWriter, r *http.Request, email string) {
		app := r.PathValue("app")
		if !s.allow(w, email, app, "deploy") {
			return
		}
		rel, err := s.Release(app, r.PathValue("id"))
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, rel)
	}))
	mux.HandleFunc("GET /v1/apps/{app}/releases/{id}/log", s.user(func(w http.ResponseWriter, r *http.Request, email string) {
		app, id := r.PathValue("app"), r.PathValue("id")
		if !s.allow(w, email, app, "deploy") {
			return
		}
		if _, err := s.Release(app, id); err != nil {
			writeError(w, err)
			return
		}
		offset, _ := strconv.ParseInt(r.URL.Query().Get("offset"), 10, 64)
		b, next, err := s.ReadLog(app, id, max(0, offset))
		if err != nil {
			writeError(w, err)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("X-Log-Offset", strconv.FormatInt(next, 10))
		w.Write(b)
	}))
	mux.HandleFunc("GET /v1/apps/{app}/logs", s.user(s.handleLogs))
	mux.HandleFunc("GET /v1/apps/{app}/audit", s.user(s.handleAudit))
	mux.HandleFunc("GET /v1/apps/{app}/secrets", s.user(s.handleGetSecrets))
	mux.HandleFunc("POST /v1/apps/{app}/secrets", s.user(s.handleSetSecrets))
	mux.HandleFunc("GET /v1/apps/{app}/access", s.user(s.handleGetAccess))
	mux.HandleFunc("POST /v1/apps/{app}/access", s.user(s.handleChangeAccess))

	// For the router only.
	mux.HandleFunc("GET /v1/routes", s.internal(func(w http.ResponseWriter, r *http.Request) {
		// A control plane that just started (or took over) does not yet know
		// which copies are running: until machines have reported in, its
		// routes would be empty and routers would drop every app. Hold the
		// answer until then; routers keep the routes they have meanwhile.
		if d := time.Until(s.syncedAt); d > 0 {
			select {
			case <-time.After(d):
			case <-r.Context().Done():
				return
			}
		}
		after, _ := strconv.ParseUint(r.URL.Query().Get("after"), 10, 64)
		ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
		defer cancel()
		s.WaitRoutes(ctx, r.URL.Query().Get("epoch"), after)
		routes, canaries, v := s.RoutesWithCanaries()
		s.noteColdStarts(routes)
		writeJSON(w, http.StatusOK, map[string]any{"epoch": s.Epoch(), "version": v, "routes": routes,
			"canary": canaries, "asleep": s.AsleepHosts()})
	}))
	mux.HandleFunc("GET /v1/check", s.internal(s.handleCheck))
	mux.HandleFunc("POST /v1/tokens", s.internal(s.handleMintToken))
	mux.HandleFunc("POST /v1/activity", s.internal(s.handleActivity))
	mux.HandleFunc("POST /v1/wake", s.internal(s.handleWakeHost))
	mux.HandleFunc("POST /v1/dev/token", s.handleDevToken)

	// For node agents only.
	mux.HandleFunc("POST /v1/nodes/{name}/heartbeat", s.nodeOnly(s.handleHeartbeat))
	mux.HandleFunc("GET /v1/nodes/{name}/assignments", s.nodeOnly(s.handleAssignments))
	mux.HandleFunc("POST /v1/nodes/{name}/logs", s.nodeOnly(s.handleNodeLogs))
	mux.HandleFunc("POST /v1/nodes/{name}/leave", s.nodeOnly(s.handleLeave))
	mux.HandleFunc("GET /v1/artifacts/{sha}", s.nodeOnly(s.handleArtifact))

	// Nodes and scaling, for people.
	mux.HandleFunc("GET /v1/nodes", s.user(func(w http.ResponseWriter, _ *http.Request, _ string) {
		writeJSON(w, http.StatusOK, map[string]any{"nodes": s.Nodes()})
	}))
	mux.HandleFunc("POST /v1/apps/{app}/scale", s.user(s.handleScale))
	mux.HandleFunc("POST /v1/apps/{app}/sleep", s.user(s.handleSleep))
	mux.HandleFunc("POST /v1/apps/{app}/autoscale", s.user(s.handleAutoscale))
	mux.HandleFunc("POST /v1/apps/{app}/canary", s.user(s.handleCanary))
	mux.HandleFunc("GET /v1/apps/{app}/metrics", s.user(s.handleMetrics))
	mux.HandleFunc("POST /v1/apps/{app}/slo", s.user(s.handleSLO))
	mux.HandleFunc("GET /metrics", s.internal(s.handlePrometheus))
	mux.HandleFunc("POST /v1/apps/{app}/wake", s.user(s.handleWake))
	mux.HandleFunc("POST /v1/apps/{app}/egress", s.user(s.handleEgress))
	mux.HandleFunc("GET /v1/apps/{app}/diagnosis", s.user(s.handleDiagnosis))
	return mux
}

func (s *Server) handleUpload(w http.ResponseWriter, r *http.Request, email string) {
	app := r.PathValue("app")
	if err := ValidName(app); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	// Under the app's lock, so two people cannot both claim a new name.
	lock := s.appLock(app)
	lock.Lock()
	status, err := s.claimOrAuthorize(app, email)
	lock.Unlock()
	if err != nil {
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	id, src, err := s.NewReleaseDir(app)
	if err != nil {
		writeError(w, err)
		return
	}
	body := http.MaxBytesReader(w, r.Body, MaxUpload)
	if err := archive.Extract(body, src, archive.DefaultLimits); err != nil {
		os.RemoveAll(filepath.Dir(src))
		status := http.StatusBadRequest
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			status = http.StatusRequestEntityTooLarge
		}
		writeJSON(w, status, map[string]string{"error": "upload rejected: " + err.Error()})
		return
	}
	rel, err := s.CreateRelease(app, id)
	if err != nil {
		writeError(w, err)
		return
	}
	s.auditf(app, email, "deploy.started", "release %s", id)
	writeJSON(w, http.StatusAccepted, map[string]any{"release": rel, "url": s.URL(app)})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	if errors.Is(err, store.ErrNotFound) {
		status = http.StatusNotFound
	}
	writeJSON(w, status, map[string]string{"error": err.Error()})
}
