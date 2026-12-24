package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Kanchi11/haven/internal/agent"
	"github.com/Kanchi11/haven/internal/auth"
	"github.com/Kanchi11/haven/internal/controlplane"
)

// newCLI starts a control plane (dev login on) and returns a CLI signed in
// as kay@example.com.
func newCLI(t *testing.T) (*cli, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	data := t.TempDir()
	cp, err := controlplane.New(controlplane.Config{DataDir: data, DevLogin: true, SyncGrace: 100 * time.Millisecond,
		ScheduleEvery: 100 * time.Millisecond, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	api := httptest.NewServer(cp.Handler())
	// One machine to run the apps.
	sec, _ := auth.LoadSecrets(data)
	ag, err := agent.New(agent.Config{Name: "node-1", ControlPlane: api.URL, Token: sec.NodeToken, DataDir: t.TempDir(),
		Heartbeat: 100 * time.Millisecond, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { ag.Run(ctx); close(done) }()
	t.Cleanup(func() { cp.Close(); api.Close(); cancel(); <-done })
	c, out, errOut := cliFor(t, api.URL)
	if code := c.run([]string{"login", "--dev", "kay@example.com"}); code != 0 {
		t.Fatalf("login: %s", errOut)
	}
	out.Reset()
	return c, out, errOut
}

func cliFor(t *testing.T, server string) (*cli, *bytes.Buffer, *bytes.Buffer) {
	var out, errOut bytes.Buffer
	return &cli{out: &out, err: &errOut, server: server, http: http.DefaultClient, poll: 50 * time.Millisecond,
		credPath: filepath.Join(t.TempDir(), "credentials.json"), loginWait: 5 * time.Second,
		openBrowser: func(string) error { return nil }}, &out, &errOut
}

func TestExitCodes(t *testing.T) {
	c, _, _ := newCLI(t)
	cases := map[string]struct {
		args []string
		want int
	}{
		"no args":       {nil, 2},
		"version":       {[]string{"version"}, 0},
		"help":          {[]string{"help"}, 0},
		"share no args": {[]string{"share"}, 1},
		"unknown cmd":   {[]string{"launch"}, 2},
		"logs no app":   {[]string{"logs"}, 1},
		"missing dir":   {[]string{"deploy", "/no/such/folder"}, 1},
	}
	for name, tc := range cases {
		if got := c.run(tc.args); got != tc.want {
			t.Errorf("%s: run(%v) = %d, want %d", name, tc.args, got, tc.want)
		}
	}
}

func TestDeployListLogsDelete(t *testing.T) {
	c, out, errOut := newCLI(t)
	dir := filepath.Join(t.TempDir(), "My Site")
	os.Mkdir(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "index.html"), []byte("hello"), 0o644)
	os.WriteFile(filepath.Join(dir, ".env"), []byte("SECRET=1"), 0o644)

	if code := c.run([]string{"deploy", dir}); code != 0 {
		t.Fatalf("deploy exit %d\nout:\n%s\nerr:\n%s", code, out, errOut)
	}
	for _, want := range []string{"Uploading my-site", "left out .env", "Detected static app", "Live at http://my-site.localhost:8080"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("deploy output lacks %q:\n%s", want, out)
		}
	}

	out.Reset()
	c.run([]string{"apps"})
	if !strings.Contains(out.String(), "my-site") || !strings.Contains(out.String(), "running") {
		t.Errorf("apps:\n%s", out)
	}

	out.Reset()
	if code := c.run([]string{"logs", "my-site"}); code != 0 || !strings.Contains(out.String(), "starting release") {
		t.Errorf("logs exit %d:\n%s%s", code, out, errOut)
	}

	out.Reset()
	if code := c.run([]string{"delete", "my-site"}); code != 0 {
		t.Fatalf("delete exit %d: %s", code, errOut)
	}
	errOut.Reset()
	if code := c.run([]string{"logs", "my-site"}); code != 1 || !strings.Contains(errOut.String(), `no app "my-site"`) {
		t.Errorf("logs after delete: exit %d %s", code, errOut)
	}
}

func TestDeployFailureShowsLog(t *testing.T) {
	c, out, errOut := newCLI(t)
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "Procfile"), []byte("web: echo oh no >&2; exit 1\n"), 0o644)
	if code := c.run([]string{"deploy", dir, "--name", "broken"}); code != 1 {
		t.Fatalf("exit %d", code)
	}
	if !strings.Contains(out.String(), "Deploy failed") || !strings.Contains(errOut.String(), "failed") {
		t.Errorf("out:\n%s\nerr:\n%s", out, errOut)
	}
}

