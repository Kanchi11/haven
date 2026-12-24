package router

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Kanchi11/haven/internal/auth"
	"github.com/Kanchi11/haven/internal/ratelimit"
)

// fakeAccess is the control plane: who may view which app.
type fakeAccess struct {
	mu      sync.Mutex
	viewers map[string]bool // "email/app"
	calls   int
	minted  []string
}

func (f *fakeAccess) CanView(_ context.Context, email, app string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	return f.viewers[email+"/"+app], nil
}

func (f *fakeAccess) MintToken(_ context.Context, email string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.minted = append(f.minted, email)
	return "hvn_test_" + email, nil
}

// TokenEmail: tokens minted by MintToken are valid; anything else is not.
func (f *fakeAccess) TokenEmail(_ context.Context, tok string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if email, ok := strings.CutPrefix(tok, "hvn_test_"); ok {
		return email, nil
	}
	return "", errBadToken
}

func (f *fakeAccess) set(email, app string, ok bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.viewers[email+"/"+app] = ok
}

type gateEnv struct {
	gate   *Gate
	access *fakeAccess
	srv    *httptest.Server
	port   int
}

// newGate serves the gate in front of an app that echoes who the gate says
// the user is.
func newGate(t *testing.T, configure func(*Gate)) *gateEnv {
	t.Helper()
	env := &gateEnv{access: &fakeAccess{viewers: map[string]bool{}}}
	app := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var extra []string // any other spelling of the identity header that got through
		for name, v := range r.Header {
			if name != userHeader && strings.EqualFold(strings.ReplaceAll(name, "_", "-"), userHeader) {
				extra = append(extra, v...)
			}
		}
		fmt.Fprintf(w, "app=%s user=%s path=%s%s", r.Host, r.Header.Get(userHeader), r.URL.RequestURI(), strings.Join(extra, ","))
	})
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	env.port = ln.Addr().(*net.TCPAddr).Port
	env.gate = &Gate{Key: []byte(strings.Repeat("k", 32)), Domain: "localhost", Port: env.port,
		Access: env.access, DevLogin: true, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	if configure != nil {
		configure(env.gate)
	}
	env.srv = &httptest.Server{Listener: ln, Config: &http.Server{Handler: env.gate.Wrap(app)}}
	env.srv.Start()
	t.Cleanup(env.srv.Close)
	return env
}

// browser returns a client with a cookie jar that sends every *.localhost
// request to the test server, like a real browser on this machine.
func (e *gateEnv) browser(t *testing.T) *http.Client {
	jar, _ := cookiejar.New(nil)
	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, e.srv.Listener.Addr().String())
	}
	return &http.Client{Jar: jar, Transport: &http.Transport{DialContext: dial}, Timeout: 10 * time.Second}
}

func (e *gateEnv) u(host, path string) string {
	return fmt.Sprintf("http://%s:%d%s", host, e.port, path)
}

