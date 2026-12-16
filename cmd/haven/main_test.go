package main

import (
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Kanchi11/haven/internal/controlplane"
)

func newCLI(t *testing.T) (*cli, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	cp, err := controlplane.New(controlplane.Config{DataDir: t.TempDir(), Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	api := httptest.NewServer(cp.Handler())
	t.Cleanup(func() { api.Close(); cp.Close() })
	var out, errOut bytes.Buffer
	return &cli{out: &out, err: &errOut, server: api.URL, http: http.DefaultClient, poll: 50 * time.Millisecond}, &out, &errOut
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
		"share not yet": {[]string{"share"}, 1},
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
	if code := c.run([]string{"logs", "my-site"}); code != 1 || !strings.Contains(errOut.String(), "not found") {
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
	var out, errOut bytes.Buffer
	c := &cli{out: &out, err: &errOut, server: "http://127.0.0.1:1", http: http.DefaultClient}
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
