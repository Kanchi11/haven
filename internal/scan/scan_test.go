package scan

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func write(t *testing.T, dir string, files map[string]string) {
	for name, body := range files {
		p := filepath.Join(dir, name)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSecrets(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, map[string]string{
		"app.py":                  "import os\nKEY = 'AKIAIOSFODNN7EXAMPLE'\nok = os.environ['API_KEY']\n",
		"config/settings.js":      "const openai = 'sk-proj-" + strings.Repeat("a1B2", 10) + "';\n",
		"deploy/id_rsa":           "-----BEGIN OPENSSH PRIVATE KEY-----\nabc\n-----END OPENSSH PRIVATE KEY-----\n",
		"README.md":               "Set ANTHROPIC_API_KEY in your environment; never commit sk-ant- keys.\n",
		"node_modules/x/index.js": "ghp_" + strings.Repeat("A", 36),
		"logo.png":                "\x89PNG\x00AKIAIOSFODNN7EXAMPLE",
	})
	got := Secrets(dir)
	var where []string
	for _, f := range got {
		where = append(where, f.Where)
		if strings.Contains(f.String(), "IOSFODNN7EXAMPLE") || strings.Contains(f.String(), "a1B2a1B2a1B2") {
			t.Errorf("the finding repeats the secret: %s", f)
		}
	}
	want := "app.py:2 config/settings.js:1 deploy/id_rsa:1"
	if strings.Join(where, " ") != want {
		t.Fatalf("found %v, want %s", where, want)
	}
}

func TestPinned(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, map[string]string{
		"requirements.txt": "Flask==2.0.1\nrequests>=2.0\njinja2 == 3.0.0 ; python_version > '3'\n# comment\nuvicorn[standard]==0.20.0  # server\n-r other.txt\n",
		"package-lock.json": `{"packages": {"": {"version": "1.0.0"}, "node_modules/lodash": {"version": "4.17.15"},
			"node_modules/a/node_modules/@scope/b": {"version": "1.2.3"}, "node_modules/lodash2": {}}}`,
	})
	var got []string
	for _, p := range Pinned(dir) {
		got = append(got, p.Ecosystem+":"+p.Name+"@"+p.Version)
	}
	want := "PyPI:flask@2.0.1 PyPI:jinja2@3.0.0 PyPI:uvicorn@0.20.0 npm:@scope/b@1.2.3 npm:lodash@4.17.15"
	if strings.Join(got, " ") != want {
		t.Fatalf("got %v\nwant %s", got, want)
	}
}

// A stand-in for api.osv.dev's querybatch, answering in its format.
func TestVulnerable(t *testing.T) {
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Queries []struct {
				Package struct{ Name, Ecosystem string }
				Version string
			}
		}
		json.NewDecoder(r.Body).Decode(&req)
		var results []map[string]any
		for _, q := range req.Queries {
			asked = append(asked, q.Package.Ecosystem+":"+q.Package.Name+"@"+q.Version)
			if q.Package.Name == "flask" {
				results = append(results, map[string]any{"vulns": []map[string]string{{"id": "PYSEC-2023-62"}, {"id": "GHSA-m2qf-hxjv-5gpq"}}})
			} else {
				results = append(results, map[string]any{})
			}
		}
		json.NewEncoder(w).Encode(map[string]any{"results": results})
	}))
	defer srv.Close()
	o := &OSV{URL: srv.URL}
	found, err := o.Vulnerable(context.Background(), []Package{{"PyPI", "flask", "2.0.1"}, {"npm", "left-pad", "1.3.0"}})
	if err != nil || len(found) != 1 || !strings.Contains(found[0].String(), "PyPI flask@2.0.1: 2 known vulnerabilities (GHSA-m2qf-hxjv-5gpq, PYSEC-2023-62)") {
		t.Fatalf("%v %v", found, err)
	}
	if len(asked) != 2 {
		t.Fatalf("asked %v", asked)
	}
	srv.Close()
	if _, err := o.Vulnerable(context.Background(), []Package{{"PyPI", "flask", "2.0.1"}}); err == nil {
		t.Fatal("an unreachable database was not reported")
	}
}