func get(t *testing.T, c *http.Client, u string) (*http.Response, string) {
	t.Helper()
	resp, err := c.Get(u)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

var csrfField = regexp.MustCompile(`name="csrf" value="([^"]+)"`)

// devSignIn follows the login wall from u and signs in as email.
func (e *gateEnv) devSignIn(t *testing.T, c *http.Client, u, email string) (*http.Response, string) {
	t.Helper()
	resp, body := get(t, c, u)
	m := csrfField.FindStringSubmatch(body)
	if m == nil || resp.Request.URL.Host != fmt.Sprintf("login.localhost:%d", e.port) {
		t.Fatalf("expected the sign-in form on the login host, got %s:\n%s", resp.Request.URL, body)
	}
	resp, err := c.PostForm(e.u("login.localhost", "/dev"), url.Values{"csrf": {m[1]}, "email": {email}})
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

func TestLoginWallAndHandshake(t *testing.T) {
	env := newGate(t, nil)
	env.access.set("sam@x.com", "notes", true)
	c := env.browser(t)

	resp, body := env.devSignIn(t, c, env.u("notes.localhost", "/page?q=1"), "Sam@X.com")
	if resp.StatusCode != 200 || body != fmt.Sprintf("app=notes.localhost:%d user=sam@x.com path=/page?q=1", env.port) {
		t.Fatalf("after sign-in: %d %q", resp.StatusCode, body)
	}
	// Signed in now: straight through, no redirects.
	resp, body = get(t, c, env.u("notes.localhost", "/other"))
	if resp.Request.URL.Path != "/other" || !strings.Contains(body, "user=sam@x.com") {
		t.Fatalf("second visit: %s %q", resp.Request.URL, body)
	}

	// A second app: one bounce through the login host, no form (single sign-on).
	env.access.set("sam@x.com", "wiki", true)
	resp, body = get(t, c, env.u("wiki.localhost", "/"))
	if !strings.Contains(body, "app=wiki.localhost") || !strings.Contains(body, "user=sam@x.com") {
		t.Fatalf("second app: %q", body)
	}
}

func TestUserHeaderCannotBeForged(t *testing.T) {
	env := newGate(t, nil)
	env.access.set("sam@x.com", "notes", true)
	c := env.browser(t)
	env.devSignIn(t, c, env.u("notes.localhost", "/"), "sam@x.com")
	req, _ := http.NewRequest(http.MethodGet, env.u("notes.localhost", "/"), nil)
	req.Header.Set(userHeader, "boss@x.com")
	req.Header["X_Haven_User"] = []string{"boss@x.com"} // what WSGI servers also read as X-Haven-User
	req.Header["x_haven_user"] = []string{"boss@x.com"}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(b), "user=sam@x.com") || strings.Contains(string(b), "boss") {
		t.Fatalf("forged header reached the app: %q", b)
	}
}

func TestStripIdentityHeaders(t *testing.T) {
	h := http.Header{"X-Haven-User": {"a"}, "X_haven_user": {"b"}, "X_Haven-User": {"c"}, "X-Haven-Users": {"keep"}, "Accept": {"keep"}}
	stripIdentityHeaders(h)
	if len(h) != 2 || h.Get("Accept") == "" || h.Get("X-Haven-Users") == "" {
		t.Fatalf("left: %v", h)
	}
}

func TestNoAccess(t *testing.T) {
	env := newGate(t, nil)
	c := env.browser(t)
	resp, body := env.devSignIn(t, c, env.u("secret.localhost", "/"), "eve@x.com")
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(body, "haven share secret eve@x.com") {
		t.Fatalf("got %d:\n%s", resp.StatusCode, body)
	}
	if strings.Contains(body, "app=") {
		t.Fatal("app content leaked")
	}
}

func TestRevokeTakesEffectOnForget(t *testing.T) {
	env := newGate(t, nil)
	env.access.set("sam@x.com", "notes", true)
	c := env.browser(t)
	env.devSignIn(t, c, env.u("notes.localhost", "/"), "sam@x.com")
	before := env.access.calls
	get(t, c, env.u("notes.localhost", "/"))
	if env.access.calls != before {
		t.Error("permission not cached")
	}
	env.access.set("sam@x.com", "notes", false)
	env.gate.ForgetAccess() // what a routes update does
	if resp, _ := get(t, c, env.u("notes.localhost", "/")); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("revoked user got %d", resp.StatusCode)
	}
}

func TestCodes(t *testing.T) {
	env := newGate(t, nil)
	env.access.set("sam@x.com", "notes", true)
	now := time.Now()
	code := auth.Sign(env.gate.Key, auth.Claims{Kind: auth.KindCode, Email: "sam@x.com", Audience: "notes.localhost",
		Nonce: "n1", Expires: now.Add(time.Minute).Unix()})
	cb := func(host, code, ret string) *http.Response {
		c := env.browser(t)
		c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		resp, _ := get(t, c, env.u(host, callbackPath+"?"+url.Values{"code": {code}, "return": {ret}}.Encode()))
		return resp
	}
	if r := cb("wiki.localhost", code, "/"); r.StatusCode != http.StatusBadRequest {
		t.Errorf("code for notes used on wiki: %d", r.StatusCode)
	}
	r := cb("notes.localhost", code, "//evil.com/x")
	if r.StatusCode != http.StatusSeeOther || r.Header.Get("Location") != "/" {
		t.Errorf("open redirect through return: %d %s", r.StatusCode, r.Header.Get("Location"))
	}
	if r := cb("notes.localhost", code, "/"); r.StatusCode != http.StatusBadRequest {
		t.Errorf("code replayed: %d", r.StatusCode)
	}
	session := auth.Sign(env.gate.Key, auth.Claims{Kind: auth.KindSession, Email: "sam@x.com", Audience: "notes.localhost",
		Nonce: "n2", Expires: now.Add(time.Minute).Unix()})
	if r := cb("notes.localhost", session, "/"); r.StatusCode != http.StatusBadRequest {
		t.Errorf("session token used as a code: %d", r.StatusCode)
	}
}

