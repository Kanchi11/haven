package router

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// consoleEnv: a gate with the console in front of a fake control plane that
// reports what it received.
func consoleEnv(t *testing.T) (*gateEnv, *http.Client) {
	t.Helper()
	cp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var odd []string
		for name := range r.Header {
			if strings.Contains(strings.ToLower(name), "haven") && name != onBehalfHeader && name != CSRFHeader {
				odd = append(odd, name)
			}
		}
		json.NewEncoder(w).Encode(map[string]any{"path": r.URL.RequestURI(), "method": r.Method,
			"auth": r.Header.Get("Authorization"), "onBehalf": r.Header.Get(onBehalfHeader),
			"cookie": r.Header.Get("Cookie"), "other": odd})
	}))
	t.Cleanup(cp.Close)
	dist := t.TempDir()
	os.WriteFile(filepath.Join(dist, "index.html"), []byte("<div id=root></div>"), 0o644)
	os.MkdirAll(filepath.Join(dist, "assets"), 0o755)
	os.WriteFile(filepath.Join(dist, "assets", "app-abc123.js"), []byte("console.log(1)"), 0o644)
	os.WriteFile(filepath.Join(dist, ".env"), []byte("nope"), 0o644)
	u, _ := url.Parse(cp.URL)
	env := newGate(t, func(g *Gate) {
		g.Console = &Console{ControlPlane: u, Token: "internal-tok", Dir: dist}
	})
	c := env.browser(t)
	env.devSignIn(t, c, env.u("console.localhost", "/"), "Kay@Example.com")
	return env, c
}

func TestConsoleProxiesAsTheUser(t *testing.T) {
	env, c := consoleEnv(t)
	req, _ := http.NewRequest(http.MethodGet, env.u("console.localhost", "/api/v1/apps?x=1"), nil)
	req.Header.Set("X-Haven-On-Behalf-Of", "boss@example.com") // forged by the browser
	req.Header["X_Haven_On_Behalf_Of"] = []string{"boss@example.com"}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	json.NewDecoder(resp.Body).Decode(&got)
	resp.Body.Close()
	if got["path"] != "/v1/apps?x=1" || got["auth"] != "Bearer internal-tok" || got["onBehalf"] != "kay@example.com" {
		t.Fatalf("control plane saw %v", got)
	}
	if got["cookie"] != "" {
		t.Errorf("browser cookies forwarded: %v", got["cookie"])
	}
	if others, _ := got["other"].([]any); len(others) != 0 {
		t.Errorf("identity headers leaked through: %v", others)
	}
	if csp := resp.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "script-src 'self'") || !strings.Contains(csp, "frame-ancestors 'none'") {
		t.Errorf("CSP: %q", csp)
	}
}

func TestConsoleCSRFAndInternalEndpoints(t *testing.T) {
	env, c := consoleEnv(t)
	post := func(path string, csrf bool) int {
		req, _ := http.NewRequest(http.MethodPost, env.u("console.localhost", path), strings.NewReader("{}"))
		if csrf {
			req.Header.Set(CSRFHeader, "1")
		}
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if code := post("/api/v1/apps/notes/access", false); code != http.StatusForbidden {
		t.Errorf("POST without CSRF header: %d", code)
	}
	if code := post("/api/v1/apps/notes/access", true); code != http.StatusOK {
		t.Errorf("POST with CSRF header: %d", code)
	}
	for _, p := range []string{"/api/v1/routes", "/api/v1/check?app=x&user=y", "/api/v1/dev/token"} {
		resp, _ := get(t, c, env.u("console.localhost", p))
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("GET %s: %d", p, resp.StatusCode)
		}
	}
	if code := post("/api/v1/tokens", true); code != http.StatusNotFound {
		t.Errorf("POST /api/v1/tokens: %d", code)
	}
}

func TestConsoleNeedsSignIn(t *testing.T) {
	env, _ := consoleEnv(t)
	fresh := env.browser(t)
	resp, _ := get(t, fresh, env.u("console.localhost", "/api/v1/apps"))
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("API without session: %d", resp.StatusCode)
	}
	resp, body := get(t, fresh, env.u("console.localhost", "/apps/notes"))
	if !strings.Contains(body, `name="csrf"`) {
		t.Errorf("page without session did not lead to sign-in: %d", resp.StatusCode)
	}
}

func TestConsoleServesTheApp(t *testing.T) {
	env, c := consoleEnv(t)
	cases := map[string]string{
		"/":                     "<div id=root></div>",
		"/apps/notes/logs":      "<div id=root></div>", // client-side route: index.html
		"/assets/app-abc123.js": "console.log(1)",
		"/.env":                 "<div id=root></div>", // dotfiles never served
	}
	for p, want := range cases {
		resp, body := get(t, c, env.u("console.localhost", p))
		if body != want {
			t.Errorf("%s: %d %q", p, resp.StatusCode, body)
		}
		if p == "/assets/app-abc123.js" && !strings.Contains(resp.Header.Get("Cache-Control"), "immutable") {
			t.Errorf("asset caching: %q", resp.Header.Get("Cache-Control"))
		}
	}
}

func TestConsolePathTraversal(t *testing.T) {
	env, c := consoleEnv(t)
	for _, p := range []string{"/../../../../etc/passwd", "/assets/../../../../etc/passwd", "/%2e%2e/%2e%2e/etc/passwd"} {
		_, body := get(t, c, env.u("console.localhost", p))
		if strings.Contains(body, "root:") {
			t.Fatalf("%s served a file outside the console: %q", p, body)
		}
	}
}

func TestConsoleIsNotAnApp(t *testing.T) {
	// Without a console configured, console.<domain> is just a host nobody can open.
	env := newGate(t, nil)
	env.access.set("kay@example.com", "console", true)
	resp, body := env.devSignIn(t, env.browser(t), env.u("console.localhost", "/"), "kay@example.com")
	if resp.StatusCode == 200 && !strings.Contains(body, "app=console") {
		t.Fatalf("unexpected: %d %s", resp.StatusCode, body)
	}
	_ = fmt.Sprint(io.EOF)
}
