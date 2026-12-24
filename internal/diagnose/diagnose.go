// Package diagnose explains why a deploy failed or an app keeps crashing,
// from its build log and its own output, and says what to change.
//
// It knows the common causes (a missing dependency, an app listening on
// the wrong port, a write to a read-only folder, a blocked outgoing
// connection, a missing secret, running out of memory) and states each
// finding with the log line that shows it, so a person or a coding agent
// can check it before acting. It does not change anything itself: Haven
// keeps its hands off people's code, and an agent (through `haven mcp`)
// applies the fix with its own judgment.
package diagnose

import (
	"fmt"
	"regexp"
	"strings"
)

// Input is what Haven knows about an app's latest release.
type Input struct {
	App           string
	Kind          string   // detect.Kind: static, python, node, image
	Status        string   // the latest release's status: building, starting, live, failed
	Error         string   // the latest release's error, if it failed
	BuildLog      string   // the latest release's build log
	AppLog        []string // recent lines the app wrote, and Haven's lines about it
	Restarts      int
	Unschedulable string
	Scratch       []string // an image app's scratch folders
	Egress        []string // hosts the app may reach
}

// Finding is one diagnosed problem.
type Finding struct {
	Problem  string `json:"problem"`
	Evidence string `json:"evidence,omitempty"` // the log line that shows it
	Fix      string `json:"fix"`
}

// Report is the diagnosis.
type Report struct {
	Healthy  bool      `json:"healthy"`
	Summary  string    `json:"summary"`
	Findings []Finding `json:"findings"`
}

type rule struct {
	re  *regexp.Regexp
	fn  func(in Input, m []string) Finding
	key string // findings with the same key are reported once
}

// Python import names whose package on PyPI has another name.
var pypiNames = map[string]string{
	"cv2": "opencv-python", "PIL": "pillow", "yaml": "pyyaml", "sklearn": "scikit-learn", "bs4": "beautifulsoup4",
	"dotenv": "python-dotenv", "jwt": "pyjwt", "dateutil": "python-dateutil", "magic": "python-magic", "Crypto": "pycryptodome",
	"attr": "attrs", "google.protobuf": "protobuf", "psycopg2": "psycopg2-binary", "OpenSSL": "pyopenssl",
}

func hostOf(s string) string {
	s = strings.Trim(s, `'"()[]<>,.`)
	if i := strings.Index(s, "://"); i >= 0 {
		s = s[i+3:]
	}
	s, _, _ = strings.Cut(s, "/")
	host, _, _ := strings.Cut(s, ":")
	return host
}