func TestStartRefusesBadReturn(t *testing.T) {
	env := newGate(t, nil)
	c := env.browser(t)
	bad := []string{
		"http://evil.com/",
		"https://notes.localhost:" + fmt.Sprint(env.port) + "/", // other scheme
		"http://notes.localhost:1/",                             // other port
		"http://a.b.localhost:" + fmt.Sprint(env.port) + "/",    // not an app host
		"http://login.localhost:" + fmt.Sprint(env.port) + "/logout",
		"http://user@notes.localhost:" + fmt.Sprint(env.port) + "/",
		"javascript:alert(1)",
	}
	for _, ret := range bad {
		resp, _ := get(t, c, env.u("login.localhost", "/start?return="+url.QueryEscape(ret)))
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("return=%s: %d", ret, resp.StatusCode)
		}
	}
}

func TestDevFormNeedsValidCSRF(t *testing.T) {
	env := newGate(t, nil)
	c := env.browser(t)
	resp, err := c.PostForm(env.u("login.localhost", "/dev"), url.Values{"csrf": {"forged"}, "email": {"a@b.co"}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("forged form accepted: %d", resp.StatusCode)
	}
}

func TestNoSignInMethod(t *testing.T) {
	env := newGate(t, func(g *Gate) { g.DevLogin = false })
	resp, body := get(t, env.browser(t), env.u("notes.localhost", "/"))
	if resp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(body, "--oidc-issuer") {
		t.Fatalf("%d %s", resp.StatusCode, body)
	}
	resp, _ = get(t, env.browser(t), env.u("login.localhost", "/dev"))
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("GET /dev: %d", resp.StatusCode)
	}
}

func TestNonBrowserGets401(t *testing.T) {
	env := newGate(t, nil)
	resp, err := env.browser(t).Post(env.u("notes.localhost", "/api"), "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("got %d", resp.StatusCode)
	}
}

func TestCLILogin(t *testing.T) {
	env := newGate(t, nil)
	c := env.browser(t)
	c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if req.URL.Hostname() == "127.0.0.1" { // stop at the CLI's loopback listener
			return http.ErrUseLastResponse
		}
		return nil
	}
	state := "abcdefghijklmnopqrstu"
	start := env.u("login.localhost", "/cli?"+url.Values{"port": {"45678"}, "state": {state}}.Encode())
	_, body := env.devSignIn(t, c, start, "kay@x.com")
	m := csrfField.FindStringSubmatch(body)
	if m == nil || !strings.Contains(body, "Sign in the Haven CLI?") {
		t.Fatalf("no confirmation page:\n%s", body)
	}
	resp, err := c.PostForm(env.u("login.localhost", "/cli"), url.Values{"csrf": {m[1]}, "port": {"45678"}, "state": {state}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	loc, _ := url.Parse(resp.Header.Get("Location"))
	if loc.Host != "127.0.0.1:45678" || loc.Query().Get("token") != "hvn_test_kay@x.com" || loc.Query().Get("state") != state {
		t.Fatalf("redirect to CLI: %s", resp.Header.Get("Location"))
	}
	// Changing the port after confirming must not work.
	resp, _ = c.PostForm(env.u("login.localhost", "/cli"), url.Values{"csrf": {m[1]}, "port": {"45679"}, "state": {state}})
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("port swapped after confirmation: %d", resp.StatusCode)
	}
	for _, q := range []string{"port=80&state=" + state, "port=45678&state=short"} {
		resp, _ := get(t, c, env.u("login.localhost", "/cli?"+q))
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("/cli?%s: %d", q, resp.StatusCode)
		}
	}
}

// ---- full OpenID Connect sign-in against a fake provider

