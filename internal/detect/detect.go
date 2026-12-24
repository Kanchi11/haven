// Package detect looks at an app's source folder and decides how to install
// and start it, the way Heroku and Cloud Native buildpacks do: a fixed list of
// rules, checked in order, each keyed on files the app already has. The user
// never writes a config file; a Procfile is the escape hatch when the
// guess is wrong.
package detect

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// Kind is the family of app.
type Kind string

const (
	Static Kind = "static"
	Python Kind = "python"
	Node   Kind = "node"
	Image  Kind = "image" // a container image, run as it is
)

// ImageFile marks an upload that deploys a container image instead of code:
// {"image": "nginx:1.27"}. haven deploy --image writes it.
const ImageFile = "haven-image.json"

// Plan says how to build and start an app. Commands run in the app's folder.
// Start is a shell command; the platform sets PORT and the app must listen on
// 127.0.0.1:$PORT (or 0.0.0.0).
type Plan struct {
	Kind  Kind       `json:"kind"`
	Build [][]string `json:"build,omitempty"` // argv lists, run in order
	Start string     `json:"start,omitempty"` // empty for static sites
	Image string     `json:"image,omitempty"` // for Kind Image: the reference, pinned to a digest on deploy
	// Scratch: for Kind Image, folders of the image that get an empty,
	// private, memory-backed folder on every start (the rest stays read-only).
	Scratch []string `json:"scratch,omitempty"`
	Reason  string   `json:"reason"` // why this plan, for the deploy log
}

// ErrUnknown means no rule matched.
var ErrUnknown = errors.New("detect: cannot tell what kind of app this is " +
	"(add index.html, requirements.txt, package.json, or a Procfile with a web: line)")

// Detect returns the plan for the app in dir.
func Detect(dir string) (Plan, error) {
	procfileWeb, err := readProcfileWeb(dir)
	if err != nil {
		return Plan{}, err
	}
	switch {
	case exists(dir, ImageFile):
		return image(dir)
	case exists(dir, "package.json"):
		return node(dir, procfileWeb)
	case exists(dir, "requirements.txt") || exists(dir, "pyproject.toml") || len(glob(dir, "*.py")) > 0:
		return python(dir, procfileWeb)
	case procfileWeb != "":
		return Plan{Kind: Static, Start: procfileWeb, Reason: "Procfile web: line"}, nil
	case exists(dir, "index.html"):
		return Plan{Kind: Static, Reason: "index.html found; served as a static site"}, nil
	}
	return Plan{}, ErrUnknown
}

func node(dir, procfileWeb string) (Plan, error) {
	var pkg struct {
		Main    string            `json:"main"`
		Scripts map[string]string `json:"scripts"`
	}
	raw, err := os.ReadFile(filepath.Join(dir, "package.json"))
	if err != nil {
		return Plan{}, err
	}
	if err := json.Unmarshal(raw, &pkg); err != nil {
		return Plan{}, fmt.Errorf("detect: package.json is not valid JSON: %w", err)
	}
	p := Plan{Kind: Node}
	if exists(dir, "package-lock.json") {
		p.Build = append(p.Build, []string{"npm", "ci"}) // exact versions from the lock file
	} else {
		p.Build = append(p.Build, []string{"npm", "install"})
	}
	if pkg.Scripts["build"] != "" {
		p.Build = append(p.Build, []string{"npm", "run", "build"})
	}
	switch {
	case procfileWeb != "":
		p.Start, p.Reason = procfileWeb, "package.json; start from Procfile web: line"
	case pkg.Scripts["start"] != "":
		p.Start, p.Reason = "npm start", "package.json with a start script"
	case pkg.Main != "" && exists(dir, pkg.Main):
		p.Start, p.Reason = "node "+shellQuote(pkg.Main), "package.json main file"
	case exists(dir, "server.js"):
		p.Start, p.Reason = "node server.js", "package.json and server.js"
	case exists(dir, "index.js"):
		p.Start, p.Reason = "node index.js", "package.json and index.js"
	default:
		return Plan{}, errors.New("detect: Node app has no start script, main file, server.js or index.js")
	}
	return p, nil
}

var (
	flaskApp   = regexp.MustCompile(`(?m)^(\w+)\s*=\s*(?:flask\.)?Flask\(`)
	fastAPIApp = regexp.MustCompile(`(?m)^(\w+)\s*=\s*(?:fastapi\.)?FastAPI\(`)
	flaskMain  = regexp.MustCompile(`(?m)^def (create_app)\(`)
)

// candidates are checked in this order for the app object.
var pyEntrypoints = []string{"app.py", "main.py", "wsgi.py", "server.py", "application.py"}

