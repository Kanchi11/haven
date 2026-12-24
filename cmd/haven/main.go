// Command haven is the CLI people and coding agents use to deploy and share
// apps. It talks to the control plane (havend) over HTTP; set HAVEN_SERVER to
// point it somewhere other than http://127.0.0.1:8090.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"github.com/Kanchi11/haven/internal/detect"
	"github.com/Kanchi11/haven/internal/endpoints"
	"github.com/Kanchi11/haven/internal/oci"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Kanchi11/haven/internal/archive"
	"github.com/Kanchi11/haven/internal/controlplane"
	"github.com/Kanchi11/haven/internal/store"
	"github.com/Kanchi11/haven/internal/version"
)

const usage = `haven deploys small apps and shares them with your team.

Usage:
  haven login [--dev EMAIL]             sign in (opens your browser)
  haven logout                          sign out of this machine
  haven whoami                          who you are signed in as
  haven token                           print your API token, for scripts:
                                        curl -H "Authorization: Bearer $(haven token)" https://APP.<domain>
  haven deploy [folder] [--name NAME]   deploy an app (default: this folder)
  haven deploy --image REF --name APP [--scratch /var/cache/x,/run]
                                        deploy a container image; --scratch gives folders
                                        of it an empty writable folder on every start
  haven apps                            list the apps you can see
  haven share APP WHO [--role ROLE]     give access; ROLE is viewer (default), editor or owner
  haven unshare APP WHO                 take access away
  haven access APP                      who has access
  haven why APP                         what is wrong with a failing app, and how to fix it
  haven logs APP [-f] [--since 10m] [--grep TEXT] [-n 200]
                                        the app's output; -f keeps following
  haven secrets APP                     list secret names (values are write-only)
  haven secrets set APP NAME=VALUE...   set secrets (NAME=- reads the value from stdin)
  haven secrets unset APP NAME...       remove secrets
  haven audit APP                       who deployed, shared and changed what
  haven scale APP N                     run N copies, spread over the machines
  haven nodes                           the machines running apps
  haven sleep APP [--after 30m|never]   sleep now, or set how long idle before sleeping
  haven wake APP                        wake a sleeping app
  haven egress APP [--allow H,H | --off] hosts the app may connect to (default: none)
  haven autoscale APP --min 1 --max 5 --target 50 | --off
                                        copies follow traffic (target: requests/s per copy)
  haven metrics APP [--window 1h]       requests, errors, latency and SLOs
  haven slo APP --availability 99.5 --latency 500ms --latency-target 99 | --default
                                        set the app's objectives
  haven canary APP [--steps 10,50] [--bake 60s] [--max-error-increase 0.05] | --off
                                        try new releases on a share of traffic first;
                                        roll back on their own if errors rise
  haven delete APP                      stop an app and delete it
  haven mcp                             an MCP server on stdin/stdout, for coding agents
                                        (claude mcp add haven -- haven mcp)
  haven version                         print the version

WHO is an email (sam@example.com), a whole domain (@example.com),
anyone (every signed-in person), or a group (group:eng#member).

Environment:
  HAVEN_DOMAIN     a live Haven, such as 16-58-235-58.sslip.io: uses https://api.<domain>
                   and https://login.<domain> (HAVEN_SERVER and HAVEN_LOGIN_URL override it)
  HAVEN_SERVER     control plane address (default http://127.0.0.1:8090)
  HAVEN_LOGIN_URL  sign-in page (default http://login.localhost:8080)
  HAVEN_TOKEN      use this API token instead of the saved one (for CI and agents)
`

// cli holds what a command needs, so tests can swap the output and server.
type cli struct {
	out, err    io.Writer
	server      string
	loginURL    string
	credPath    string // saved tokens, one per server
	envToken    string // HAVEN_TOKEN
	http        *http.Client
	poll        time.Duration
	openBrowser func(url string) error
	loginWait   time.Duration
	cps         *endpoints.List // parsed from server
}