func TestUnreachableServer(t *testing.T) {
	c, _, errOut := cliFor(t, "http://127.0.0.1:1")
	if code := c.run([]string{"apps"}); code != 1 || !strings.Contains(errOut.String(), "is havend running?") {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
}

func TestNameFromFolder(t *testing.T) {
	cases := map[string]string{
		"/x/My Notes_App":               "my-notes-app",
		"/x/--weird--":                  "weird",
		"/x/" + strings.Repeat("a", 50): strings.Repeat("a", 40),
	}
	for in, want := range cases {
		if got := nameFromFolder(in); got != want {
			t.Errorf("nameFromFolder(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSharingFromTheCLI(t *testing.T) {
	kay, out, errOut := newCLI(t)
	dir := filepath.Join(t.TempDir(), "notes")
	os.Mkdir(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "index.html"), []byte("hi"), 0o644)
	if code := kay.run([]string{"deploy", dir}); code != 0 {
		t.Fatalf("deploy: %s", errOut)
	}

	// Sam, signed in on another machine, cannot see it yet.
	sam, samOut, samErr := cliFor(t, kay.server)
	sam.run([]string{"login", "--dev", "sam@example.com"})
	samOut.Reset()
	sam.run([]string{"apps"})
	if strings.Contains(samOut.String(), "notes") {
		t.Fatalf("sam sees an unshared app:\n%s", samOut)
	}

	out.Reset()
	if code := kay.run([]string{"share", "notes", "Sam@Example.com"}); code != 0 || !strings.Contains(out.String(), "as viewer") {
		t.Fatalf("share: %d %s %s", code, out, errOut)
	}
	kay.run([]string{"share", "notes", "@example.com", "--role", "viewer"})
	out.Reset()
	kay.run([]string{"access", "notes"})
	for _, want := range []string{"owner    kay@example.com", "viewer   sam@example.com", "anyone @example.com"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("access list lacks %q:\n%s", want, out)
		}
	}

	samOut.Reset()
	sam.run([]string{"apps"})
	if !strings.Contains(samOut.String(), "notes") {
		t.Errorf("sam cannot see a shared app:\n%s", samOut)
	}
	samErr.Reset()
	if code := sam.run([]string{"share", "notes", "eve@example.com"}); code != 1 || !strings.Contains(samErr.String(), "share permission") {
		t.Errorf("viewer re-sharing: %d %s", code, samErr)
	}

	out.Reset()
	if code := kay.run([]string{"unshare", "notes", "sam@example.com"}); code != 0 {
		t.Fatalf("unshare: %s", errOut)
	}
	out.Reset()
	kay.run([]string{"access", "notes"})
	if strings.Contains(out.String(), "sam@example.com") {
		t.Errorf("still listed after unshare:\n%s", out)
	}
	errOut.Reset()
	if code := kay.run([]string{"unshare", "notes", "nobody@example.com"}); code != 1 || !strings.Contains(errOut.String(), "no access") {
		t.Errorf("unsharing someone without access: %d %s", code, errOut)
	}
}

func TestSignedOut(t *testing.T) {
	c, out, errOut := newCLI(t)
	c.run([]string{"whoami"})
	if strings.TrimSpace(out.String()) != "kay@example.com" {
		t.Fatalf("whoami: %q", out)
	}
	if code := c.run([]string{"logout"}); code != 0 {
		t.Fatal(errOut)
	}
	errOut.Reset()
	if code := c.run([]string{"apps"}); code != 1 || !strings.Contains(errOut.String(), "run: haven login") {
		t.Errorf("after logout: %d %s", code, errOut)
	}
	if st, err := os.Stat(c.credPath); err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("credentials file: %v %v", st, err)
	}
}

func TestEnvTokenOverrides(t *testing.T) {
	c, _, _ := newCLI(t)
	tok := c.token()
	other, out, _ := cliFor(t, c.server)
	other.envToken = tok
	other.run([]string{"whoami"})
	if strings.TrimSpace(out.String()) != "kay@example.com" {
		t.Fatalf("HAVEN_TOKEN not used: %q", out)
	}
}

func TestBrowserLogin(t *testing.T) {
	// Stand in for the browser and the login page: when the CLI opens the
	// sign-in URL, redirect to its loopback listener as the router would.
	c, out, errOut := cliFor(t, "http://unused")
	var opened string
	c.openBrowser = func(u string) error {
		opened = u
		go func() {
			parsed, _ := url.Parse(u)
			q := parsed.Query()
			back := fmt.Sprintf("http://127.0.0.1:%s/callback?%s", q.Get("port"),
				url.Values{"token": {"hvn_x"}, "email": {"kay@example.com"}, "state": {"wrong"}}.Encode())
			if resp, err := http.Get(back); err == nil { // a forged callback first
				resp.Body.Close()
			}
			back = fmt.Sprintf("http://127.0.0.1:%s/callback?%s", q.Get("port"),
				url.Values{"token": {"hvn_x"}, "email": {"kay@example.com"}, "state": {q.Get("state")}}.Encode())
			http.Get(back)
		}()
		return nil
	}
	c.loginURL = "http://login.localhost:8080"
	if code := c.run([]string{"login"}); code != 0 {
		t.Fatalf("login: %s", errOut)
	}
	if !strings.HasPrefix(opened, "http://login.localhost:8080/cli?") || !strings.Contains(out.String(), "Signed in as kay@example.com") {
		t.Fatalf("opened %q, out %q", opened, out)
	}
	if c.token() != "hvn_x" {
		t.Fatalf("saved token %q", c.token())
	}
}

func TestSanitize(t *testing.T) {
	cases := map[string]string{
		"\x1b[31mred\x1b[0m text":           "red text",
		"title\x1b]0;pwned\x07 done":        "title done",
		"link \x1b]8;;http://evil\x1b\\x":   "link x",
		"bell\x07 and nul\x00 and cr\rover": `bell\x07 and nul\x00 and cr\x0dover`,
		"tab\tok, unicode café ✓":           "tab\tok, unicode café ✓",
		"c1 control \u009b31m":              `c1 control \x9b31m`,
	}
	for in, want := range cases {
		if got := sanitize(in); got != want {
			t.Errorf("sanitize(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestScaleAndNodes(t *testing.T) {
	c, out, errOut := newCLI(t)
	dir := filepath.Join(t.TempDir(), "web")
	os.Mkdir(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "index.html"), []byte("x"), 0o644)
	if code := c.run([]string{"deploy", dir}); code != 0 {
		t.Fatalf("deploy: %s", errOut)
	}
	out.Reset()
	c.run([]string{"nodes"})
	if !strings.Contains(out.String(), "node-1") || !strings.Contains(out.String(), "up") {
		t.Errorf("nodes:\n%s", out)
	}
	out.Reset()
	if code := c.run([]string{"scale", "web", "3"}); code != 0 || !strings.Contains(out.String(), "3 copies") {
		t.Errorf("scale: %d %s %s", code, out, errOut)
	}
	errOut.Reset()
	if code := c.run([]string{"scale", "web", "many"}); code != 1 || !strings.Contains(errOut.String(), "not a number") {
		t.Errorf("bad scale: %d %s", code, errOut)
	}
}

func TestSleepAndWake(t *testing.T) {
	c, out, errOut := newCLI(t)
	dir := filepath.Join(t.TempDir(), "nap")
	os.Mkdir(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "index.html"), []byte("x"), 0o644)
	if code := c.run([]string{"deploy", dir}); code != 0 {
		t.Fatalf("deploy: %s", errOut)
	}
	out.Reset()
	if code := c.run([]string{"sleep", "nap"}); code != 0 || !strings.Contains(out.String(), "is asleep") {
		t.Fatalf("sleep: %d %s %s", code, out, errOut)
	}
	out.Reset()
	c.run([]string{"apps"})
	if !strings.Contains(out.String(), "asleep") {
		t.Errorf("apps:\n%s", out)
	}
	out.Reset()
	if code := c.run([]string{"sleep", "nap", "--after", "never"}); code != 0 || !strings.Contains(out.String(), "never") {
		t.Errorf("never: %s %s", out, errOut)
	}
	out.Reset()
	if code := c.run([]string{"wake", "nap"}); code != 0 || !strings.Contains(out.String(), "Waking nap") {
		t.Errorf("wake: %s %s", out, errOut)
	}
}

func TestEgressFromTheCLI(t *testing.T) {
	c, out, errOut := newCLI(t)
	dir := filepath.Join(t.TempDir(), "caller")
	os.Mkdir(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "index.html"), []byte("x"), 0o644)
	if code := c.run([]string{"deploy", dir}); code != 0 {
		t.Fatalf("deploy: %s", errOut)
	}
	out.Reset()
	if code := c.run([]string{"egress", "caller"}); code != 0 || !strings.Contains(out.String(), "makes no outgoing connections") {
		t.Fatalf("default: %d %s %s", code, out, errOut)
	}
	out.Reset()
	if code := c.run([]string{"egress", "caller", "--allow", "API.OpenAI.com, *.stripe.com"}); code != 0 ||
		!strings.Contains(out.String(), "api.openai.com") || !strings.Contains(out.String(), "*.stripe.com") {
		t.Fatalf("allow: %d %s %s", code, out, errOut)
	}
	errOut.Reset()
	for _, bad := range []string{"169.254.169.254", "localhost", "http://x.com"} {
		if code := c.run([]string{"egress", "caller", "--allow", bad}); code == 0 || !strings.Contains(errOut.String(), "not a host name") {
			t.Errorf("%s: accepted (%s)", bad, errOut)
		}
		errOut.Reset()
	}
	out.Reset()
	c.run([]string{"audit", "caller"})
	if !strings.Contains(out.String(), "egress.allow") {
		t.Errorf("not audited:\n%s", out)
	}
	out.Reset()
	if code := c.run([]string{"egress", "caller", "--off"}); code != 0 || !strings.Contains(out.String(), "makes no outgoing connections") {
		t.Fatalf("off: %d %s %s", code, out, errOut)
	}
}

func TestTokenCommand(t *testing.T) {
	c, out, errOut := newCLI(t)
	if code := c.run([]string{"token"}); code != 0 || !strings.HasPrefix(strings.TrimSpace(out.String()), "hvn_") {
		t.Fatalf("%d %q %s", code, out, errOut)
	}
	signedOut, _, errOut2 := cliFor(t, "http://127.0.0.1:1")
	if code := signedOut.run([]string{"token"}); code == 0 || !strings.Contains(errOut2.String(), "haven login") {
		t.Fatalf("signed out: %d %s", code, errOut2)
	}
}

func TestWhy(t *testing.T) {
	c, out, errOut := newCLI(t)
	ok := filepath.Join(t.TempDir(), "fine")
	os.Mkdir(ok, 0o755)
	os.WriteFile(filepath.Join(ok, "index.html"), []byte("x"), 0o644)
	if code := c.run([]string{"deploy", ok}); code != 0 {
		t.Fatalf("deploy: %s", errOut)
	}
	out.Reset()
	if code := c.run([]string{"why", "fine"}); code != 0 || !strings.Contains(out.String(), "no problems found") {
		t.Fatalf("healthy: %d %s %s", code, out, errOut)
	}
	// An app that crashes on start for want of a setting.
	bad := filepath.Join(t.TempDir(), "bot")
	os.Mkdir(bad, 0o755)
	os.WriteFile(filepath.Join(bad, "app.py"), []byte("import os\nprint('starting')\nkey = os.environ['OPENAI_API_KEY']\n"), 0o644)
	os.WriteFile(filepath.Join(bad, "Procfile"), []byte("web: python3 app.py\n"), 0o644)
	if code := c.run([]string{"deploy", bad}); code == 0 {
		t.Fatal("a crashing app deployed")
	}
	out.Reset()
	if code := c.run([]string{"why", "bot"}); code != 0 {
		t.Fatalf("why: %s", errOut)
	}
	for _, want := range []string{"needs the setting OPENAI_API_KEY", "seen: KeyError: 'OPENAI_API_KEY'", "haven secrets set bot OPENAI_API_KEY=..."} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("why lacks %q:\n%s", want, out)
		}
	}
}
