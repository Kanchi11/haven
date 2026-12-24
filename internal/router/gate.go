package router

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Kanchi11/haven/internal/endpoints"
	"html/template"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Kanchi11/haven/internal/auth"
	"github.com/Kanchi11/haven/internal/ratelimit"
)

// Gate is the login wall in front of every app. Every request to an app's
// host needs a session for that host, and the signed-in user must have view
// permission on the app; the gate then passes the request on with the user's
// email in X-Haven-User.
//
// Each app is its own host (notes.localhost), and cookies cannot be shared
// across them safely, so sign-in happens once on the login host and is
// carried to each app with a one-time code:
//
//	notes.localhost/page      no session  -> login.localhost/start?return=...
//	login.localhost/start     signed in?  no -> provider sign-in -> back here
//	                          yes -> notes.localhost/_haven/callback?code=...
//	notes.localhost/_haven/callback  code valid, unused -> session cookie -> /page
type Gate struct {
	Key      []byte
	Domain   string // apps are <app>.<Domain>
	Port     int    // public port, for URLs (80 or 443 is left out)
	Scheme   string // "http" or "https"
	Access   AccessChecker
	OIDC     *auth.OIDC   // nil: no provider configured
	DevLogin bool         // password-less sign-in form; development only
	Console  http.Handler // the dashboard at console.<Domain>; nil: none
	API      http.Handler // the API for programs at api.<Domain>; nil: none

	// AppLimit caps each user's requests to each app; LoginLimit caps
	// sign-in attempts per client address. nil: no limit.
	AppLimit   *ratelimit.Limiter
	LoginLimit *ratelimit.Limiter
	Log        *slog.Logger

	// TrustProxy: a TLS terminator on this machine (Caddy) forwards every
	// request, so the client's address is the last X-Forwarded-For entry,
	// the one that proxy appended. Only requests from loopback are believed.
	TrustProxy bool

	nonces *auth.Nonces
	cache  sync.Map // "email\x00app" -> cacheEntry
	now    func() time.Time
}

// AccessChecker is the control plane, as the gate sees it.
type AccessChecker interface {
	CanView(ctx context.Context, email, app string) (bool, error)
	MintToken(ctx context.Context, email string) (string, error)
}

const (
	sessionCookie = "haven_session" // on each app's host
	loginCookie   = "haven_login"   // on the login host
	oidcCookie    = "haven_oidc"    // login host, during a provider round trip
	sessionTTL    = 12 * time.Hour
	codeTTL       = time.Minute
	cacheTTL      = 30 * time.Second
	callbackPath  = "/_haven/callback"
	logoutPath    = "/_haven/logout"
	userHeader    = "X-Haven-User"
	consoleName   = "console" // console.<domain> is the dashboard; no app may take the name
)

type cacheEntry struct {
	allowed bool
	expires time.Time
}

func (g *Gate) init() {
	if g.nonces == nil {
		g.nonces = auth.NewNonces()
	}
	if g.now == nil {
		g.now = time.Now
	}
	if g.Scheme == "" {
		g.Scheme = "http"
	}
	if g.Log == nil {
		g.Log = slog.Default()
	}
}

// ForgetAccess drops cached permission answers. The router calls it whenever
// the control plane's table changes, which includes every permission change,
// so a revoked user is shut out within milliseconds rather than at cache expiry.
func (g *Gate) ForgetAccess() {
	g.cache.Range(func(k, _ any) bool { g.cache.Delete(k); return true })
}

func (g *Gate) loginHost() string { return "login." + g.Domain }

func (g *Gate) url(host, pathAndQuery string) string {
	hp := host
	if !(g.Scheme == "http" && g.Port == 80) && !(g.Scheme == "https" && g.Port == 443) && g.Port != 0 {
		hp = net.JoinHostPort(host, strconv.Itoa(g.Port))
	}
	return g.Scheme + "://" + hp + pathAndQuery
}

