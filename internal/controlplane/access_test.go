package controlplane

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Kanchi11/haven/internal/auth"
)

func jsonBody(v any) io.Reader {
	b, _ := json.Marshal(v)
	return bytes.NewReader(b)
}

func share(t *testing.T, api *httptest.Server, tok, app, relation, subject string) int {
	t.Helper()
	code, _ := call(t, api, tok, http.MethodPost, "/v1/apps/"+app+"/access",
		jsonBody(map[string]any{"grant": []map[string]string{{"relation": relation, "subject": subject}}}))
	return code
}

func TestSignInRequired(t *testing.T) {
	_, api := newServer(t, t.TempDir())
	for _, p := range []string{"/v1/apps", "/v1/whoami", "/v1/apps/x/logs"} {
		if code, _ := call(t, api, "", http.MethodGet, p, nil); code != http.StatusUnauthorized {
			t.Errorf("%s without a token: %d", p, code)
		}
		if code, _ := call(t, api, "hvn_madeup", http.MethodGet, p, nil); code != http.StatusUnauthorized {
			t.Errorf("%s with a made-up token: %d", p, code)
		}
	}
	if code, out := call(t, api, apiToken, http.MethodGet, "/v1/whoami", nil); code != 200 || out["email"] != owner {
		t.Errorf("whoami: %d %v", code, out)
	}
}

func TestOwnershipAndSharing(t *testing.T) {
	s, api := newServer(t, t.TempDir())
	deploy(t, s, api, "notes", map[string]string{"index.html": "x"})
	sam := tokenFor(t, s, "sam@example.com")
	ed := tokenFor(t, s, "ed@example.com")

	// A stranger cannot see, take over or delete the app.
	if code, _ := call(t, api, sam, http.MethodGet, "/v1/apps/notes", nil); code != http.StatusNotFound {
		t.Errorf("stranger GET: %d, want 404 (no leaking that it exists)", code)
	}
	code, out := uploadAs(t, api, sam, "notes", pack(t, map[string]string{"index.html": "pwned"}))
	if code != http.StatusForbidden || !strings.Contains(out["error"].(string), "taken") {
		t.Errorf("stranger deploy: %d %v", code, out)
	}
	if code, _ := call(t, api, sam, http.MethodDelete, "/v1/apps/notes", nil); code != http.StatusNotFound {
		t.Errorf("stranger delete: %d", code)
	}
	if code := share(t, api, sam, "notes", "viewer", "sam@example.com"); code != http.StatusNotFound {
		t.Errorf("stranger sharing with themselves: %d", code)
	}
	if _, out := call(t, api, sam, http.MethodGet, "/v1/apps", nil); len(out["apps"].([]any)) != 0 {
		t.Errorf("stranger's app list: %v", out)
	}

	// Shared as viewer: listed and visible, but no deploy, logs or sharing.
	if code := share(t, api, apiToken, "notes", "viewer", "Sam@Example.com"); code != 200 {
		t.Fatalf("share: %d", code)
	}
	if !s.Can("sam@example.com", "notes", "view") {
		t.Fatal("viewer cannot view")
	}
	if _, out := call(t, api, sam, http.MethodGet, "/v1/apps", nil); len(out["apps"].([]any)) != 1 {
		t.Errorf("viewer's app list: %v", out)
	}
	if code, _ := uploadAs(t, api, sam, "notes", pack(t, map[string]string{"index.html": "x"})); code != http.StatusForbidden {
		t.Errorf("viewer deploy: %d", code)
	}
	if code, _ := call(t, api, sam, http.MethodGet, "/v1/apps/notes/logs", nil); code != http.StatusForbidden {
		t.Errorf("viewer logs: %d", code)
	}
	if code := share(t, api, sam, "notes", "viewer", "eve@example.com"); code != http.StatusForbidden {
		t.Errorf("viewer re-sharing: %d", code)
	}

	// Editor can deploy but not share or delete.
	share(t, api, apiToken, "notes", "editor", "ed@example.com")
	if code, _ := uploadAs(t, api, ed, "notes", pack(t, map[string]string{"index.html": "v2"})); code != http.StatusAccepted {
		t.Errorf("editor deploy: %d", code)
	}
	if code, _ := call(t, api, ed, http.MethodDelete, "/v1/apps/notes", nil); code != http.StatusForbidden {
		t.Errorf("editor delete: %d", code)
	}

	// Revoke.
	code, _ = call(t, api, apiToken, http.MethodPost, "/v1/apps/notes/access",
		jsonBody(map[string]any{"revoke": []map[string]string{{"relation": "viewer", "subject": "sam@example.com"}}}))
	if code != 200 || s.Can("sam@example.com", "notes", "view") {
		t.Errorf("revoke: %d, still can view: %v", code, s.Can("sam@example.com", "notes", "view"))
	}
}

