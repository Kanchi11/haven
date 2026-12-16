package controlplane

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/Kanchi11/haven/internal/auth"
	"github.com/Kanchi11/haven/internal/authz"
	"github.com/Kanchi11/haven/internal/store"
)

// Who is the caller of an API request.
type Who struct {
	Email    string // a signed-in user, or ""
	Internal bool   // the router, using the shared internal token
	Node     bool   // a node agent, using the node token
}

type whoKey struct{}

func hashToken(tok string) string {
	sum := sha256.Sum256([]byte(tok))
	return hex.EncodeToString(sum[:])
}

// MintToken creates an API token for email. The token is shown once; only
// its hash is kept.
func (s *Server) MintToken(email string) (string, error) {
	email = strings.ToLower(strings.TrimSpace(email))
	if !validEmail(email) {
		return "", fmt.Errorf("%q is not an email address", email)
	}
	tok := "hvn_" + auth.RandomString(32)
	err := s.store.Update(func(st *store.State) error {
		if st.Tokens == nil {
			st.Tokens = map[string]*store.Token{}
		}
		st.Tokens[hashToken(tok)] = &store.Token{Email: email, Created: time.Now()}
		return nil
	})
	return tok, err
}

// RevokeToken deletes a token (haven logout).
func (s *Server) RevokeToken(tok string) error {
	return s.store.Update(func(st *store.State) error {
		delete(st.Tokens, hashToken(tok))
		return nil
	})
}

func validEmail(e string) bool {
	local, domain, ok := strings.Cut(e, "@")
	return ok && local != "" && strings.Contains(domain, ".") && !strings.ContainsAny(e, " :#*\t\n") &&
		!strings.HasPrefix(domain, ".") && !strings.HasSuffix(domain, ".") && len(e) <= 254
}

// identify reads the Authorization header.
func (s *Server) identify(r *http.Request) Who {
	scheme, tok, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || tok == "" {
		return Who{}
	}
	if subtle.ConstantTimeCompare([]byte(tok), []byte(s.secrets.NodeToken)) == 1 {
		return Who{Node: true}
	}
	if subtle.ConstantTimeCompare([]byte(tok), []byte(s.secrets.InternalToken)) == 1 {
		// The router's console acting for a signed-in user: that user, with
		// that user's permissions, and not the router's internal powers.
		if onBehalf := r.Header.Get("X-Haven-On-Behalf-Of"); onBehalf != "" {
			if email := strings.ToLower(onBehalf); validEmail(email) {
				return Who{Email: email}
			}
			return Who{}
		}
		return Who{Internal: true}
	}
	var who Who
	s.store.View(func(st *store.State) {
		if t := st.Tokens[hashToken(tok)]; t != nil {
			who.Email = t.Email
		}
	})
	return who
}

// user wraps a handler that needs a signed-in user.
func (s *Server) user(h func(w http.ResponseWriter, r *http.Request, email string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		who := s.identify(r)
		if who.Email == "" {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "not signed in; run: haven login"})
			return
		}
		h(w, r, who.Email)
	}
}

// internal wraps a handler only the router may call.
func (s *Server) internal(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.identify(r).Internal {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "internal endpoint"})
			return
		}
		h(w, r)
	}
}

// ---- permissions

func appObject(app string) authz.Object { return authz.Object{Type: "app", ID: app} }

// Can reports whether email has perm ("view", "deploy", "share") on app.
// Errors (a too-deep group chain) count as no.
func (s *Server) Can(email, app, perm string) bool {
	ok, err := s.authz.Check(appObject(app), perm, email)
	return err == nil && ok
}

// allow checks perm and writes the error response if denied. Callers who
// may not even view an app get 404, so app names do not leak.
func (s *Server) allow(w http.ResponseWriter, email, app, perm string) bool {
	if s.Can(email, app, perm) {
		return true
	}
	exists := false
	s.store.View(func(st *store.State) { exists = st.Apps[app] != nil })
	if !exists || !s.Can(email, app, "view") {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": fmt.Sprintf("no app %q", app)})
		return false
	}
	writeJSON(w, http.StatusForbidden, map[string]string{"error": fmt.Sprintf("you need %s permission on %s; ask its owner", perm, app)})
	return false
}

// writeTuples applies a permission change to the engine and saves it.
func (s *Server) writeTuples(add, remove []authz.Tuple) error {
	s.tuplesMu.Lock()
	defer s.tuplesMu.Unlock()
	if _, err := s.authz.Write(add, remove); err != nil {
		return err
	}
	err := s.store.Update(func(st *store.State) error {
		st.Tuples = s.authz.Tuples()
		return nil
	})
	if err != nil {
		s.authz.Write(remove, add) // undo, so memory matches disk
		return err
	}
	s.publishRoutes() // routers drop cached permission answers on every update
	return nil
}