func main() {
	server, loginURL := addresses(os.Getenv)
	cfg, _ := os.UserConfigDir()
	c := &cli{out: os.Stdout, err: os.Stderr, server: strings.TrimRight(server, "/"),
		loginURL: strings.TrimRight(loginURL, "/"), credPath: filepath.Join(cfg, "haven", "credentials.json"),
		envToken: os.Getenv("HAVEN_TOKEN"), http: &http.Client{Timeout: 5 * time.Minute},
		poll: 500 * time.Millisecond, openBrowser: openBrowser, loginWait: 5 * time.Minute}
	os.Exit(c.run(os.Args[1:]))
}

// addresses works out where the control plane and the sign-in page are.
func addresses(getenv func(string) string) (server, loginURL string) {
	server, loginURL = "http://127.0.0.1:8090", "http://login.localhost:8080"
	if d := strings.Trim(strings.TrimSpace(getenv("HAVEN_DOMAIN")), "./"); d != "" {
		d = strings.TrimPrefix(strings.TrimPrefix(d, "https://"), "http://")
		server, loginURL = "https://api."+d, "https://login."+d
	}
	if v := getenv("HAVEN_SERVER"); v != "" {
		server = v
	}
	if v := getenv("HAVEN_LOGIN_URL"); v != "" {
		loginURL = v
	}
	return server, loginURL
}

func (c *cli) run(args []string) int {
	if len(args) == 0 {
		fmt.Fprint(c.out, usage)
		return 2
	}
	var err error
	switch args[0] {
	case "version":
		fmt.Fprintln(c.out, "haven", version.Version)
		return 0
	case "token":
		tok := c.token()
		if tok == "" {
			err = errors.New("not signed in; run: haven login")
		} else {
			fmt.Fprintln(c.out, tok)
		}
	case "why":
		err = c.why(args[1:])
	case "egress":
		err = c.egress(args[1:])
	case "mcp":
		err = c.serveMCP(os.Stdin, os.Stdout) // an agent's MCP client talks on stdin and stdout
	case "help", "-h", "--help":
		fmt.Fprint(c.out, usage)
		return 0
	case "login":
		err = c.login(args[1:])
	case "logout":
		err = c.logout()
	case "whoami":
		err = c.whoami()
	case "share":
		err = c.share(args[1:])
	case "unshare":
		err = c.unshare(args[1:])
	case "access":
		err = c.access(args[1:])
	case "deploy":
		err = c.deploy(args[1:])
	case "apps":
		err = c.apps()
	case "logs":
		err = c.logs(args[1:])
	case "secrets":
		err = c.secrets(args[1:])
	case "audit":
		err = c.auditCmd(args[1:])
	case "delete":
		err = c.delete(args[1:])
	case "scale":
		err = c.scale(args[1:])
	case "nodes":
		err = c.nodes()
	case "sleep":
		err = c.sleep(args[1:])
	case "wake":
		err = c.wake(args[1:])
	case "autoscale":
		err = c.autoscale(args[1:])
	case "canary":
		err = c.canary(args[1:])
	case "metrics":
		err = c.metrics(args[1:])
	case "slo":
		err = c.slo(args[1:])
	default:
		fmt.Fprintf(c.err, "unknown command %q\n\n%s", args[0], usage)
		return 2
	}
	if err != nil {
		fmt.Fprintln(c.err, "error:", err)
		return 1
	}
	return 0
}

// ---- deploy

