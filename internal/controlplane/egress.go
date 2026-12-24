package controlplane

import (
	"encoding/json"
	"net/http"
	"sort"
	"strings"

	"github.com/Kanchi11/haven/internal/egress"
	"github.com/Kanchi11/haven/internal/store"
)

// SetEgress replaces an app's egress allow list (nil: no outgoing
// connections, the default) and rolls its copies over to it.
func (s *Server) SetEgress(app, by string, allow []string) error {
	allow = append([]string(nil), allow...)
	for i := range allow {
		allow[i] = strings.ToLower(strings.TrimSpace(allow[i]))
	}
	sort.Strings(allow)
	if err := egress.Check(allow); err != nil {
		return err
	}
	err := s.store.Update(func(st *store.State) error {
		a := st.Apps[app]
		if a == nil {
			return store.ErrNotFound
		}
		a.Egress = allow
		return nil
	})
	if err != nil {
		return err
	}
	if len(allow) == 0 {
		s.auditf(app, by, "egress.off", "no outgoing connections")
	} else {
		s.auditf(app, by, "egress.allow", "%s", strings.Join(allow, ", "))
	}
	return s.Restart(app)
}

// handleEgress: POST /v1/apps/{app}/egress {"allow": ["api.openai.com"]}.
func (s *Server) handleEgress(w http.ResponseWriter, r *http.Request, email string) {
	app := r.PathValue("app")
	if !s.allow(w, email, app, "deploy") {
		return
	}
	var req struct {
		Allow []string `json:"allow"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad request body"})
		return
	}
	if err := s.SetEgress(app, email, req.Allow); err != nil {
		if strings.HasPrefix(err.Error(), "egress:") {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		writeError(w, err)
		return
	}
	info, _ := s.App(app)
	writeJSON(w, http.StatusOK, info)
}
