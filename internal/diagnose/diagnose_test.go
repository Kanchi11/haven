package diagnose

import (
	"strings"
	"testing"
)

func TestDiagnose(t *testing.T) {
	cases := []struct {
		name    string
		in      Input
		problem string // in the first finding's problem
		fix     string // in its fix
	}{
		{"stock nginx, read-only (seen on AWS)", Input{App: "web2", Kind: "image", Status: "failed",
			AppLog: []string{`! nginx: [emerg] mkdir() "/var/cache/nginx/client_temp" failed (30: Read-only file system)`}},
			"read-only folder (/var/cache/nginx/client_temp)", "--scratch /var/cache/nginx"},
		{"nginx wanting root", Input{App: "web2", Kind: "image", Status: "failed",
			AppLog: []string{`! nginx: [warn] the "user" directive makes sense only if the master process runs with super-user privileges, ignored`}},
			"run as root", "unprivileged"},
		{"missing Python package with another name", Input{App: "vision", Kind: "python", Status: "failed",
			AppLog: []string{"Traceback (most recent call last):", `  File "/app/app.py", line 3, in <module>`, "ModuleNotFoundError: No module named 'cv2'"}},
			`cannot import "cv2"`, "opencv-python"},
		{"fixed port", Input{App: "api", Kind: "python", Status: "failed",
			AppLog: []string{"haven: [n1] starting release r1 on port 41234", " * Running on http://127.0.0.1:5000", "haven: [n1] did not start: app did not answer"}},
			"port 5000, but Haven gave it port 41234", "PORT"},
		{"blocked lookup (seen in the egress test)", Input{App: "caller", Kind: "python", Status: "live", Restarts: 2,
			AppLog: []string{"EGRESS https://pypi.org/simple/ BLOCKED <urlopen error [Errno -3] Temporary failure in name resolution>"}},
			"blocked", "haven egress caller --allow"},
		{"refused by the allow list", Input{App: "caller", Kind: "python", Status: "live", Restarts: 1, Egress: []string{"pypi.org"},
			AppLog: []string{"haven: [n1] egress: refused example.com:443 (not on the allow list)"}},
			"blocked (example.com)", "--allow pypi.org,example.com"},
		{"missing secret", Input{App: "bot", Kind: "python", Status: "failed", AppLog: []string{"KeyError: 'OPENAI_API_KEY'"}},
			"OPENAI_API_KEY", "haven secrets set bot OPENAI_API_KEY=..."},
		{"out of memory", Input{App: "big", Kind: "node", Restarts: 3, AppLog: []string{"haven: [n1] stopped by the kernel: over its memory limit of 256 MB"}},
			"out of memory", "haven scale big 2"},
		{"node package", Input{App: "site", Kind: "node", Status: "failed", AppLog: []string{"Error: Cannot find module 'express'"}},
			`package "express"`, "npm install express"},
		{"nothing to build", Input{App: "x", Status: "failed", Error: "detect: cannot tell what kind of app this is (add index.html, ...)"},
			"could not tell", "requirements.txt"},
		{"syntax error", Input{App: "x", Kind: "python", Status: "failed", AppLog: []string{`  File "/app/app.py", line 12`, "    def f(:", "        ^", "SyntaxError: invalid syntax"}},
			"SyntaxError in /app/app.py line 12", "invalid syntax"},
		{"no room", Input{App: "x", Status: "live", Unschedulable: "no machine has 4096 MB free"}, "No machine has room", "Free memory"},
		{"unknown failure", Input{App: "x", Status: "failed", AppLog: []string{"something odd happened", "fatal: weird thing"}},
			"not for a reason Haven recognises", "haven logs x"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := Diagnose(c.in)
			if r.Healthy || len(r.Findings) == 0 {
				t.Fatalf("no finding: %+v", r)
			}
			f := r.Findings[0]
			if !strings.Contains(f.Problem, c.problem) || !strings.Contains(f.Fix, c.fix) {
				t.Fatalf("got %+v\nwant problem ~%q, fix ~%q", f, c.problem, c.fix)
			}
			if f.Evidence == "" && c.in.Unschedulable == "" && c.in.Error == "" {
				t.Errorf("no evidence line: %+v", f)
			}
		})
	}
}

func TestHealthyAppHasNoFindings(t *testing.T) {
	r := Diagnose(Input{App: "notes", Kind: "python", Status: "live",
		AppLog: []string{"haven: [n1] starting release r1 on port 41234", "INFO: Uvicorn running on http://127.0.0.1:41234", "GET / 200"}})
	if !r.Healthy || len(r.Findings) != 0 {
		t.Fatalf("%+v", r)
	}
	// A port line that matches the given port is not a problem even when failing.
	r = Diagnose(Input{App: "notes", Kind: "python", Status: "failed",
		AppLog: []string{"haven: [n1] starting release r1 on port 41234", "Running on http://127.0.0.1:41234", "KeyError: 'DB_URL'"}})
	if len(r.Findings) != 1 || !strings.Contains(r.Findings[0].Problem, "DB_URL") {
		t.Fatalf("%+v", r)
	}
}