// Wrap puts the gate in front of next (the proxy).
func (g *Gate) Wrap(next http.Handler) http.Handler {
	g.init()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Nobody outside may claim to be a user: the app trusts this header.
		stripIdentityHeaders(r.Header)
		host, err := normalizeHost(r.Host)
		if err != nil {
			http.Error(w, "bad host", http.StatusBadRequest)
			return
		}
		if host == g.loginHost() {
			// Each sign-in attempt costs a token: slows guessing and floods.
			if r.Method == http.MethodPost || r.URL.Path == "/oidc/callback" {
				if !g.allow(w, g.LoginLimit, "ip\x00"+clientIP(r, g.TrustProxy)) {
					return
				}
			}
			g.serveLogin(w, r)
			return
		}
		if g.API != nil && host == "api."+g.Domain {
			// Programs sign requests with their own token; there is no
			// login wall here, only a limit per client address.
			if !g.allow(w, g.AppLimit, "api\x00"+clientIP(r, g.TrustProxy)) {
				return
			}
			g.API.ServeHTTP(w, r)
			return
		}
		app, ok := strings.CutSuffix(host, "."+g.Domain)
		if !ok || app == "" || strings.Contains(app, ".") {
			http.Error(w, "unknown host", http.StatusNotFound)
			return
		}
		switch r.URL.Path {
		case callbackPath:
			g.callback(w, r, host)
			return
		case logoutPath:
			g.setCookie(w, sessionCookie, "", -1)
			http.Redirect(w, r, g.url(g.loginHost(), "/logout"), http.StatusSeeOther)
			return
		}
		if tok, ok := haveBearer(r); ok && app != consoleName {
			// A program calling a private app with its person's Haven
			// token (haven token), as Cloud Run takes an identity token.
			email, err := g.tokenEmail(r.Context(), tok)
			if errors.Is(err, errBadToken) {
				http.Error(w, "the Haven token is not valid (run: haven login)", http.StatusUnauthorized)
				return
			}
			if err != nil {
				g.Log.Warn("token check failed", "err", err)
				http.Error(w, "cannot check the token right now; try again", http.StatusServiceUnavailable)
				return
			}
			r.Header.Del("Authorization") // the app never sees the person's token
			g.serveApp(w, r, email, app, host, next)
			return
		}
		email, ok := g.session(r, sessionCookie, host)
		if !ok {
			if strings.HasPrefix(r.URL.Path, "/api/") {
				http.Error(w, `{"error":"sign in required"}`, http.StatusUnauthorized)
				return
			}
			g.toLogin(w, r, host)
			return
		}
		if app == consoleName && g.Console != nil {
			r.Header.Set(userHeader, email) // every signed-in user may open the console
			g.Console.ServeHTTP(w, r)
			return
		}
		g.serveApp(w, r, email, app, host, next)
	})
}

// serveApp lets a signed-in person (or their token) through to app, if
// it is shared with them and they are within the rate limit.
func (g *Gate) serveApp(w http.ResponseWriter, r *http.Request, email, app, host string, next http.Handler) {
	allowed, err := g.canView(r.Context(), email, app)
	if err != nil {
		g.Log.Warn("permission check failed", "err", err)
		http.Error(w, "cannot check access right now; try again", http.StatusServiceUnavailable)
		return
	}
	if !allowed {
		w.WriteHeader(http.StatusForbidden)
		page(w, "No access", fmt.Sprintf("You are signed in as %s, but %s has not been shared with you.", email, app),
			"Ask its owner to run: haven share "+app+" "+email, g.url(host, logoutPath), "Sign in as someone else")
		return
	}
	if !g.allow(w, g.AppLimit, email+"\x00"+app) {
		return
	}
	r.Header.Set(userHeader, email)
	next.ServeHTTP(w, r)
}

// TokenChecker is an AccessChecker that can also say whose API token a
// token is. Without it, apps take browser sessions only.
type TokenChecker interface {
	TokenEmail(ctx context.Context, token string) (string, error)
}