func TestSharingRules(t *testing.T) {
	s, api := newServer(t, t.TempDir())
	deploy(t, s, api, "wiki", map[string]string{"index.html": "x"})
	bad := map[string][2]string{
		"anyone as owner":   {"owner", "anyone"},
		"domain as editor":  {"editor", "@example.com"},
		"not an email":      {"viewer", "sam"},
		"computed relation": {"view", "sam@example.com"},
	}
	for name, g := range bad {
		if code := share(t, api, apiToken, "wiki", g[0], g[1]); code != http.StatusBadRequest {
			t.Errorf("%s: %d", name, code)
		}
	}
	code, out := call(t, api, apiToken, http.MethodPost, "/v1/apps/wiki/access",
		jsonBody(map[string]any{"revoke": []map[string]string{{"relation": "owner", "subject": owner}}}))
	if code != http.StatusBadRequest || !strings.Contains(out["error"].(string), "at least one owner") {
		t.Errorf("removing the last owner: %d %v", code, out)
	}
	if code := share(t, api, apiToken, "wiki", "viewer", "anyone"); code != 200 || !s.Can("random@gmail.com", "wiki", "view") {
		t.Errorf("anyone signed in: %d", code)
	}
	if code := share(t, api, apiToken, "wiki", "viewer", "@wrth.it"); code != 200 || !s.Can("x@wrth.it", "wiki", "view") {
		t.Errorf("domain: %d", code)
	}
}

func TestInternalEndpoints(t *testing.T) {
	s, api := newServer(t, t.TempDir())
	deploy(t, s, api, "notes", map[string]string{"index.html": "x"})
	for _, p := range []string{"/v1/routes", "/v1/check?app=notes&user=" + owner} {
		if code, _ := call(t, api, apiToken, http.MethodGet, p, nil); code != http.StatusUnauthorized {
			t.Errorf("%s with a user token: %d", p, code)
		}
	}
	internal := s.secrets.InternalToken
	if _, out := call(t, api, internal, http.MethodGet, "/v1/check?app=notes&user="+owner, nil); out["allowed"] != true {
		t.Errorf("check owner: %v", out)
	}
	if _, out := call(t, api, internal, http.MethodGet, "/v1/check?app=notes&user=eve@example.com", nil); out["allowed"] != false {
		t.Errorf("check stranger: %v", out)
	}
	code, out := call(t, api, internal, http.MethodPost, "/v1/tokens", jsonBody(map[string]string{"email": "New@Example.com"}))
	tok, _ := out["token"].(string)
	if code != 200 || !strings.HasPrefix(tok, "hvn_") {
		t.Fatalf("mint: %d %v", code, out)
	}
	if _, who := call(t, api, tok, http.MethodGet, "/v1/whoami", nil); who["email"] != "new@example.com" {
		t.Errorf("minted token is %v", who)
	}
	if code, _ := call(t, api, apiToken, http.MethodPost, "/v1/tokens", jsonBody(map[string]string{"email": "boss@example.com"})); code != http.StatusUnauthorized {
		t.Errorf("a user minting tokens for others: %d", code)
	}
}

func TestTokensStoredHashedAndRevocable(t *testing.T) {
	data := t.TempDir()
	s, api := newServer(t, data)
	raw, _ := os.ReadFile(filepath.Join(data, "state.json"))
	if strings.Contains(string(raw), apiToken) {
		t.Fatal("state file holds a working token")
	}
	if code, _ := call(t, api, apiToken, http.MethodPost, "/v1/logout", nil); code != http.StatusNoContent {
		t.Fatalf("logout: %d", code)
	}
	if code, _ := call(t, api, apiToken, http.MethodGet, "/v1/whoami", nil); code != http.StatusUnauthorized {
		t.Error("token works after logout")
	}
	_ = s
}

