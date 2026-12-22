package router

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Kanchi11/haven/internal/ratelimit"
)

func TestPublicAPI(t *testing.T) {
	type seen struct{ Path, Auth, OnBehalf, User, Cookie string }
	var last seen
	cp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		last = seen{r.URL.Path, r.Header.Get("Authorization"), r.Header.Get(onBehalfHeader), r.Header.Get(userHeader), r.Header.Get("Cookie")}
		json.NewEncoder(w).Encode(map[string]string{"ok": "yes"})
	}))
	defer cp.Close()

	g := &Gate{Key: []byte("0123456789abcdef0123456789abcdef"), Domain: "haven.test", Scheme: "http", Port: 80,
		API: &API{ControlPlane: mustURL(t, cp.URL), InternalToken: "internal-secret"}}
	h := g.Wrap(http.NotFoundHandler())

	do := func(method, target, token string, extra map[string]string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, target, nil)
		r.Host = "api.haven.test"
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		for k, v := range extra {
			r.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}

	// A user's own token reaches the user routes, with nothing else attached.
	last = seen{}
	w := do("GET", "http://api.haven.test/v1/apps", "user-token", map[string]string{
		"Cookie": "haven_session=x", onBehalfHeader: "boss@example.com", "X-Haven_On-Behalf-Of": "boss@example.com", userHeader: "boss@example.com"})
	if w.Code != 200 || last.Path != "/v1/apps" || last.Auth != "Bearer user-token" {
		t.Fatalf("user route: %d %+v", w.Code, last)
	}
	if last.OnBehalf != "" || last.User != "" || last.Cookie != "" {
		t.Errorf("identity or cookies passed through: %+v", last)
	}
	for _, ok := range []struct{ method, path string }{
		{"GET", "/v1/whoami"}, {"POST", "/v1/apps/shop/releases"}, {"GET", "/v1/apps/shop/logs"},
		{"DELETE", "/v1/apps/shop"}, {"POST", "/v1/logout"}, {"GET", "/v1/nodes"},
	} {
		if w := do(ok.method, "http://api.haven.test"+ok.path, "user-token", nil); w.Code != 200 {
			t.Errorf("%s %s: %d, want it passed through", ok.method, ok.path, w.Code)
		}
	}

	// Internal, node-only and development routes do not exist here, however spelled.
	last = seen{}
	for _, bad := range []struct{ method, target string }{
		{"GET", "/v1/routes"}, {"GET", "/v1/check?email=a&app=b"}, {"POST", "/v1/tokens"}, {"POST", "/v1/activity"},
		{"POST", "/v1/wake"}, {"POST", "/v1/dev/token"}, {"POST", "/v1/nodes/n1/heartbeat"},
		{"GET", "/v1/nodes/n1/assignments"}, {"GET", "/v1/artifacts/abc"}, {"GET", "/metrics"}, {"GET", "/healthz"},
		{"GET", "/v1/apps/../routes"}, {"GET", "/v1/apps/x/../../routes"}, {"GET", "/v1/apps//x"},
		{"GET", "/v1/apps%2F..%2Froutes"}, {"GET", "/v1/apps/shop%2Fx"}, {"PUT", "/v1/apps/shop"},
		{"PATCH", "/v1/apps"}, {"POST", "/v1/nodes"}, {"GET", "/"},
	} {
		if w := do(bad.method, "http://api.haven.test"+bad.target, "user-token", nil); w.Code != 404 {
			t.Errorf("%s %s: %d, want 404", bad.method, bad.target, w.Code)
		}
	}
	if last.Path != "" {
		t.Errorf("a refused request reached the control plane: %+v", last)
	}

	// No token, a cookie instead of a token, or the internal token: refused here.
	if w := do("GET", "http://api.haven.test/v1/apps", "", nil); w.Code != 401 || w.Header().Get("WWW-Authenticate") == "" {
		t.Errorf("no token: %d", w.Code)
	}
	if w := do("GET", "http://api.haven.test/v1/apps", "", map[string]string{"Cookie": "haven_session=x"}); w.Code != 401 {
		t.Errorf("cookie only: %d", w.Code)
	}
	if w := do("GET", "http://api.haven.test/v1/apps", "internal-secret", nil); w.Code != 403 {
		t.Errorf("internal token from outside: %d, want 403", w.Code)
	}

	// The API has a limit per client address.
	g.AppLimit = ratelimit.New(1, 2)
	codes := map[int]int{}
	for range 5 {
		codes[do("GET", "http://api.haven.test/v1/apps", "user-token", nil).Code]++
	}
	if codes[429] == 0 {
		t.Errorf("no request was limited: %v", codes)
	}

	// HTTPS: Caddy may get a certificate for the API host.
	ask := TLSAsk(NewTable(), "haven.test")
	rec := httptest.NewRecorder()
	ask(rec, httptest.NewRequest("GET", "/tls-allow?domain=api.haven.test", nil))
	if rec.Code != 200 {
		t.Errorf("TLS for api.haven.test: %d", rec.Code)
	}
}