var errBadToken = errors.New("bad token")

// haveBearer returns a Haven API token sent as a bearer token. Other
// bearer tokens are the app's business and pass through untouched.
func haveBearer(r *http.Request) (string, bool) {
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	return tok, ok && strings.HasPrefix(tok, "hvn_")
}

func (g *Gate) tokenEmail(ctx context.Context, tok string) (string, error) {
	tc, ok := g.Access.(TokenChecker)
	if !ok {
		return "", errBadToken
	}
	sum := sha256.Sum256([]byte(tok))
	key := "tok\x00" + hex.EncodeToString(sum[:])
	if v, ok := g.cache.Load(key); ok {
		if e := v.(tokenEntry); g.now().Before(e.expires) {
			return e.email, nil
		}
	}
	email, err := tc.TokenEmail(ctx, tok)
	if err != nil {
		return "", err
	}
	g.cache.Store(key, tokenEntry{email, g.now().Add(cacheTTL)})
	return email, nil
}

type tokenEntry struct {
	email   string
	expires time.Time
}

// allow applies limiter l to key, answering 429 with Retry-After if refused.
func (g *Gate) allow(w http.ResponseWriter, l *ratelimit.Limiter, key string) bool {
	if l == nil {
		return true
	}
	ok, wait := l.Allow(key)
	if !ok {
		w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
		http.Error(w, "too many requests; slow down", http.StatusTooManyRequests)
	}
	return ok
}

// clientIP is the address the request came from. The router is the edge, so
// it uses the connection's address, never a client-supplied header (a load
// balancer in front would need its X-Forwarded-For trusted explicitly).
func clientIP(r *http.Request, trustProxy bool) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if !trustProxy {
		return host
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		return host // not from the local proxy: the header could be forged
	}
	// Earlier entries were written by the client and can say anything; the
	// last one was appended by the proxy itself.
	xff := r.Header.Values("X-Forwarded-For")
	if len(xff) == 0 {
		return host
	}
	parts := strings.Split(xff[len(xff)-1], ",")
	if last := strings.TrimSpace(parts[len(parts)-1]); net.ParseIP(last) != nil {
		return last
	}
	return host
}

// stripIdentityHeaders removes X-Haven-User in every spelling an app server
// might treat as the same header. Python's WSGI servers turn both
// "X-Haven-User" and "X_Haven_User" into HTTP_X_HAVEN_USER, so a client
// sending the underscore form could otherwise pose as anyone (nginx drops
// underscore headers by default for this reason).
func stripIdentityHeaders(h http.Header) {
	for name := range h {
		if strings.EqualFold(strings.ReplaceAll(name, "_", "-"), userHeader) {
			delete(h, name)
		}
	}
}

func (g *Gate) canView(ctx context.Context, email, app string) (bool, error) {
	key := email + "\x00" + app
	if v, ok := g.cache.Load(key); ok {
		if e := v.(cacheEntry); g.now().Before(e.expires) {
			return e.allowed, nil
		}
	}
	allowed, err := g.Access.CanView(ctx, email, app)
	if err != nil {
		return false, err
	}
	g.cache.Store(key, cacheEntry{allowed, g.now().Add(cacheTTL)})
	return allowed, nil
}

// toLogin sends a browser to sign in; API clients get a plain 401.
func (g *Gate) toLogin(w http.ResponseWriter, r *http.Request, host string) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "sign in required", http.StatusUnauthorized)
		return
	}
	back := g.url(host, r.URL.RequestURI())
	http.Redirect(w, r, g.url(g.loginHost(), "/start?return="+url.QueryEscape(back)), http.StatusFound)
}