func TestOIDCSignIn(t *testing.T) {
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	b64 := base64.RawURLEncoding
	var idp *httptest.Server
	var mu sync.Mutex
	pending := map[string][2]string{} // code -> nonce, challenge
	idp = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			json.NewEncoder(w).Encode(map[string]string{"issuer": idp.URL, "authorization_endpoint": idp.URL + "/auth",
				"token_endpoint": idp.URL + "/token", "jwks_uri": idp.URL + "/jwks"})
		case "/jwks":
			json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{"kty": "RSA", "kid": "k", "use": "sig",
				"n": b64.EncodeToString(key.N.Bytes()), "e": b64.EncodeToString(big.NewInt(int64(key.E)).Bytes())}}})
		case "/auth": // the user signs in at the provider; it redirects back with a code
			q := r.URL.Query()
			mu.Lock()
			pending["c1"] = [2]string{q.Get("nonce"), q.Get("code_challenge")}
			mu.Unlock()
			http.Redirect(w, r, q.Get("redirect_uri")+"?"+url.Values{"code": {"c1"}, "state": {q.Get("state")}}.Encode(), http.StatusFound)
		case "/token":
			r.ParseForm()
			mu.Lock()
			p := pending[r.Form.Get("code")]
			mu.Unlock()
			sum := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
			if b64.EncodeToString(sum[:]) != p[1] {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			h, _ := json.Marshal(map[string]string{"alg": "RS256", "kid": "k"})
			c, _ := json.Marshal(map[string]any{"iss": idp.URL, "aud": "cid", "nonce": p[0], "email": "kay@example.com",
				"email_verified": true, "iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix()})
			signing := b64.EncodeToString(h) + "." + b64.EncodeToString(c)
			d := sha256.Sum256([]byte(signing))
			sig, _ := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, d[:])
			json.NewEncoder(w).Encode(map[string]string{"id_token": signing + "." + b64.EncodeToString(sig)})
		}
	}))
	defer idp.Close()

	env := newGate(t, func(g *Gate) { g.DevLogin = false })
	o, err := auth.Discover(context.Background(), idp.URL, "cid", "secret", env.u("login.localhost", "/oidc/callback"))
	if err != nil {
		t.Fatal(err)
	}
	env.gate.OIDC = o
	env.access.set("kay@example.com", "notes", true)

	// The browser: *.localhost goes to the router, anything else to its real address.
	jar, _ := cookiejar.New(nil)
	c := &http.Client{Jar: jar, Transport: &http.Transport{DialContext: func(ctx context.Context, n, addr string) (net.Conn, error) {
		if strings.Contains(addr, "localhost") {
			addr = env.srv.Listener.Addr().String()
		}
		return (&net.Dialer{}).DialContext(ctx, n, addr)
	}}}
	resp, body := get(t, c, env.u("notes.localhost", "/inbox"))
	if !strings.Contains(body, "user=kay@example.com path=/inbox") {
		t.Fatalf("OIDC sign-in: %d %s (at %s)", resp.StatusCode, body, resp.Request.URL)
	}

	// Login CSRF: a browser that really started a sign-in (so it holds the
	// state cookie) arrives at the callback with someone else's state. It
	// must be refused before any code exchange.
	jar2, _ := cookiejar.New(nil)
	victim := &http.Client{Jar: jar2, Transport: c.Transport, CheckRedirect: func(req *http.Request, _ []*http.Request) error {
		if !strings.Contains(req.URL.Host, "localhost") {
			return http.ErrUseLastResponse // stop before the provider
		}
		return nil
	}}
	get(t, victim, env.u("notes.localhost", "/"))
	resp, body = get(t, victim, env.u("login.localhost", "/oidc/callback?code=attackers-code&state=attackers-state"))
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, "did not start here") {
		t.Errorf("mismatched state: %d %s", resp.StatusCode, body)
	}
	// Without the state cookie at all.
	resp, _ = get(t, env.browser(t), env.u("login.localhost", "/oidc/callback?code=c1&state=forged"))
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("no state cookie: %d", resp.StatusCode)
	}
}

func TestRateLimits(t *testing.T) {
	env := newGate(t, func(g *Gate) {
		g.AppLimit = ratelimit.New(1, 3)
		g.LoginLimit = ratelimit.New(0.001, 4)
	})
	env.access.set("sam@x.com", "notes", true)
	env.access.set("kay@x.com", "notes", true)
	sam := env.browser(t)
	env.devSignIn(t, sam, env.u("notes.localhost", "/"), "sam@x.com") // the first token
	var last *http.Response
	for i := 0; i < 3; i++ {
		last, _ = get(t, sam, env.u("notes.localhost", "/"))
	}
	if last.StatusCode != http.StatusTooManyRequests || last.Header.Get("Retry-After") == "" {
		t.Fatalf("over the limit: %d, Retry-After %q", last.StatusCode, last.Header.Get("Retry-After"))
	}
	// Another user is not affected by Sam's traffic.
	kay := env.browser(t)
	if resp, body := env.devSignIn(t, kay, env.u("notes.localhost", "/"), "kay@x.com"); resp.StatusCode != 200 {
		t.Fatalf("kay: %d %s", resp.StatusCode, body)
	}
	// Sign-in attempts are limited per address: the two sign-ins above
	// used 2 of 4; flood the form.
	limited := false
	for i := 0; i < 5; i++ {
		resp, err := env.browser(t).PostForm(env.u("login.localhost", "/dev"), url.Values{"csrf": {"x"}, "email": {"a@b.co"}})
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		limited = limited || resp.StatusCode == http.StatusTooManyRequests
	}
	if !limited {
		t.Fatal("sign-in attempts were not limited")
	}
}