func owners(e *authz.Engine, app string) []string {
	var out []string
	for _, g := range e.Access(appObject(app)) {
		if g.Relation == "owner" {
			out = append(out, g.Subject)
		}
	}
	return out
}

// ---- access API

type grantReq struct {
	Relation string `json:"relation"` // owner, editor, viewer
	Subject  string `json:"subject"`  // sam@x.com, @x.com, anyone, group:eng#member
}

func (g grantReq) tuple(app string) (authz.Tuple, error) {
	sub, err := authz.ParseSubject(g.Subject)
	if err != nil {
		return authz.Tuple{}, err
	}
	if sub.Object.Type == "user" && sub.Object.ID != "*" && !validEmail(sub.Object.ID) {
		return authz.Tuple{}, fmt.Errorf("%q is not an email address", sub.Object.ID)
	}
	return authz.Tuple{Object: appObject(app), Relation: g.Relation, Subject: sub}, nil
}

func (s *Server) handleGetAccess(w http.ResponseWriter, r *http.Request, email string) {
	app := r.PathValue("app")
	if !s.allow(w, email, app, "deploy") {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"app": app, "grants": s.authz.Access(appObject(app))})
}

func (s *Server) handleChangeAccess(w http.ResponseWriter, r *http.Request, email string) {
	app := r.PathValue("app")
	if !s.allow(w, email, app, "share") {
		return
	}
	var req struct {
		Grant  []grantReq `json:"grant"`
		Revoke []grantReq `json:"revoke"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad request body"})
		return
	}
	var add, remove []authz.Tuple
	for _, list := range []struct {
		in  []grantReq
		out *[]authz.Tuple
	}{{req.Grant, &add}, {req.Revoke, &remove}} {
		for _, g := range list.in {
			t, err := g.tuple(app)
			if err == nil && list.out == &add {
				err = s.authz.Validate(t)
			}
			if err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
				return
			}
			*list.out = append(*list.out, t)
		}
	}
	// Never leave an app without an owner.
	left := map[string]bool{}
	for _, o := range owners(s.authz, app) {
		left[o] = true
	}
	for _, t := range remove {
		if t.Relation == "owner" {
			delete(left, t.Subject.String())
		}
	}
	for _, t := range add {
		if t.Relation == "owner" {
			left[t.Subject.String()] = true
		}
	}
	if len(left) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "an app needs at least one owner"})
		return
	}
	if err := s.writeTuples(add, remove); err != nil {
		writeError(w, err)
		return
	}
	s.cfg.Log.Info("access changed", "app", app, "by", email, "granted", len(add), "revoked", len(remove))
	for _, t := range add {
		s.auditf(app, email, "access.granted", "%s to %s", t.Relation, t.Subject)
	}
	for _, t := range remove {
		s.auditf(app, email, "access.revoked", "%s from %s", t.Relation, t.Subject)
	}
	writeJSON(w, http.StatusOK, map[string]any{"app": app, "grants": s.authz.Access(appObject(app))})
}

// claimOrAuthorize decides whether email may deploy app, creating ownership
// for a new app (or for an app from before M2 that has no owner yet).
func (s *Server) claimOrAuthorize(app, email string) (int, error) {
	if len(owners(s.authz, app)) == 0 {
		owner := authz.Tuple{Object: appObject(app), Relation: "owner",
			Subject: authz.Subject{Object: authz.Object{Type: "user", ID: email}}}
		if err := s.writeTuples([]authz.Tuple{owner}, nil); err != nil {
			return http.StatusInternalServerError, err
		}
		s.auditf(app, email, "app.claimed", "%s became the owner", email)
		return 0, nil
	}
	if s.Can(email, app, "deploy") {
		return 0, nil
	}
	if s.Can(email, app, "view") {
		return http.StatusForbidden, fmt.Errorf("you can view %s but not deploy it; ask its owner for editor access", app)
	}
	return http.StatusForbidden, fmt.Errorf("the name %q is taken; pick another with --name", app)
}

// ---- internal API for the router

func (s *Server) handleCheck(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	perm := q.Get("perm")
	if perm == "" {
		perm = "view"
	}
	writeJSON(w, http.StatusOK, map[string]any{"allowed": s.Can(q.Get("user"), q.Get("app"), perm), "revision": s.authz.Revision()})
}

func (s *Server) handleMintToken(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Email string `json:"email"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad request body"})
		return
	}
	tok, err := s.MintToken(req.Email)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"token": tok, "email": strings.ToLower(req.Email)})
}

// handleDevToken signs a user in without a password. Only with --dev-login,
// and only for requests from this machine.
func (s *Server) handleDevToken(w http.ResponseWriter, r *http.Request) {
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	if !s.cfg.DevLogin || !net.ParseIP(host).IsLoopback() {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "dev login is off"})
		return
	}
	s.handleMintToken(w, r)
}