// callback turns a one-time code into a session cookie for this host.
func (g *Gate) callback(w http.ResponseWriter, r *http.Request, host string) {
	q := r.URL.Query()
	c, err := auth.Verify(g.Key, q.Get("code"), auth.KindCode, host, g.now())
	if err != nil || !g.nonces.Use(c.Nonce, time.Unix(c.Expires, 0), g.now()) {
		w.WriteHeader(http.StatusBadRequest)
		page(w, "Sign-in link expired", "That sign-in link was already used or is too old.", "", g.url(host, "/"), "Try again")
		return
	}
	session := auth.Sign(g.Key, auth.Claims{Kind: auth.KindSession, Email: c.Email, Audience: host,
		Expires: g.now().Add(sessionTTL).Unix()})
	g.setCookie(w, sessionCookie, session, int(sessionTTL.Seconds()))
	http.Redirect(w, r, safePath(q.Get("return")), http.StatusSeeOther)
}

// safePath keeps a redirect on the same host: a path, never "//evil.com".
func safePath(p string) string {
	if !strings.HasPrefix(p, "/") || strings.HasPrefix(p, "//") || strings.HasPrefix(p, `/\`) || strings.ContainsAny(p, "\r\n") {
		return "/"
	}
	return p
}

// session returns the email in a valid session cookie for host.
func (g *Gate) session(r *http.Request, name, host string) (string, bool) {
	ck, err := r.Cookie(name)
	if err != nil {
		return "", false
	}
	c, err := auth.Verify(g.Key, ck.Value, auth.KindSession, host, g.now())
	if err != nil {
		return "", false
	}
	return c.Email, true
}

func (g *Gate) setCookie(w http.ResponseWriter, name, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{Name: name, Value: value, Path: "/", MaxAge: maxAge,
		HttpOnly: true, Secure: g.Scheme == "https", SameSite: http.SameSiteLaxMode})
}

// ---- the login host

func (g *Gate) serveLogin(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Frame-Options", "DENY") // no clickjacking of the sign-in pages
	switch {
	case r.URL.Path == "/start" && r.Method == http.MethodGet:
		g.start(w, r)
	case r.URL.Path == "/dev" && r.Method == http.MethodPost:
		g.devSignIn(w, r)
	case r.URL.Path == "/oidc/callback" && r.Method == http.MethodGet:
		g.oidcCallback(w, r)
	case r.URL.Path == "/cli" && (r.Method == http.MethodGet || r.Method == http.MethodPost):
		g.cliLogin(w, r)
	case r.URL.Path == "/logout":
		g.setCookie(w, loginCookie, "", -1)
		page(w, "Signed out", "You are signed out of Haven.", "", "", "")
	default:
		http.NotFound(w, r)
	}
}

// validReturn accepts only URLs on an app host under our domain, or the
// login host's own /cli page, on our scheme and port. Anything else would make
// the login host an open redirect, a phishing tool.
func (g *Gate) validReturn(raw string) (*url.URL, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != g.Scheme || u.User != nil || u.Opaque != "" {
		return nil, false
	}
	if g.url(u.Hostname(), "") != g.Scheme+"://"+u.Host {
		return nil, false // wrong port
	}
	host := strings.ToLower(u.Hostname())
	if host == g.loginHost() {
		return u, u.Path == "/cli"
	}
	app, ok := strings.CutSuffix(host, "."+g.Domain)
	return u, ok && app != "" && !strings.Contains(app, ".")
}

func (g *Gate) start(w http.ResponseWriter, r *http.Request) {
	back, ok := g.validReturn(r.URL.Query().Get("return"))
	if !ok {
		http.Error(w, "bad return address", http.StatusBadRequest)
		return
	}
	if email, ok := g.session(r, loginCookie, g.loginHost()); ok {
		g.finish(w, r, email, back)
		return
	}
	if g.OIDC != nil {
		verifier, challenge := auth.PKCE()
		st := oidcState{State: auth.RandomString(16), Nonce: auth.RandomString(16), Verifier: verifier, Return: back.String()}
		http.SetCookie(w, &http.Cookie{Name: oidcCookie, Path: "/oidc", MaxAge: 600, HttpOnly: true,
			Secure: g.Scheme == "https", SameSite: http.SameSiteLaxMode,
			Value: auth.SignValue(g.Key, "oidc", st, g.now().Add(10*time.Minute))})
		http.Redirect(w, r, g.OIDC.AuthURL(st.State, st.Nonce, challenge), http.StatusFound)
		return
	}
	if g.DevLogin {
		csrf := auth.SignValue(g.Key, "dev-form", back.String(), g.now().Add(10*time.Minute))
		devForm(w, csrf)
		return
	}
	w.WriteHeader(http.StatusServiceUnavailable)
	page(w, "Sign-in is not set up", "This Haven has no sign-in provider configured.",
		"Start the router with --oidc-issuer (see the README) or, on your own machine, --dev-login.", "", "")
}

type oidcState struct {
	State, Nonce, Verifier, Return string
}

// finish signs the browser in on the login host and carries the login on.
func (g *Gate) finish(w http.ResponseWriter, r *http.Request, email string, back *url.URL) {
	if _, ok := g.session(r, loginCookie, g.loginHost()); !ok {
		g.setCookie(w, loginCookie, auth.Sign(g.Key, auth.Claims{Kind: auth.KindSession, Email: email,
			Audience: g.loginHost(), Expires: g.now().Add(sessionTTL).Unix()}), int(sessionTTL.Seconds()))
	}
	host := strings.ToLower(back.Hostname())
	if host == g.loginHost() { // the CLI page
		http.Redirect(w, r, back.String(), http.StatusSeeOther)
		return
	}
	code := auth.Sign(g.Key, auth.Claims{Kind: auth.KindCode, Email: email, Audience: host,
		Nonce: auth.RandomString(16), Expires: g.now().Add(codeTTL).Unix()})
	q := url.Values{"code": {code}, "return": {back.RequestURI()}}
	http.Redirect(w, r, g.url(host, callbackPath+"?"+q.Encode()), http.StatusSeeOther)
}

func (g *Gate) devSignIn(w http.ResponseWriter, r *http.Request) {
	if !g.DevLogin {
		http.NotFound(w, r)
		return
	}
	var back string
	if err := auth.VerifyValue(g.Key, r.PostFormValue("csrf"), "dev-form", &back, g.now()); err != nil {
		http.Error(w, "form expired; go back and try again", http.StatusBadRequest)
		return
	}
	email := strings.ToLower(strings.TrimSpace(r.PostFormValue("email")))
	local, domain, ok := strings.Cut(email, "@")
	if !ok || local == "" || !strings.Contains(domain, ".") || strings.ContainsAny(email, " :#*") {
		http.Error(w, "enter an email address", http.StatusBadRequest)
		return
	}
	u, ok := g.validReturn(back)
	if !ok {
		http.Error(w, "bad return address", http.StatusBadRequest)
		return
	}
	g.Log.Info("dev sign-in", "email", email)
	g.finish(w, r, email, u)
}

func (g *Gate) oidcCallback(w http.ResponseWriter, r *http.Request) {
	if g.OIDC == nil {
		http.NotFound(w, r)
		return
	}
	var st oidcState
	ck, err := r.Cookie(oidcCookie)
	if err != nil || auth.VerifyValue(g.Key, ck.Value, "oidc", &st, g.now()) != nil ||
		r.URL.Query().Get("state") != st.State {
		http.Error(w, "sign-in session expired or did not start here; try again", http.StatusBadRequest)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: oidcCookie, Path: "/oidc", MaxAge: -1})
	if e := r.URL.Query().Get("error"); e != "" {
		http.Error(w, "the sign-in provider said: "+e, http.StatusBadRequest)
		return
	}
	raw, err := g.OIDC.Exchange(r.Context(), r.URL.Query().Get("code"), st.Verifier)
	var email string
	if err == nil {
		email, err = g.OIDC.VerifyIDToken(r.Context(), raw, st.Nonce)
	}
	if err != nil {
		g.Log.Warn("sign-in failed", "err", err)
		http.Error(w, "sign-in failed", http.StatusUnauthorized)
		return
	}
	back, ok := g.validReturn(st.Return)
	if !ok {
		http.Error(w, "bad return address", http.StatusBadRequest)
		return
	}
	g.Log.Info("signed in", "email", email)
	g.finish(w, r, email, back)
}

// cliLogin gives the haven CLI an API token. The CLI listens on
// 127.0.0.1:PORT and opens this page; after sign-in and a confirmation
// click, the browser is sent to the CLI with the token (the loopback redirect
// of RFC 8252). The click stops a malicious page from silently minting tokens.
func (g *Gate) cliLogin(w http.ResponseWriter, r *http.Request) {
	port, err := strconv.Atoi(r.FormValue("port"))
	state := r.FormValue("state")
	if err != nil || port < 1024 || port > 65535 || len(state) < 16 || len(state) > 128 {
		http.Error(w, "bad CLI login request", http.StatusBadRequest)
		return
	}
	email, ok := g.session(r, loginCookie, g.loginHost())
	if !ok {
		back := g.url(g.loginHost(), "/cli?"+url.Values{"port": {strconv.Itoa(port)}, "state": {state}}.Encode())
		http.Redirect(w, r, g.url(g.loginHost(), "/start?return="+url.QueryEscape(back)), http.StatusFound)
		return
	}
	type confirm struct {
		Email, State string
		Port         int
	}
	if r.Method == http.MethodGet {
		csrf := auth.SignValue(g.Key, "cli-confirm", confirm{email, state, port}, g.now().Add(10*time.Minute))
		cliConfirm(w, email, port, state, csrf)
		return
	}
	var c confirm
	if auth.VerifyValue(g.Key, r.PostFormValue("csrf"), "cli-confirm", &c, g.now()) != nil ||
		c.Email != email || c.State != state || c.Port != port {
		http.Error(w, "confirmation expired; run haven login again", http.StatusBadRequest)
		return
	}
	tok, err := g.Access.MintToken(r.Context(), email)
	if err != nil {
		g.Log.Warn("minting CLI token failed", "err", err)
		http.Error(w, "could not create a token right now", http.StatusServiceUnavailable)
		return
	}
	q := url.Values{"token": {tok}, "state": {state}, "email": {email}}
	http.Redirect(w, r, fmt.Sprintf("http://127.0.0.1:%d/callback?%s", port, q.Encode()), http.StatusSeeOther)
}

// ---- pages (html/template escapes everything)

var pageTmpl = template.Must(template.New("page").Parse(`<!doctype html>
<meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>{{.Title}} · Haven</title>
<style>body{font:16px/1.5 system-ui,sans-serif;max-width:32rem;margin:15vh auto;padding:0 1rem;color:#1d1d1f}
h1{font-size:1.4rem}code{background:#f2f2f2;padding:.1rem .3rem;border-radius:4px}
input,button{font:inherit;padding:.5rem .7rem;border-radius:6px;border:1px solid #bbb}
button{background:#1d1d1f;color:#fff;border-color:#1d1d1f;cursor:pointer}.muted{color:#666}</style>
<h1>{{.Title}}</h1><p>{{.Text}}</p>
{{if .Hint}}<p class="muted"><code>{{.Hint}}</code></p>{{end}}
{{if .Link}}<p><a href="{{.Link}}">{{.LinkText}}</a></p>{{end}}
{{if .Form}}{{.Form}}{{end}}`))

func page(w http.ResponseWriter, title, text, hint, link, linkText string) {
	pageWith(w, title, text, hint, link, linkText, "")
}

func pageWith(w http.ResponseWriter, title, text, hint, link, linkText string, form template.HTML) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	pageTmpl.Execute(w, map[string]any{"Title": title, "Text": text, "Hint": hint, "Link": link, "LinkText": linkText, "Form": form})
}

var devFormTmpl = template.Must(template.New("dev").Parse(`<form method="post" action="/dev">
<input type="hidden" name="csrf" value="{{.}}">
<p><input name="email" type="email" placeholder="you@example.com" required autofocus> <button>Sign in</button></p></form>`))

func devForm(w http.ResponseWriter, csrf string) {
	var b strings.Builder
	devFormTmpl.Execute(&b, csrf)
	pageWith(w, "Sign in to Haven", "Development sign-in: no password, for your own machine only.", "", "", "", template.HTML(b.String()))
}

var cliTmpl = template.Must(template.New("cli").Parse(`<form method="post" action="/cli">
<input type="hidden" name="csrf" value="{{.CSRF}}"><input type="hidden" name="port" value="{{.Port}}">
<input type="hidden" name="state" value="{{.State}}"><p><button>Sign in the CLI</button></p></form>`))

func cliConfirm(w http.ResponseWriter, email string, port int, state, csrf string) {
	var b strings.Builder
	cliTmpl.Execute(&b, map[string]any{"CSRF": csrf, "Port": port, "State": state})
	pageWith(w, "Sign in the Haven CLI?", "The haven command on this computer is asking to act as "+email+".",
		"Only continue if you just ran: haven login", "", "", template.HTML(b.String()))
}

// ---- the control plane client

// ControlPlane is the router's client for the control plane's internal API.
type ControlPlane struct {
	URL       string          // one control plane; or
	Endpoints *endpoints.List // several, of which the leader answers
	Token     string          // the internal token
	HTTP      *http.Client
}

func (c *ControlPlane) base() string {
	if c.Endpoints != nil {
		return c.Endpoints.Base()
	}
	return c.URL
}

// CanView asks whether email may view app.
func (c *ControlPlane) CanView(ctx context.Context, email, app string) (bool, error) {
	var out struct {
		Allowed bool `json:"allowed"`
	}
	q := url.Values{"user": {email}, "app": {app}, "perm": {"view"}}
	err := c.do(ctx, http.MethodGet, "/v1/check?"+q.Encode(), nil, &out)
	return out.Allowed, err
}

// TokenEmail asks the control plane whose API token tok is.
func (c *ControlPlane) TokenEmail(ctx context.Context, tok string) (string, error) {
	base := c.base()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/v1/whoami", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	client := c.HTTP
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		if c.Endpoints != nil && endpoints.Unreachable(err) {
			c.Endpoints.Failed(base)
		}
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		return "", errBadToken
	}
	var out struct {
		Email string `json:"email"`
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&out) != nil || out.Email == "" {
		return "", fmt.Errorf("control plane: whoami: %s", resp.Status)
	}
	return out.Email, nil
}

// MintToken asks the control plane for an API token for email.
func (c *ControlPlane) MintToken(ctx context.Context, email string) (string, error) {
	var out struct {
		Token string `json:"token"`
	}
	body, _ := json.Marshal(map[string]string{"email": email})
	err := c.do(ctx, http.MethodPost, "/v1/tokens", strings.NewReader(string(body)), &out)
	return out.Token, err
}

func (c *ControlPlane) do(ctx context.Context, method, path string, body *strings.Reader, v any) error {
	var req *http.Request
	var err error
	base := c.base()
	if body != nil {
		req, err = http.NewRequestWithContext(ctx, method, base+path, body)
	} else {
		req, err = http.NewRequestWithContext(ctx, method, base+path, nil)
	}
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	client := c.HTTP
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		if c.Endpoints != nil && endpoints.Unreachable(err) {
			c.Endpoints.Failed(base)
		}
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("control plane: %s %s: %s", method, path, resp.Status)
	}
	if err := json.NewDecoder(resp.Body).Decode(v); err != nil {
		return errors.New("control plane: bad response")
	}
	return nil
}