var rules = []rule{
	{key: "detect", re: regexp.MustCompile(`cannot tell what kind of app this is`), fn: func(in Input, m []string) Finding {
		return Finding{Problem: "Haven could not tell how to build this folder",
			Fix: "Add one of: index.html (a static site), requirements.txt with app.py or main.py (Python), package.json with a start script (Node), or a Procfile with a `web:` line, then deploy again."}
	}},
	{key: "pymod", re: regexp.MustCompile(`ModuleNotFoundError: No module named '([A-Za-z0-9_.]+)'`), fn: func(in Input, m []string) Finding {
		mod := m[1]
		top, _, _ := strings.Cut(mod, ".")
		pkg := pypiNames[mod]
		if pkg == "" {
			pkg = pypiNames[top]
		}
		if pkg == "" {
			pkg = top
		}
		return Finding{Problem: fmt.Sprintf("Python cannot import %q", mod),
			Fix: fmt.Sprintf("Add %s to requirements.txt (pin a version, e.g. %s==<version>) and deploy again.", pkg, pkg)}
	}},
	{key: "pipver", re: regexp.MustCompile(`(?:No matching distribution found for|Could not find a version that satisfies the requirement) ([A-Za-z0-9_.\-\[\]=<>!~]+)`), fn: func(in Input, m []string) Finding {
		return Finding{Problem: fmt.Sprintf("pip cannot install %s", m[1]),
			Fix: "Check the name and version in requirements.txt: the version may not exist, or may not support this Python or this machine (linux/arm64). Loosen or change the pin."}
	}},
	{key: "nodemod", re: regexp.MustCompile(`Cannot find module '([^']+)'`), fn: func(in Input, m []string) Finding {
		mod := m[1]
		if strings.HasPrefix(mod, ".") || strings.HasPrefix(mod, "/") {
			return Finding{Problem: fmt.Sprintf("Node cannot find the file %q", mod),
				Fix: "The path is wrong, or the file was not uploaded (check .gitignore-like exclusions and the build step that should create it)."}
		}
		pkg := mod
		if !strings.HasPrefix(pkg, "@") {
			pkg, _, _ = strings.Cut(pkg, "/")
		}
		return Finding{Problem: fmt.Sprintf("Node cannot find the package %q", mod),
			Fix: fmt.Sprintf("Add %s to \"dependencies\" in package.json (npm install %s, which also updates package-lock.json) and deploy again.", pkg, pkg)}
	}},
	{key: "npmstart", re: regexp.MustCompile(`Missing script: "?start"?`), fn: func(in Input, m []string) Finding {
		return Finding{Problem: "package.json has no start script",
			Fix: `Add "scripts": {"start": "node server.js"} (with your entry file) to package.json.`}
	}},
	{key: "port", re: regexp.MustCompile(`(?i)(?:running on|listening on|listening at|serving on|started server on)\s+(?:https?://)?(?:[0-9.]+|localhost|\[::\]|0\.0\.0\.0)?:?([0-9]{2,5})\b`), fn: func(in Input, m []string) Finding {
		return Finding{}
	}},
	{key: "inuse", re: regexp.MustCompile(`(?i)address already in use`), fn: func(in Input, m []string) Finding {
		return Finding{Problem: "The app tried to listen on a port that is taken",
			Fix: "Listen on the port in the PORT environment variable, not a fixed one: Haven gives each copy its own port."}
	}},
	{key: "rofs", re: regexp.MustCompile(`(?:Read-only file system|EROFS)`), fn: func(in Input, m []string) Finding {
		path := ""
		if p := regexp.MustCompile(`"(/[^"]+)"|'(/[^']+)'|\s(/[A-Za-z0-9_./-]+)`).FindStringSubmatch(m[0]); p != nil {
			path = p[1] + p[2] + p[3]
		}
		if in.Kind == "image" {
			dir := path
			if dir != "" {
				dir = parentWithin(dir)
			}
			fix := "Images run read-only except /tmp and /data. Name the folder the image writes in with --scratch (an empty writable folder on every start)"
			if dir != "" {
				fix += fmt.Sprintf(": haven deploy --image <same image> --name %s --scratch %s", in.App, strings.Join(append(append([]string{}, in.Scratch...), dir), ","))
			}
			return Finding{Problem: "The image writes to a read-only folder" + suffix(path), Fix: fix + ". Or use an image made to run unprivileged."}
		}
		return Finding{Problem: "The app writes outside its own folders" + suffix(path),
			Fix: "Write files to the folder in HAVEN_DATA_DIR (kept across deploys) or to /tmp (temporary). Everything else is read-only."}
	}},
	{key: "perm", re: regexp.MustCompile(`(?:Permission denied|EACCES|Operation not permitted)`), fn: func(in Input, m []string) Finding {
		line := strings.ToLower(m[0])
		if strings.Contains(line, "chown") || strings.Contains(line, "setuid") || strings.Contains(line, "setgid") || strings.Contains(line, "must be run as root") || strings.Contains(line, "user directive") {
			return Finding{Problem: "The app expects to run as root",
				Fix: "Haven runs every app as an ordinary user, on purpose. Use an image or start command that does not need root (many images have an -unprivileged or -nonroot variant)."}
		}
		return Finding{Problem: "The app was refused access to a file or folder",
			Fix: "Apps may write only in HAVEN_DATA_DIR and /tmp (images: /data, /tmp and their --scratch folders). Move the file there, or for an image add --scratch for its folder."}
	}},
	{key: "egress", re: regexp.MustCompile(`(?i)(?:Temporary failure in name resolution|Name or service not known|getaddrinfo (?:ENOTFOUND|EAI_AGAIN)|Network is unreachable|not on the allow list|Tunnel connection failed: 403|nodename nor servname)`), fn: func(in Input, m []string) Finding {
		host := ""
		if h := regexp.MustCompile(`(?i)(?:ENOTFOUND|EAI_AGAIN|refused|connect to|resolve|https?://)\s*([a-z0-9.-]+\.[a-z]{2,})`).FindStringSubmatch(m[0]); h != nil {
			host = hostOf(h[1])
		}
		if r := regexp.MustCompile(`egress: refused ([a-z0-9.-]+\.[a-z]{2,})`).FindStringSubmatch(m[0]); r != nil {
			host = r[1]
		}
		fix := "Apps can open no outgoing connections unless allowed. Allow the host it needs"
		hosts := append([]string{}, in.Egress...)
		if host != "" {
			hosts = append(hosts, host)
		}
		if len(hosts) > 0 {
			fix += fmt.Sprintf(": haven egress %s --allow %s", in.App, strings.Join(hosts, ","))
		} else {
			fix += fmt.Sprintf(": haven egress %s --allow <host>", in.App)
		}
		return Finding{Problem: "The app tried to reach another service and was blocked" + suffix(host), Fix: fix + ". It then reaches it over HTTPS through HTTPS_PROXY."}
	}},
	{key: "plainhttp", re: regexp.MustCompile(`only HTTPS goes out|HTTP Error 405: Method Not Allowed`), fn: func(in Input, m []string) Finding {
		return Finding{Problem: "The app called a service over plain http://",
			Fix: "Use the service's https:// address: outgoing connections are HTTPS only."}
	}},
	{key: "envkey", re: regexp.MustCompile(`KeyError: '([A-Z][A-Z0-9_]+)'|environment variable ([A-Z][A-Z0-9_]+) (?:is not set|is required|is missing)|Missing (?:env(?:ironment)? var(?:iable)?|required env) ([A-Z][A-Z0-9_]+)`), fn: func(in Input, m []string) Finding {
		name := m[1] + m[2] + m[3]
		return Finding{Problem: fmt.Sprintf("The app needs the setting %s, which is not set", name),
			Fix: fmt.Sprintf("Set it as a secret (stored encrypted, given to the app as an environment variable): haven secrets set %s %s=...", in.App, name)}
	}},
	{key: "oom", re: regexp.MustCompile(`over its memory limit|MemoryError|JavaScript heap out of memory|Killed$`), fn: func(in Input, m []string) Finding {
		return Finding{Problem: "The app ran out of memory",
			Fix: "Each copy has a memory limit (256 MB by default). Use less memory (stream large files, load less at once), or run more copies to share the load: haven scale " + in.App + " 2."}
	}},
	{key: "syntax", re: regexp.MustCompile(`File "([^"]+)", line ([0-9]+)[\s\S]{0,200}?(SyntaxError|IndentationError): (.+)`), fn: func(in Input, m []string) Finding {
		return Finding{Problem: fmt.Sprintf("Python %s in %s line %s", m[3], m[1], m[2]), Fix: "Fix the code there: " + m[4] + "."}
	}},
	{key: "root", re: regexp.MustCompile(`"user" directive makes sense only if the master process runs with super-user privileges`), fn: func(in Input, m []string) Finding {
		return Finding{}
	}},
}

