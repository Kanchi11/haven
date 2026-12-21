package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Kanchi11/haven/internal/logstore"
	"github.com/Kanchi11/haven/internal/store"
	"github.com/Kanchi11/haven/internal/vault"
)

// ---- secrets

// secretValues decrypts an app's secrets (name -> value).
func (s *Server) secretValues(app string) (map[string]string, error) {
	var as *store.AppSecrets
	s.store.View(func(st *store.State) {
		if x := st.Secrets[app]; x != nil {
			c := *x
			c.Values = map[string]*store.SealedValue{}
			for k, v := range x.Values {
				c.Values[k] = v
			}
			as = &c
		}
	})
	out := map[string]string{}
	if as == nil {
		return out, nil
	}
	key, err := s.vault.AppKey(app, as.Key)
	if err != nil {
		return nil, err
	}
	for name, sv := range as.Values {
		v, err := key.Open(name, sv.Cipher)
		if err != nil {
			return nil, fmt.Errorf("secret %s: %w", name, err)
		}
		out[name] = v
	}
	return out, nil
}

// SecretInfo describes a secret without its value: values are write-only.
type SecretInfo struct {
	Name    string    `json:"name"`
	Updated time.Time `json:"updated"`
	By      string    `json:"by"`
}

// SecretNames lists an app's secrets.
func (s *Server) SecretNames(app string) []SecretInfo {
	out := []SecretInfo{}
	s.store.View(func(st *store.State) {
		if as := st.Secrets[app]; as != nil {
			for name, v := range as.Values {
				out = append(out, SecretInfo{Name: name, Updated: v.Updated, By: v.By})
			}
		}
	})
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// SetSecrets sets and removes an app's secrets in one change, then restarts
// the app so it sees them.
func (s *Server) SetSecrets(app, by string, set map[string]string, unset []string) error {
	for name, v := range set {
		if err := vault.ValidName(name); err != nil {
			return err
		}
		if len(v) > vault.MaxValueBytes {
			return fmt.Errorf("secret %s is larger than %d KB", name, vault.MaxValueBytes>>10)
		}
	}
	err := s.store.Update(func(st *store.State) error {
		if st.Secrets == nil {
			st.Secrets = map[string]*store.AppSecrets{}
		}
		as := st.Secrets[app]
		if as == nil {
			as = &store.AppSecrets{Key: s.vault.NewAppKey(app), Values: map[string]*store.SealedValue{}}
			st.Secrets[app] = as
		}
		key, err := s.vault.AppKey(app, as.Key)
		if err != nil {
			return err
		}
		for _, name := range unset {
			delete(as.Values, name)
		}
		for name, v := range set {
			as.Values[name] = &store.SealedValue{Cipher: key.Seal(name, v), Updated: time.Now(), By: by}
		}
		if len(as.Values) > vault.MaxSecrets {
			return fmt.Errorf("an app can have at most %d secrets", vault.MaxSecrets)
		}
		return nil
	})
	if err != nil {
		return err
	}
	names := make([]string, 0, len(set))
	for n := range set {
		names = append(names, n)
	}
	sort.Strings(names)
	if len(names) > 0 {
		s.auditf(app, by, "secrets.set", "%s", strings.Join(names, ", ")) // names only, never values
	}
	if len(unset) > 0 {
		s.auditf(app, by, "secrets.unset", "%s", strings.Join(unset, ", "))
	}
	return s.Restart(app)
}

func (s *Server) handleGetSecrets(w http.ResponseWriter, r *http.Request, email string) {
	app := r.PathValue("app")
	if !s.allow(w, email, app, "deploy") {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"app": app, "secrets": s.SecretNames(app)})
}