func (c *cli) deploy(args []string) error {
	fs := flag.NewFlagSet("deploy", flag.ContinueOnError)
	fs.SetOutput(c.err)
	name := fs.String("name", "", "app name (default: the folder's name)")
	image := fs.String("image", "", "deploy a container image (such as nginx:1.27) instead of a folder; it must listen on $PORT")
	scratch := fs.String("scratch", "", "with --image: comma-separated folders of the image that get an empty writable folder on every start, e.g. /var/cache/nginx,/var/run")
	// Accept the folder before or after flags: "haven deploy . --name x".
	var dir string
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		dir, args = args[0], args[1:]
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	if dir == "" {
		dir = fs.Arg(0)
	}
	if *scratch != "" && *image == "" {
		return errors.New("--scratch is for --image deploys (a folder's app can write in /tmp and $HAVEN_DATA_DIR)")
	}
	if *image != "" {
		if dir != "" {
			return errors.New("give either a folder or --image, not both")
		}
		if _, err := oci.ParseRef(*image); err != nil {
			return err
		}
		if *name == "" {
			return errors.New("an image deploy needs --name")
		}
		// A folder holding only the image reference: the control plane
		// pins it to a digest, and nodes pull and run it isolated.
		tmp, err := os.MkdirTemp("", "haven-image-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(tmp)
		var folders []string
		for _, f := range strings.Split(*scratch, ",") {
			if f = strings.TrimSpace(f); f != "" {
				folders = append(folders, f)
			}
		}
		if err := detect.CheckScratch(folders); err != nil {
			return errors.New(strings.TrimPrefix(err.Error(), "detect: "))
		}
		spec, _ := json.Marshal(map[string]any{"image": *image, "scratch": folders})
		if err := os.WriteFile(filepath.Join(tmp, detect.ImageFile), spec, 0o644); err != nil {
			return err
		}
		dir = tmp
	}
	if dir == "" {
		dir = "."
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	if st, err := os.Stat(abs); err != nil || !st.IsDir() {
		return fmt.Errorf("%s is not a folder", dir)
	}
	if *name == "" {
		*name = nameFromFolder(abs)
	}
	if err := controlplane.ValidName(*name); err != nil {
		return fmt.Errorf("%w; pick one with --name", err)
	}

	var buf bytes.Buffer
	packed, err := archive.Pack(abs, &buf, archive.DefaultLimits)
	if err != nil {
		return err
	}
	fmt.Fprintf(c.out, "Uploading %s: %d files, %s\n", *name, packed.Files, size(int64(buf.Len())))
	for _, s := range packed.Skipped {
		fmt.Fprintf(c.out, "  left out %s\n", s)
	}

	var created struct {
		Release store.Release `json:"release"`
		URL     string        `json:"url"`
		Error   string        `json:"error"`
	}
	resp, err := c.request(http.MethodPost, "/v1/apps/"+*name+"/releases", "application/gzip", &buf)
	if err != nil {
		return c.unreachable(err)
	}
	if err := decode(resp, &created, http.StatusAccepted); err != nil {
		return err
	}
	return c.follow(*name, created.Release.ID, created.URL)
}

// follow prints the build log as it grows until the release is live or failed.
func (c *cli) follow(app, id, url string) error {
	var offset int64
	base := "/v1/apps/" + app + "/releases/" + id
	for {
		var rel store.Release
		resp, err := c.request(http.MethodGet, base, "", nil)
		if err != nil {
			return c.unreachable(err)
		}
		if err := decode(resp, &rel, http.StatusOK); err != nil {
			return err
		}
		// Read the log after the status, so a finished release's log is complete.
		if offset, err = c.printLog(base+"/log", offset); err != nil {
			return err
		}
		switch rel.Status {
		case store.Live:
			fmt.Fprintf(c.out, "\nDone. Open %s\n", url)
			return nil
		case store.Failed, store.Superseded:
			return fmt.Errorf("deploy %s %s: %s", id, rel.Status, rel.Error)
		}
		time.Sleep(c.poll)
	}
}

func (c *cli) printLog(path string, offset int64) (int64, error) {
	resp, err := c.request(http.MethodGet, fmt.Sprintf("%s?offset=%d", path, offset), "", nil)
	if err != nil {
		return offset, c.unreachable(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return offset, fmt.Errorf("reading the build log: %s", resp.Status)
	}
	if _, err := io.Copy(c.out, resp.Body); err != nil {
		return offset, err
	}
	next, err := strconv.ParseInt(resp.Header.Get("X-Log-Offset"), 10, 64)
	if err != nil {
		return offset, errors.New("reading the build log: no offset")
	}
	return next, nil
}

var notNameChars = regexp.MustCompile(`[^a-z0-9-]+`)

// nameFromFolder turns "My Notes_App" into "my-notes-app".
func nameFromFolder(dir string) string {
	n := notNameChars.ReplaceAllString(strings.ToLower(filepath.Base(dir)), "-")
	n = strings.Trim(n, "-")
	if len(n) > 40 {
		n = strings.Trim(n[:40], "-")
	}
	return n
}

// ---- other commands

func (c *cli) apps() error {
	var out struct {
		Apps []controlplane.AppInfo `json:"apps"`
	}
	resp, err := c.request(http.MethodGet, "/v1/apps", "", nil)
	if err != nil {
		return c.unreachable(err)
	}
	if err := decode(resp, &out, http.StatusOK); err != nil {
		return err
	}
	if len(out.Apps) == 0 {
		fmt.Fprintln(c.out, "No apps yet. Deploy one with: haven deploy")
		return nil
	}
	fmt.Fprintf(c.out, "%-20s %-8s %-9s %s\n", "APP", "STATE", "RESTARTS", "URL")
	for _, a := range out.Apps {
		state := "stopped"
		switch {
		case a.Asleep:
			state = "asleep"
		case a.Running:
			state = "running"
		}
		fmt.Fprintf(c.out, "%-20s %-8s %-9d %s\n", a.Name, state, a.Restarts, a.URL)
	}
	return nil
}

func (c *cli) delete(args []string) error {
	if len(args) != 1 {
		return errors.New("usage: haven delete APP")
	}
	resp, err := c.request(http.MethodDelete, "/v1/apps/"+args[0], "", nil)
	if err != nil {
		return c.unreachable(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return apiError(resp)
	}
	fmt.Fprintf(c.out, "Deleted %s\n", args[0])
	return nil
}

// ---- helpers

// base is the control plane to use. HAVEN_SERVER may list several,
// comma-separated, when they share Postgres: only the leader answers.
func (c *cli) base() string {
	if c.cps == nil {
		c.cps, _ = endpoints.Parse(c.server)
		if c.cps == nil {
			return c.server
		}
	}
	return c.cps.Base()
}

// request calls the control plane with the saved token. If an address does
// not take the connection, the next one is tried, but only when the body
// can be sent again: one that was never sent, or none.
func (c *cli) request(method, path, contentType string, body io.Reader) (*http.Response, error) {
	attempts := 1
	if c.base(); c.cps != nil && (body == nil || isSeeker(body)) {
		attempts = c.cps.Len()
	}
	var lastErr error
	for i := 0; i < attempts; i++ {
		if s, ok := body.(io.Seeker); ok && i > 0 {
			s.Seek(0, io.SeekStart)
		}
		base := c.base()
		req, err := http.NewRequest(method, base+path, body)
		if err != nil {
			return nil, err
		}
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		if tok := c.token(); tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		resp, err := c.http.Do(req)
		if err == nil || !endpoints.Unreachable(err) || c.cps == nil {
			return resp, err
		}
		c.cps.Failed(base)
		lastErr = err
	}
	return nil, lastErr
}

func isSeeker(r io.Reader) bool { _, ok := r.(io.Seeker); return ok }

func (c *cli) unreachable(err error) error {
	return fmt.Errorf("cannot reach the Haven control plane at %s (is havend running?): %w", c.server, err)
}

func decode(resp *http.Response, v any, want int) error {
	defer resp.Body.Close()
	if resp.StatusCode != want {
		return apiError(resp)
	}
	return json.NewDecoder(resp.Body).Decode(v)
}

func apiError(resp *http.Response) error {
	var e struct {
		Error string `json:"error"`
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode == http.StatusUnauthorized {
		return errors.New("not signed in (or your sign-in expired); run: haven login")
	}
	if json.Unmarshal(body, &e) == nil && e.Error != "" {
		return errors.New(e.Error)
	}
	return fmt.Errorf("control plane answered %s", resp.Status)
}

func size(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}
