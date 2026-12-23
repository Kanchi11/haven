package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
)

// credentials maps a control plane URL to its saved token.
type credentials map[string]struct {
	Token string `json:"token"`
	Email string `json:"email"`
}

func (c *cli) loadCreds() credentials {
	creds := credentials{}
	raw, err := os.ReadFile(c.credPath)
	if err == nil {
		json.Unmarshal(raw, &creds)
	}
	return creds
}

// saveCreds writes the file readable by its owner only.
func (c *cli) saveCreds(creds credentials) error {
	if err := os.MkdirAll(filepath.Dir(c.credPath), 0o700); err != nil {
		return err
	}
	raw, _ := json.MarshalIndent(creds, "", "  ")
	tmp := c.credPath + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, c.credPath)
}

func (c *cli) token() string {
	if c.envToken != "" {
		return c.envToken
	}
	return c.loadCreds()[c.server].Token
}

func (c *cli) login(args []string) error {
	fs := flag.NewFlagSet("login", flag.ContinueOnError)
	fs.SetOutput(c.err)
	dev := fs.String("dev", "", "sign in as EMAIL without a password (only if the control plane runs with --dev-login)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	var tok, email string
	var err error
	if *dev != "" {
		tok, email, err = c.devLogin(*dev)
	} else {
		tok, email, err = c.browserLogin()
	}
	if err != nil {
		return err
	}
	creds := c.loadCreds()
	creds[c.server] = struct {
		Token string `json:"token"`
		Email string `json:"email"`
	}{tok, email}
	if err := c.saveCreds(creds); err != nil {
		return err
	}
	fmt.Fprintf(c.out, "Signed in as %s\n", email)
	return nil
}

func (c *cli) devLogin(email string) (string, string, error) {
	body, _ := json.Marshal(map[string]string{"email": email})
	resp, err := c.http.Post(c.base()+"/v1/dev/token", "application/json", strings.NewReader(string(body)))
	if err != nil {
		return "", "", c.unreachable(err)
	}
	var out struct {
		Token string `json:"token"`
		Email string `json:"email"`
	}
	if err := decode(resp, &out, http.StatusOK); err != nil {
		return "", "", fmt.Errorf("dev login: %w (is havend running with --dev-login?)", err)
	}
	return out.Token, out.Email, nil
}

// browserLogin is the loopback flow of RFC 8252: listen on 127.0.0.1, open
// the sign-in page, and wait for the browser to be sent back with a token.
// The random state ties the answer to this run.
func (c *cli) browserLogin() (string, string, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", "", err
	}
	defer ln.Close()
	b := make([]byte, 24)
	rand.Read(b)
	state := base64.RawURLEncoding.EncodeToString(b)
	port := ln.Addr().(*net.TCPAddr).Port

	type result struct{ token, email string }
	got := make(chan result, 1)
	srv := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.URL.Path != "/callback" || q.Get("state") != state || q.Get("token") == "" {
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!doctype html><meta charset="utf-8"><title>Haven</title><body style="font:16px system-ui;margin:20vh auto;max-width:28rem">`+
			`<h1>Signed in</h1><p>You can close this tab and go back to your terminal.</p>`)
		select {
		case got <- result{q.Get("token"), q.Get("email")}:
		default:
		}
	})}
	go srv.Serve(ln)
	defer srv.Close()

	u := fmt.Sprintf("%s/cli?%s", c.loginURL, url.Values{"port": {fmt.Sprint(port)}, "state": {state}}.Encode())
	fmt.Fprintf(c.out, "Opening your browser to sign in. If it does not open, visit:\n  %s\n", u)
	fmt.Fprintf(c.out, "Waiting for you to click Allow in the browser (up to %s). Keep this command running:\nyour token comes back to it, not to the screen.\n", c.loginWait.Round(time.Minute))
	if err := c.openBrowser(u); err != nil {
		fmt.Fprintln(c.out, "(could not open a browser automatically)")
	}
	ctx, cancel := context.WithTimeout(context.Background(), c.loginWait)
	defer cancel()
	select {
	case r := <-got:
		return r.token, r.email, nil
	case <-ctx.Done():
		return "", "", errors.New("timed out waiting for the browser sign-in: run haven login again, then click Allow in the browser while it waits")
	}
}

func openBrowser(u string) error {
	switch runtime.GOOS {
	case "darwin":
		return exec.Command("open", u).Start()
	case "windows":
		return exec.Command("rundll32", "url.dll,FileProtocolHandler", u).Start()
	default:
		return exec.Command("xdg-open", u).Start()
	}
}

func (c *cli) logout() error {
	if c.token() != "" {
		if resp, err := c.request(http.MethodPost, "/v1/logout", "", nil); err == nil {
			resp.Body.Close()
		}
	}
	creds := c.loadCreds()
	delete(creds, c.server)
	if err := c.saveCreds(creds); err != nil {
		return err
	}
	fmt.Fprintln(c.out, "Signed out")
	return nil
}

func (c *cli) whoami() error {
	resp, err := c.request(http.MethodGet, "/v1/whoami", "", nil)
	if err != nil {
		return c.unreachable(err)
	}
	var out struct {
		Email string `json:"email"`
	}
	if err := decode(resp, &out, http.StatusOK); err != nil {
		return err
	}
	fmt.Fprintln(c.out, out.Email)
	return nil
}

// ---- sharing

type grant struct {
	Relation string `json:"relation"`
	Subject  string `json:"subject"`
}

func (c *cli) changeAccess(app string, add, remove []grant) ([]grant, error) {
	body, _ := json.Marshal(map[string][]grant{"grant": add, "revoke": remove})
	resp, err := c.request(http.MethodPost, "/v1/apps/"+app+"/access", "application/json", strings.NewReader(string(body)))
	if err != nil {
		return nil, c.unreachable(err)
	}
	var out struct {
		Grants []grant `json:"grants"`
	}
	return out.Grants, decode(resp, &out, http.StatusOK)
}

func (c *cli) grants(app string) ([]grant, error) {
	resp, err := c.request(http.MethodGet, "/v1/apps/"+app+"/access", "", nil)
	if err != nil {
		return nil, c.unreachable(err)
	}
	var out struct {
		Grants []grant `json:"grants"`
	}
	return out.Grants, decode(resp, &out, http.StatusOK)
}

// splitArgs separates positional arguments from flags in any order.
func splitArgs(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for len(args) > 0 {
		if strings.HasPrefix(args[0], "-") {
			if err := fs.Parse(args); err != nil {
				return nil, err
			}
			args = fs.Args()
			continue
		}
		pos, args = append(pos, args[0]), args[1:]
	}
	return pos, nil
}

func (c *cli) share(args []string) error {
	fs := flag.NewFlagSet("share", flag.ContinueOnError)
	fs.SetOutput(c.err)
	role := fs.String("role", "viewer", "viewer, editor or owner")
	pos, err := splitArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 2 {
		return errors.New("usage: haven share APP WHO [--role viewer|editor|owner]")
	}
	if _, err := c.changeAccess(pos[0], []grant{{Relation: *role, Subject: pos[1]}}, nil); err != nil {
		return err
	}
	fmt.Fprintf(c.out, "Shared %s with %s as %s\n", pos[0], pos[1], *role)
	return nil
}

func (c *cli) unshare(args []string) error {
	if len(args) != 2 {
		return errors.New("usage: haven unshare APP WHO")
	}
	app, who := args[0], args[1]
	current, err := c.grants(app)
	if err != nil {
		return err
	}
	want := subjectString(who)
	var remove []grant
	for _, g := range current {
		if g.Subject == want {
			remove = append(remove, g)
		}
	}
	if len(remove) == 0 {
		return fmt.Errorf("%s has no access to %s", who, app)
	}
	if _, err := c.changeAccess(app, nil, remove); err != nil {
		return err
	}
	fmt.Fprintf(c.out, "Removed %s from %s\n", who, app)
	return nil
}

// subjectString turns what a person types into the subject form the server
// lists (sam@x.com -> user:sam@x.com), so unshare can match grants.
func subjectString(who string) string {
	switch {
	case who == "anyone":
		return "user:*"
	case strings.HasPrefix(who, "@"):
		return "domain:" + strings.ToLower(who[1:])
	case !strings.Contains(who, ":") && strings.Contains(who, "@"):
		return "user:" + strings.ToLower(who)
	}
	return who
}

func (c *cli) access(args []string) error {
	if len(args) != 1 {
		return errors.New("usage: haven access APP")
	}
	gs, err := c.grants(args[0])
	if err != nil {
		return err
	}
	order := map[string]int{"owner": 0, "editor": 1, "viewer": 2}
	sort.Slice(gs, func(i, j int) bool { return order[gs[i].Relation] < order[gs[j].Relation] })
	fmt.Fprintf(c.out, "%-8s %s\n", "ROLE", "WHO")
	for _, g := range gs {
		fmt.Fprintf(c.out, "%-8s %s\n", g.Relation, displaySubject(g.Subject))
	}
	return nil
}

func displaySubject(s string) string {
	switch {
	case s == "user:*":
		return "anyone signed in"
	case strings.HasPrefix(s, "user:"):
		return s[len("user:"):]
	case strings.HasPrefix(s, "domain:"):
		return "anyone @" + s[len("domain:"):]
	}
	return s
}