func (s *Server) handleSetSecrets(w http.ResponseWriter, r *http.Request, email string) {
	app := r.PathValue("app")
	if !s.allow(w, email, app, "deploy") {
		return
	}
	var req struct {
		Set   map[string]string `json:"set"`
		Unset []string          `json:"unset"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad request body"})
		return
	}
	if err := s.SetSecrets(app, email, req.Set, req.Unset); err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, store.ErrNotFound) {
			status = http.StatusNotFound
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"app": app, "secrets": s.SecretNames(app)})
}

// ---- audit

// AuditEvent is one entry in an audit log.
type AuditEvent struct {
	Time   time.Time `json:"time"`
	App    string    `json:"app"`
	Actor  string    `json:"actor,omitempty"` // empty: Haven itself
	Action string    `json:"action"`
	Detail string    `json:"detail,omitempty"`
}

// auditf records an event in the app's audit log and the platform-wide one.
func (s *Server) auditf(app, actor, action, format string, args ...any) {
	ev := AuditEvent{Time: time.Now().UTC(), App: app, Actor: actor, Action: action, Detail: fmt.Sprintf(format, args...)}
	if s.metrics != nil {
		s.events.Inc(action)
	}
	line, _ := json.Marshal(ev)
	for _, name := range []string{app, "_platform"} {
		if l, err := s.audit.Log(name); err == nil {
			l.Append(ev.Time, logstore.System, "", string(line))
			l.Sync() // audit records are few and must survive a crash
		}
	}
}

// Audit returns an app's newest audit events, oldest first.
func (s *Server) Audit(app string, limit int) ([]AuditEvent, error) {
	l, err := s.audit.Log(app)
	if err != nil {
		return nil, err
	}
	es, _, err := l.Read(logstore.Query{Newest: true, Limit: limit})
	if err != nil {
		return nil, err
	}
	out := []AuditEvent{}
	for _, e := range es {
		var ev AuditEvent
		if json.Unmarshal([]byte(e.Line), &ev) == nil {
			out = append(out, ev)
		}
	}
	return out, nil
}

func (s *Server) handleAudit(w http.ResponseWriter, r *http.Request, email string) {
	app := r.PathValue("app")
	if !s.allow(w, email, app, "deploy") {
		return
	}
	evs, err := s.Audit(app, 500)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"app": app, "events": evs})
}

// ---- logs

// logQuery reads ?after=SEQ&since=10m|RFC3339&q=TEXT&limit=N&stream=stderr.
func logQuery(r *http.Request) (logstore.Query, error) {
	v := r.URL.Query()
	q := logstore.Query{Limit: 200}
	if a := v.Get("after"); a != "" {
		n, err := strconv.ParseUint(a, 10, 64)
		if err != nil {
			return q, errors.New("after must be a number")
		}
		q.After = n
	} else if id := r.Header.Get("Last-Event-ID"); id != "" { // a reconnecting EventSource
		if n, err := strconv.ParseUint(id, 10, 64); err == nil {
			q.After = n + 1
		}
	} else {
		q.Newest = true // no position: the most recent lines
	}
	if since := v.Get("since"); since != "" {
		if d, err := time.ParseDuration(since); err == nil {
			q.Since = time.Now().Add(-d)
		} else if t, err := time.Parse(time.RFC3339, since); err == nil {
			q.Since = t
		} else {
			return q, errors.New("since must be a duration like 10m or a time like 2026-12-16T10:00:00Z")
		}
		q.Newest = false
	}
	if n, err := strconv.Atoi(v.Get("limit")); err == nil && n > 0 {
		q.Limit = min(n, 5000)
	}
	text, stream := strings.ToLower(v.Get("q")), v.Get("stream")
	if text != "" || stream != "" {
		q.Match = func(e logstore.Entry) bool {
			return (stream == "" || e.Stream == stream) && (text == "" || strings.Contains(strings.ToLower(e.Line), text))
		}
	}
	return q, nil
}

func (s *Server) handleLogs(w http.ResponseWriter, r *http.Request, email string) {
	app := r.PathValue("app")
	if !s.allow(w, email, app, "deploy") {
		return
	}
	q, err := logQuery(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	l, err := s.logs.Log(app)
	if err != nil {
		writeError(w, err)
		return
	}
	if r.URL.Query().Get("follow") == "1" || strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
		s.followLogs(w, r, l, q)
		return
	}
	entries, next, err := l.Read(q)
	if err != nil {
		writeError(w, err)
		return
	}
	if entries == nil {
		entries = []logstore.Entry{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"entries": entries, "next": next})
}

// followLogs streams lines as server-sent events until the client leaves:
// first the lines q selects, then every new one as it is written. Browsers'
// EventSource resumes from the last id after a dropped connection.
func (s *Server) followLogs(w http.ResponseWriter, r *http.Request, l *logstore.Log, q logstore.Query) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "streaming unsupported"})
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no") // tell proxies not to buffer the stream
	w.WriteHeader(http.StatusOK)
	ctx := r.Context()
	for {
		entries, next, err := l.Read(q)
		if err != nil {
			return
		}
		for _, e := range entries {
			b, _ := json.Marshal(e)
			fmt.Fprintf(w, "id: %d\ndata: %s\n\n", e.Seq, b)
		}
		fmt.Fprint(w, ": keep-alive\n\n") // also proves the stream is open
		flusher.Flush()
		q.After, q.Newest, q.Since = next, false, time.Time{}
		waitCtx, cancel := context.WithTimeout(ctx, 15*time.Second) // keep-alive interval
		err = l.Wait(waitCtx, next)
		cancel()
		if ctx.Err() != nil || (err != nil && !errors.Is(err, context.DeadlineExceeded)) {
			return
		}
	}
}