func authSign(key []byte, email, host string) string {
	return auth.Sign(key, auth.Claims{Kind: auth.KindSession, Email: email, Audience: host, Expires: time.Now().Add(time.Hour).Unix()})
}

func TestClientIPBehindProxy(t *testing.T) {
	req := func(remote string, xff ...string) *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.RemoteAddr = remote
		for _, v := range xff {
			r.Header.Add("X-Forwarded-For", v)
		}
		return r
	}
	cases := []struct {
		r     *http.Request
		trust bool
		want  string
	}{
		{req("203.0.113.9:5000", "1.2.3.4"), false, "203.0.113.9"},
		{req("127.0.0.1:5000", "1.2.3.4"), false, "127.0.0.1"},
		{req("127.0.0.1:5000", "6.6.6.6, 1.2.3.4"), true, "1.2.3.4"},   // client-written entry ignored
		{req("127.0.0.1:5000", "6.6.6.6", "1.2.3.4"), true, "1.2.3.4"}, // separate headers too
		{req("203.0.113.9:5000", "1.2.3.4"), true, "203.0.113.9"},      // not via the local proxy
		{req("[::1]:5000", "2001:db8::7"), true, "2001:db8::7"},
		{req("127.0.0.1:5000", "not-an-ip"), true, "127.0.0.1"},
		{req("127.0.0.1:5000"), true, "127.0.0.1"},
	}
	for i, c := range cases {
		if got := clientIP(c.r, c.trust); got != c.want {
			t.Errorf("case %d: %q, want %q", i, got, c.want)
		}
	}
}

// A program calls a private app with its person's Haven token.
func TestBearerTokenForApps(t *testing.T) {
	env := newGate(t, nil)
	env.access.set("kay@example.com", "notes", true)
	c := env.browser(t)
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	call := func(tok, host string) (int, string) {
		req, _ := http.NewRequest(http.MethodGet, env.u(host, "/data"), nil)
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	if code, body := call("hvn_test_kay@example.com", "notes.localhost"); code != 200 || !strings.Contains(body, "user=kay@example.com") {
		t.Fatalf("own token: %d %s", code, body)
	}
	if code, _ := call("hvn_test_sam@example.com", "notes.localhost"); code != 403 {
		t.Fatalf("someone the app is not shared with: %d", code)
	}
	if code, _ := call("hvn_forged", "notes.localhost"); code != 401 {
		t.Fatalf("bad token: %d", code)
	}
	if code, _ := call("hvn_test_kay@example.com", "console.localhost"); code != http.StatusFound {
		t.Fatalf("a token reached the console: %d", code)
	}
	// Not a Haven token: the app's own business, so the login wall stays.
	if code, _ := call("someone-elses-token", "notes.localhost"); code != http.StatusFound {
		t.Fatalf("other bearer: %d", code)
	}
	// Checks are cached: ten calls, one token lookup and one permission check.
	env.access.mu.Lock()
	env.access.calls = 0
	env.access.mu.Unlock()
	env.gate.ForgetAccess()
	for range 10 {
		call("hvn_test_kay@example.com", "notes.localhost")
	}
	env.access.mu.Lock()
	n := env.access.calls
	env.access.mu.Unlock()
	if n != 2 {
		t.Errorf("%d lookups for 10 calls", n)
	}
}

// The app never sees the caller's Haven token.
func TestBearerTokenIsStripped(t *testing.T) {
	var got string
	gate := &Gate{Key: []byte(strings.Repeat("k", 32)), Domain: "localhost", Port: 80, Access: &fakeAccess{viewers: map[string]bool{"kay@example.com/notes": true}},
		Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	h := gate.Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { got = r.Header.Get("Authorization") }))
	req := httptest.NewRequest(http.MethodGet, "http://notes.localhost/", nil)
	req.Header.Set("Authorization", "Bearer hvn_test_kay@example.com")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != 200 || got != "" {
		t.Fatalf("%d, app saw %q", w.Code, got)
	}
}
