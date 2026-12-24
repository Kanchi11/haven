package controlplane

import (
	"net/http"

	"github.com/Kanchi11/haven/internal/diagnose"
	"github.com/Kanchi11/haven/internal/logstore"
)

// Diagnose explains what is wrong with app's latest release, if anything.
func (s *Server) Diagnose(app string) (diagnose.Report, error) {
	info, err := s.App(app)
	if err != nil {
		return diagnose.Report{}, err
	}
	in := diagnose.Input{App: app, Restarts: info.Restarts, Unschedulable: info.Unschedulable, Egress: info.Egress}
	if len(info.Releases) > 0 {
		latest := info.Releases[0]
		in.Status, in.Error = latest.Status, latest.Error
		if rel, err := s.Release(app, latest.ID); err == nil && rel.Plan != nil {
			in.Kind, in.Scratch = string(rel.Plan.Kind), rel.Plan.Scratch
		}
		if b, _, err := s.ReadLog(app, latest.ID, 0); err == nil {
			in.BuildLog = string(b)
		}
	}
	if l, err := s.logs.Log(app); err == nil {
		entries, _, _ := l.Read(logstore.Query{Limit: 300, Newest: true})
		for _, e := range entries {
			line := e.Line
			if e.Stream == "system" {
				line = "haven: " + line
			}
			in.AppLog = append(in.AppLog, line)
		}
	}
	return diagnose.Diagnose(in), nil
}

// handleDiagnosis: GET /v1/apps/{app}/diagnosis. It reads the app's logs,
// so it needs the same role as reading them.
func (s *Server) handleDiagnosis(w http.ResponseWriter, r *http.Request, email string) {
	app := r.PathValue("app")
	if !s.allow(w, email, app, "deploy") {
		return
	}
	rep, err := s.Diagnose(app)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, rep)
}
