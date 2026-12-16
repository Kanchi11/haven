package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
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
	mux.HandleFunc("POST /v1/apps/{app}/releases", s.handleUpload)
	mux.HandleFunc("GET /v1/apps", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"apps": s.Apps()})
	})
	mux.HandleFunc("GET /v1/apps/{app}", func(w http.ResponseWriter, r *http.Request) {
		info, err := s.App(r.PathValue("app"))
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, info)
	})
	mux.HandleFunc("DELETE /v1/apps/{app}", func(w http.ResponseWriter, r *http.Request) {
		if err := s.DeleteApp(r.PathValue("app")); err != nil {
			writeError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /v1/apps/{app}/releases/{id}", func(w http.ResponseWriter, r *http.Request) {
		rel, err := s.Release(r.PathValue("app"), r.PathValue("id"))
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, rel)
	})
	mux.HandleFunc("GET /v1/apps/{app}/releases/{id}/log", func(w http.ResponseWriter, r *http.Request) {
		app, id := r.PathValue("app"), r.PathValue("id")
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
	})
	mux.HandleFunc("GET /v1/apps/{app}/logs", func(w http.ResponseWriter, r *http.Request) {
		tail, err := strconv.ParseInt(r.URL.Query().Get("tail"), 10, 64)
		if err != nil || tail <= 0 {
			tail = 64 << 10
		}
		b, err := s.AppLog(r.PathValue("app"), min(tail, 1<<20))
		if err != nil {
			writeError(w, err)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Write(b)
	})
	mux.HandleFunc("GET /v1/routes", func(w http.ResponseWriter, r *http.Request) {
		after, _ := strconv.ParseUint(r.URL.Query().Get("after"), 10, 64)
		ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
		defer cancel()
		routes, v := s.WaitRoutes(ctx, r.URL.Query().Get("epoch"), after)
		writeJSON(w, http.StatusOK, map[string]any{"epoch": s.Epoch(), "version": v, "routes": routes})
	})
	return mux
}

func (s *Server) handleUpload(w http.ResponseWriter, r *http.Request) {
	app := r.PathValue("app")
	if err := ValidName(app); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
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