func TestDevLogin(t *testing.T) {
	_, api := newServer(t, t.TempDir())
	if code, _ := call(t, api, "", http.MethodPost, "/v1/dev/token", jsonBody(map[string]string{"email": "a@b.co"})); code != http.StatusNotFound {
		t.Errorf("dev login while off: %d", code)
	}
	s2, err := New(Config{DataDir: t.TempDir(), DevLogin: true, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	api2 := httptest.NewServer(s2.Handler())
	t.Cleanup(func() { api2.Close(); s2.Close() })
	code, out := call(t, api2, "", http.MethodPost, "/v1/dev/token", jsonBody(map[string]string{"email": "a@b.co"}))
	if code != 200 || out["token"] == nil {
		t.Errorf("dev login while on: %d %v", code, out)
	}
	if code, _ := call(t, api2, "", http.MethodPost, "/v1/dev/token", jsonBody(map[string]string{"email": "not-an-email"})); code != http.StatusBadRequest {
		t.Errorf("dev login with a bad email: %d", code)
	}
}

func TestPermissionsSurviveRestart(t *testing.T) {
	data := t.TempDir()
	s1, api1 := newServer(t, data)
	deploy(t, s1, api1, "notes", map[string]string{"index.html": "x"})
	share(t, api1, apiToken, "notes", "viewer", "sam@example.com")
	api1.Close()
	s1.Close()
	s2, err := New(Config{DataDir: data, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	if !s2.Can("sam@example.com", "notes", "view") || !s2.Can(owner, "notes", "share") {
		t.Fatal("permissions lost on restart")
	}
	sec, _ := auth.LoadSecrets(data)
	if sec.InternalToken != s2.secrets.InternalToken {
		t.Fatal("secrets changed on restart")
	}
}

func TestDeleteRemovesPermissions(t *testing.T) {
	s, api := newServer(t, t.TempDir())
	deploy(t, s, api, "temp", map[string]string{"index.html": "x"})
	share(t, api, apiToken, "temp", "viewer", "sam@example.com")
	call(t, api, apiToken, http.MethodDelete, "/v1/apps/temp", nil)
	if len(s.authz.Tuples()) != 0 {
		t.Fatalf("permissions left after delete: %v", s.authz.Tuples())
	}
	// The name is free again, for anyone.
	sam := tokenFor(t, s, "sam@example.com")
	if code, _ := uploadAs(t, api, sam, "temp", pack(t, map[string]string{"index.html": "mine"})); code != http.StatusAccepted {
		t.Errorf("reusing a deleted name: %d", code)
	}
}

func TestOnBehalfOfNeedsTheInternalToken(t *testing.T) {
	s, api := newServer(t, t.TempDir())
	onBehalf := func(tok, as, path string) (int, map[string]any) {
		req, _ := http.NewRequest(http.MethodGet, api.URL+path, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("X-Haven-On-Behalf-Of", as)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}
	internal := s.secrets.InternalToken
	if code, out := onBehalf(internal, "Sam@Example.com", "/v1/whoami"); code != 200 || out["email"] != "sam@example.com" {
		t.Fatalf("console acting for sam: %d %v", code, out)
	}
	// A user's token cannot act for someone else.
	if _, out := onBehalf(apiToken, "boss@example.com", "/v1/whoami"); out["email"] != owner {
		t.Fatalf("user token with on-behalf header: %v", out)
	}
	// Acting for a user drops the router's own powers.
	if code, _ := onBehalf(internal, "sam@example.com", "/v1/routes"); code != http.StatusUnauthorized {
		t.Errorf("on-behalf call reached an internal endpoint: %d", code)
	}
	if code, _ := onBehalf(internal, "not an email", "/v1/whoami"); code != http.StatusUnauthorized {
		t.Errorf("bad on-behalf value: %d", code)
	}
	if err := ValidName("console"); err == nil {
		t.Error("an app may be called console")
	}
}
