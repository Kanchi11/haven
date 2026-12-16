package detect

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// app writes files into a fresh folder and returns it.
func app(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestDetect(t *testing.T) {
	cases := []struct {
		name      string
		files     map[string]string
		kind      Kind
		start     string // substring the start command must contain ("" = no start command)
		buildHas  string // substring of the joined build steps
		wantError string
	}{
		{
			name:  "static site",
			files: map[string]string{"index.html": "<h1>hi</h1>", "style.css": ""},
			kind:  Static,
		},
		{
			name:     "flask with flask's server",
			files:    map[string]string{"app.py": "from flask import Flask\napp = Flask(__name__)\n", "requirements.txt": "Flask==3.0.3\n"},
			kind:     Python,
			start:    "-m flask --app 'app:app' run --host 127.0.0.1 --port \"$PORT\"",
			buildHas: "pip install --disable-pip-version-check -r requirements.txt",
		},
		{
			name:  "flask with gunicorn and another variable name",
			files: map[string]string{"main.py": "import flask\nserver = flask.Flask(__name__)\n", "requirements.txt": "flask\ngunicorn>=22 # prod\n"},
			kind:  Python,
			start: "-m gunicorn --bind 127.0.0.1:\"$PORT\" 'main:server'",
		},
		{
			name:  "flask app factory",
			files: map[string]string{"wsgi.py": "from flask import Flask\ndef create_app():\n    return Flask(__name__)\n", "requirements.txt": "flask\n"},
			kind:  Python,
			start: "--app 'wsgi:create_app()'",
		},
		{
			name:  "fastapi",
			files: map[string]string{"api.py": "from fastapi import FastAPI\napi = FastAPI()\n", "requirements.txt": "fastapi\nuvicorn[standard]==0.30\n"},
			kind:  Python,
			start: "-m uvicorn 'api:api' --host 127.0.0.1",
		},
		{
			name:      "fastapi without uvicorn",
			files:     map[string]string{"app.py": "from fastapi import FastAPI\napp = FastAPI()\n", "requirements.txt": "fastapi\n"},
			wantError: "uvicorn is not in requirements.txt",
		},
		{
			name:  "procfile wins",
			files: map[string]string{"app.py": "from flask import Flask\napp = Flask(__name__)\n", "requirements.txt": "flask\n", "Procfile": "worker: celery\nweb: .venv/bin/python app.py\n"},
			kind:  Python,
			start: ".venv/bin/python app.py",
		},
		{
			name:      "python script with no web app",
			files:     map[string]string{"script.py": "print('hi')\n"},
			wantError: "no Flask or FastAPI app object",
		},
		{
			name:     "node with lock file and build",
			files:    map[string]string{"package.json": `{"scripts":{"build":"vite build","start":"node dist/server.js"}}`, "package-lock.json": "{}"},
			kind:     Node,
			start:    "npm start",
			buildHas: "npm ci npm run build",
		},
		{
			name:     "node main file, no lock",
			files:    map[string]string{"package.json": `{"main":"srv.js"}`, "srv.js": ""},
			kind:     Node,
			start:    "node 'srv.js'",
			buildHas: "npm install",
		},
		{
			name:      "node with nothing to start",
			files:     map[string]string{"package.json": `{}`},
			wantError: "no start script",
		},
		{
			name:      "broken package.json",
			files:     map[string]string{"package.json": `{`},
			wantError: "not valid JSON",
		},
		{
			name:      "empty folder",
			files:     map[string]string{},
			wantError: ErrUnknown.Error(),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, err := Detect(app(t, tc.files))
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("error = %v, want it to contain %q", err, tc.wantError)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if p.Kind != tc.kind {
				t.Errorf("kind = %q, want %q", p.Kind, tc.kind)
			}
			if tc.start == "" && p.Start != "" {
				t.Errorf("start = %q, want none", p.Start)
			}
			if !strings.Contains(p.Start, tc.start) {
				t.Errorf("start = %q, want it to contain %q", p.Start, tc.start)
			}
			var steps []string
			for _, s := range p.Build {
				steps = append(steps, strings.Join(s, " "))
			}
			if joined := strings.Join(steps, " "); !strings.Contains(joined, tc.buildHas) {
				t.Errorf("build = %q, want it to contain %q", joined, tc.buildHas)
			}
			if p.Reason == "" {
				t.Error("no reason given")
			}
		})
	}
}

func TestUnknownIsSentinel(t *testing.T) {
	if _, err := Detect(t.TempDir()); !errors.Is(err, ErrUnknown) {
		t.Fatalf("got %v, want ErrUnknown", err)
	}
}

func TestShellQuote(t *testing.T) {
	if got := shellQuote("it's"); got != `'it'\''s'` {
		t.Fatalf("got %s", got)
	}
}