func suffix(s string) string {
	if s == "" {
		return ""
	}
	return " (" + s + ")"
}

// parentWithin returns the folder to make writable for a failed write to
// path: the path's own folder when the error named a file inside one.
func parentWithin(p string) string {
	if strings.HasSuffix(p, "/") || !strings.Contains(p[1:], "/") {
		return strings.TrimSuffix(p, "/")
	}
	base := p[strings.LastIndex(p, "/")+1:]
	if strings.Contains(base, ".") || strings.HasSuffix(base, "_temp") || strings.HasSuffix(base, "_tmp") {
		return p[:strings.LastIndex(p, "/")]
	}
	return p
}

// Diagnose returns what is wrong with an app, if anything.
func Diagnose(in Input) Report {
	var r Report
	seen := map[string]bool{}
	add := func(key string, f Finding) {
		if f.Problem == "" || seen[key] {
			return
		}
		seen[key] = true
		r.Findings = append(r.Findings, f)
	}
	if in.Unschedulable != "" {
		add("sched", Finding{Problem: "No machine has room for a copy", Evidence: in.Unschedulable,
			Fix: "Free memory on the machines (scale down or delete unused apps), or add a machine."})
	}
	failing := in.Status == "failed" || in.Restarts > 0 || in.Unschedulable != ""
	text := in.BuildLog + "\n" + in.Error + "\n" + strings.Join(in.AppLog, "\n")
	lines := strings.Split(text, "\n")
	// A port the app announced, versus the one Haven gave it.
	givenPort := ""
	for _, l := range lines {
		if m := regexp.MustCompile(`starting release \S+ on port ([0-9]+)`).FindStringSubmatch(l); m != nil {
			givenPort = m[1]
		}
	}
	for _, rl := range rules {
		if rl.key == "syntax" {
			if m := rl.re.FindStringSubmatch(text); m != nil {
				add(rl.key, withEvidence(rl.fn(in, m), m[0]))
			}
			continue
		}
		for _, l := range lines {
			m := rl.re.FindStringSubmatch(l)
			if m == nil {
				continue
			}
			switch rl.key {
			case "port":
				if failing && givenPort != "" && m[1] != givenPort && in.Kind != "image" {
					add("port", Finding{Problem: fmt.Sprintf("The app listens on port %s, but Haven gave it port %s", m[1], givenPort), Evidence: strings.TrimSpace(l),
						Fix: "Read the port from the PORT environment variable (e.g. port = int(os.environ['PORT']), or process.env.PORT) instead of a fixed number."})
				}
				continue
			case "root":
				add("perm", Finding{Problem: "The app expects to run as root", Evidence: strings.TrimSpace(l),
					Fix: "Haven runs every app as an ordinary user, on purpose. Use an image or start command that does not need root (many images have an -unprivileged or -nonroot variant)."})
				continue
			}
			m[0] = l // rules read the whole line (a path, a host)
			add(rl.key, withEvidence(rl.fn(in, m), l))
			break
		}
	}
	if failing && strings.Contains(text, "exited before answering") && !seen["port"] && len(r.Findings) == 0 {
		add("exit", Finding{Problem: "The app stopped before it answered any request", Evidence: lastErrorLine(lines),
			Fix: fmt.Sprintf("Its own error is in its output: haven logs %s -n 50. It must keep running and answer HTTP on the port in PORT.", in.App)})
	}
	if failing && strings.Contains(text, "did not answer") && !seen["port"] && len(r.Findings) == 0 {
		add("slow", Finding{Problem: "The app did not answer HTTP in time",
			Fix: "Make sure it listens on 127.0.0.1 or 0.0.0.0 at the port in PORT, and starts within a minute (move slow work out of start-up)."})
	}
	switch {
	case len(r.Findings) > 0:
		r.Summary = r.Findings[0].Problem
		if len(r.Findings) > 1 {
			r.Summary += fmt.Sprintf(" (and %d more)", len(r.Findings)-1)
		}
	case failing:
		r.Summary = "It is failing, but not for a reason Haven recognises"
		r.Findings = append(r.Findings, Finding{Problem: r.Summary, Evidence: lastErrorLine(lines),
			Fix: fmt.Sprintf("Read the build log and the app's output: haven logs %s -n 100.", in.App)})
	default:
		r.Healthy, r.Summary = true, "No problems found"
	}
	return r
}

func withEvidence(f Finding, line string) Finding {
	if f.Evidence == "" {
		f.Evidence = strings.TrimSpace(line)
		if len(f.Evidence) > 300 {
			f.Evidence = f.Evidence[:300] + "…"
		}
	}
	return f
}

var errorish = regexp.MustCompile(`(?i)error|exception|fatal|panic|traceback|failed|emerg`)

func lastErrorLine(lines []string) string {
	for i := len(lines) - 1; i >= 0; i-- {
		if l := strings.TrimSpace(lines[i]); l != "" && errorish.MatchString(l) && !strings.HasPrefix(l, "haven:") {
			if len(l) > 300 {
				l = l[:300] + "…"
			}
			return l
		}
	}
	return ""
}