func python(dir, procfileWeb string) (Plan, error) {
	p := Plan{Kind: Python, Build: [][]string{{"python3", "-m", "venv", ".venv"}}}
	reqs := map[string]bool{}
	if exists(dir, "requirements.txt") {
		p.Build = append(p.Build, []string{".venv/bin/pip", "install", "--disable-pip-version-check", "-r", "requirements.txt"})
		var err error
		if reqs, err = requirementNames(filepath.Join(dir, "requirements.txt")); err != nil {
			return Plan{}, err
		}
	} else if exists(dir, "pyproject.toml") {
		p.Build = append(p.Build, []string{".venv/bin/pip", "install", "--disable-pip-version-check", "."})
	}
	if procfileWeb != "" {
		p.Start, p.Reason = procfileWeb, "Python; start from Procfile web: line"
		return p, nil
	}
	files := append([]string{}, pyEntrypoints...)
	for _, f := range glob(dir, "*.py") {
		if !contains(files, f) {
			files = append(files, f)
		}
	}
	for _, f := range files {
		if !exists(dir, f) {
			continue
		}
		src, err := os.ReadFile(filepath.Join(dir, f))
		if err != nil {
			return Plan{}, err
		}
		module := strings.TrimSuffix(f, ".py")
		if m := fastAPIApp.FindSubmatch(src); m != nil {
			if !reqs["uvicorn"] {
				return Plan{}, errors.New("detect: FastAPI app found but uvicorn is not in requirements.txt")
			}
			p.Start = fmt.Sprintf(".venv/bin/python -m uvicorn %s --host 127.0.0.1 --port \"$PORT\"", shellQuote(module+":"+string(m[1])))
			p.Reason = fmt.Sprintf("FastAPI app %q in %s, served by uvicorn", m[1], f)
			return p, nil
		}
		m := flaskApp.FindSubmatch(src)
		if m == nil {
			m = flaskMain.FindSubmatch(src)
		}
		if m != nil {
			target := fmt.Sprintf("%s:%s", module, m[1])
			if string(m[1]) == "create_app" {
				target += "()"
			}
			if reqs["gunicorn"] {
				p.Start = fmt.Sprintf(".venv/bin/python -m gunicorn --bind 127.0.0.1:\"$PORT\" %s", shellQuote(target))
				p.Reason = fmt.Sprintf("Flask app %q in %s, served by gunicorn", m[1], f)
			} else {
				p.Start = fmt.Sprintf(".venv/bin/python -m flask --app %s run --host 127.0.0.1 --port \"$PORT\"", shellQuote(target))
				p.Reason = fmt.Sprintf("Flask app %q in %s, Flask's own server (add gunicorn to requirements.txt for production)", m[1], f)
			}
			return p, nil
		}
	}
	return Plan{}, errors.New("detect: Python app, but no Flask or FastAPI app object found; add a Procfile with a web: line")
}

// readProcfileWeb returns the command on the Procfile's "web:" line, if any.
func readProcfileWeb(dir string) (string, error) {
	f, err := os.Open(filepath.Join(dir, "Procfile"))
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	defer f.Close()
	s := bufio.NewScanner(f)
	for s.Scan() {
		name, cmd, ok := strings.Cut(s.Text(), ":")
		if ok && strings.TrimSpace(name) == "web" {
			if c := strings.TrimSpace(cmd); c != "" {
				return c, nil
			}
		}
	}
	return "", s.Err()
}

// requirementNames returns the lowercased package names in a requirements file,
// ignoring versions, extras, markers, comments and options.
func requirementNames(path string) (map[string]bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	names := map[string]bool{}
	s := bufio.NewScanner(f)
	for s.Scan() {
		line := strings.TrimSpace(s.Text())
		if i := strings.Index(line, "#"); i >= 0 {
			line = strings.TrimSpace(line[:i])
		}
		if line == "" || strings.HasPrefix(line, "-") {
			continue
		}
		end := strings.IndexAny(line, "<>=!~[;@ ")
		if end >= 0 {
			line = line[:end]
		}
		names[strings.ReplaceAll(strings.ToLower(line), "_", "-")] = true
	}
	return names, s.Err()
}

func exists(dir, name string) bool {
	st, err := os.Stat(filepath.Join(dir, name))
	return err == nil && st.Mode().IsRegular()
}

func glob(dir, pattern string) []string {
	matches, _ := filepath.Glob(filepath.Join(dir, pattern))
	out := make([]string, 0, len(matches))
	for _, m := range matches {
		out = append(out, filepath.Base(m))
	}
	sort.Strings(out)
	return out
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// shellQuote wraps s in single quotes for sh.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func image(dir string) (Plan, error) {
	b, err := os.ReadFile(filepath.Join(dir, ImageFile))
	if err != nil {
		return Plan{}, err
	}
	var spec struct {
		Image   string   `json:"image"`
		Scratch []string `json:"scratch"`
	}
	if err := json.Unmarshal(b, &spec); err != nil || spec.Image == "" {
		return Plan{}, fmt.Errorf("detect: %s must be {\"image\": \"name:tag\"}", ImageFile)
	}
	if err := CheckScratch(spec.Scratch); err != nil {
		return Plan{}, err
	}
	reason := "container image " + spec.Image
	if len(spec.Scratch) > 0 {
		reason += "; scratch folders " + strings.Join(spec.Scratch, ", ")
	}
	return Plan{Kind: Image, Image: spec.Image, Scratch: spec.Scratch, Reason: reason}, nil
}

// MaxScratch is the most scratch folders an image app may ask for.
const MaxScratch = 8

// CheckScratch accepts absolute, clean folder paths that are not the root,
// not where Haven mounts its own folders, and not listed twice.
func CheckScratch(paths []string) error {
	if len(paths) > MaxScratch {
		return fmt.Errorf("detect: at most %d scratch folders", MaxScratch)
	}
	seen := map[string]bool{}
	for _, p := range paths {
		if !strings.HasPrefix(p, "/") || path.Clean(p) != p || p == "/" || strings.ContainsAny(p, "\x00,") {
			return fmt.Errorf("detect: scratch folder %q must be a clean absolute path like /var/cache/nginx", p)
		}
		for _, own := range []string{"/proc", "/dev", "/sys", "/tmp", "/data"} {
			if p == own || strings.HasPrefix(p, own+"/") {
				return fmt.Errorf("detect: scratch folder %q: %s is Haven's own (/tmp and /data are already writable)", p, own)
			}
		}
		if seen[p] {
			return fmt.Errorf("detect: scratch folder %q listed twice", p)
		}
		seen[p] = true
	}
	return nil
}
