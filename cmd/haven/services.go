package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

type logEntry struct {
	Seq     uint64    `json:"seq"`
	Time    time.Time `json:"time"`
	Stream  string    `json:"stream"`
	Release string    `json:"release"`
	Line    string    `json:"line"`
}

// ansiCSI matches terminal escape sequences (colours, cursor moves, OSC
// titles and links).
var ansiCSI = regexp.MustCompile(`\x1b(\[[0-?]*[ -/]*[@-~]|\][^\x07\x1b]*(\x07|\x1b\\)|[@-Z\\-_])`)

// sanitize makes an app's output safe to print in a terminal. Apps are
// untrusted: escape sequences could recolour, hide or rewrite what the
// operator sees, set the window title, or on some terminals do worse. Colour
// codes are dropped and any other control character is shown as \xNN.
func sanitize(s string) string {
	s = ansiCSI.ReplaceAllString(s, "")
	var b strings.Builder
	for _, r := range s {
		if r == '\t' || (r >= 0x20 && r != 0x7f && !(r >= 0x80 && r < 0xa0)) {
			b.WriteRune(r)
		} else {
			fmt.Fprintf(&b, "\\x%02x", r)
		}
	}
	return b.String()
}

func (c *cli) printEntry(e logEntry) {
	tag := ""
	switch e.Stream {
	case "stderr":
		tag = "! "
	case "system":
		tag = "haven: "
	}
	fmt.Fprintf(c.out, "%s %s%s\n", e.Time.Local().Format("15:04:05"), tag, sanitize(e.Line))
}

func (c *cli) logs(args []string) error {
	fs := flag.NewFlagSet("logs", flag.ContinueOnError)
	fs.SetOutput(c.err)
	follow := fs.Bool("f", false, "keep following new lines")
	since := fs.String("since", "", "only lines from this long ago, e.g. 10m or 2h")
	grep := fs.String("grep", "", "only lines containing this text (case-insensitive)")
	n := fs.Int("n", 200, "how many recent lines")
	pos, err := splitArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return errors.New("usage: haven logs APP [-f] [--since 10m] [--grep TEXT] [-n 200]")
	}
	q := url.Values{"limit": {strconv.Itoa(*n)}}
	if *since != "" {
		q.Set("since", *since)
	}
	if *grep != "" {
		q.Set("q", *grep)
	}
	path := "/v1/apps/" + pos[0] + "/logs?"
	if !*follow {
		resp, err := c.request(http.MethodGet, path+q.Encode(), "", nil)
		if err != nil {
			return c.unreachable(err)
		}
		var out struct {
			Entries []logEntry `json:"entries"`
		}
		if err := decode(resp, &out, http.StatusOK); err != nil {
			return err
		}
		for _, e := range out.Entries {
			c.printEntry(e)
		}
		return nil
	}
	q.Set("follow", "1")
	// Streaming has no overall timeout; Ctrl-C ends it.
	req, err := http.NewRequest(http.MethodGet, c.base()+path+q.Encode(), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "text/event-stream")
	if tok := c.token(); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := (&http.Client{Transport: c.http.Transport}).Do(req)
	if err != nil {
		return c.unreachable(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return apiError(resp)
	}
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		data, ok := strings.CutPrefix(sc.Text(), "data: ")
		if !ok {
			continue
		}
		var e logEntry
		if json.Unmarshal([]byte(data), &e) == nil {
			c.printEntry(e)
		}
	}
	return sc.Err()
}

func (c *cli) secrets(args []string) error {
	switch {
	case len(args) == 1:
		return c.listSecrets(args[0])
	case len(args) >= 3 && args[0] == "set":
		set := map[string]string{}
		for _, kv := range args[2:] {
			name, value, ok := strings.Cut(kv, "=")
			if !ok {
				return fmt.Errorf("%q is not NAME=VALUE", kv)
			}
			if value == "-" { // keeps the value out of shell history and ps
				b, err := io.ReadAll(io.LimitReader(os.Stdin, 64<<10))
				if err != nil {
					return err
				}
				value = strings.TrimRight(string(b), "\r\n")
			}
			set[name] = value
		}
		if err := c.changeSecrets(args[1], set, nil); err != nil {
			return err
		}
		fmt.Fprintf(c.out, "Set %d secret(s) on %s; the app was restarted to use them\n", len(set), args[1])
		return nil
	case len(args) >= 3 && args[0] == "unset":
		if err := c.changeSecrets(args[1], nil, args[2:]); err != nil {
			return err
		}
		fmt.Fprintf(c.out, "Removed %s from %s\n", strings.Join(args[2:], ", "), args[1])
		return nil
	}
	return errors.New("usage: haven secrets APP | haven secrets set APP NAME=VALUE... | haven secrets unset APP NAME...")
}

func (c *cli) changeSecrets(app string, set map[string]string, unset []string) error {
	body, _ := json.Marshal(map[string]any{"set": set, "unset": unset})
	resp, err := c.request(http.MethodPost, "/v1/apps/"+app+"/secrets", "application/json", strings.NewReader(string(body)))
	if err != nil {
		return c.unreachable(err)
	}
	var out map[string]any
	return decode(resp, &out, http.StatusOK)
}

func (c *cli) listSecrets(app string) error {
	resp, err := c.request(http.MethodGet, "/v1/apps/"+app+"/secrets", "", nil)
	if err != nil {
		return c.unreachable(err)
	}
	var out struct {
		Secrets []struct {
			Name    string    `json:"name"`
			Updated time.Time `json:"updated"`
			By      string    `json:"by"`
		} `json:"secrets"`
	}
	if err := decode(resp, &out, http.StatusOK); err != nil {
		return err
	}
	if len(out.Secrets) == 0 {
		fmt.Fprintf(c.out, "%s has no secrets. Add one with: haven secrets set %s NAME=VALUE\n", app, app)
		return nil
	}
	fmt.Fprintf(c.out, "%-24s %-17s %s\n", "NAME", "UPDATED", "BY")
	for _, s := range out.Secrets {
		fmt.Fprintf(c.out, "%-24s %-17s %s\n", s.Name, s.Updated.Local().Format("2006-01-02 15:04"), s.By)
	}
	return nil
}

func (c *cli) auditCmd(args []string) error {
	if len(args) != 1 {
		return errors.New("usage: haven audit APP")
	}
	resp, err := c.request(http.MethodGet, "/v1/apps/"+args[0]+"/audit", "", nil)
	if err != nil {
		return c.unreachable(err)
	}
	var out struct {
		Events []struct {
			Time   time.Time `json:"time"`
			Actor  string    `json:"actor"`
			Action string    `json:"action"`
			Detail string    `json:"detail"`
		} `json:"events"`
	}
	if err := decode(resp, &out, http.StatusOK); err != nil {
		return err
	}
	for _, e := range out.Events {
		actor := e.Actor
		if actor == "" {
			actor = "haven"
		}
		fmt.Fprintf(c.out, "%s  %-22s %-16s %s\n", e.Time.Local().Format("2006-01-02 15:04:05"), actor, e.Action, e.Detail)
	}
	return nil
}

func (c *cli) scale(args []string) error {
	if len(args) != 2 {
		return errors.New("usage: haven scale APP N")
	}
	n, err := strconv.Atoi(args[1])
	if err != nil {
		return fmt.Errorf("%q is not a number", args[1])
	}
	body, _ := json.Marshal(map[string]int{"replicas": n})
	resp, err := c.request(http.MethodPost, "/v1/apps/"+args[0]+"/scale", "application/json", strings.NewReader(string(body)))
	if err != nil {
		return c.unreachable(err)
	}
	var out map[string]any
	if err := decode(resp, &out, http.StatusOK); err != nil {
		return err
	}
	fmt.Fprintf(c.out, "%s will run %d %s\n", args[0], n, map[bool]string{true: "copy", false: "copies"}[n == 1])
	return nil
}

func (c *cli) nodes() error {
	resp, err := c.request(http.MethodGet, "/v1/nodes", "", nil)
	if err != nil {
		return c.unreachable(err)
	}
	var out struct {
		Nodes []struct {
			Name       string `json:"name"`
			Addr       string `json:"addr"`
			Alive      bool   `json:"alive"`
			CapacityMB int    `json:"capacity_mb"`
			UsedMB     int    `json:"used_mb"`
			Copies     int    `json:"copies"`
		} `json:"nodes"`
	}
	if err := decode(resp, &out, http.StatusOK); err != nil {
		return err
	}
	if len(out.Nodes) == 0 {
		fmt.Fprintln(c.out, "No machines yet. Start one with: haven-agent --name node-1")
		return nil
	}
	fmt.Fprintf(c.out, "%-16s %-6s %-7s %-14s %s\n", "NODE", "STATE", "COPIES", "MEMORY", "ADDRESS")
	for _, n := range out.Nodes {
		state := "lost"
		if n.Alive {
			state = "up"
		}
		fmt.Fprintf(c.out, "%-16s %-6s %-7d %-14s %s\n", n.Name, state, n.Copies, fmt.Sprintf("%d/%d MB", n.UsedMB, n.CapacityMB), n.Addr)
	}
	return nil
}

func (c *cli) sleep(args []string) error {
	fs := flag.NewFlagSet("sleep", flag.ContinueOnError)
	fs.SetOutput(c.err)
	after := fs.String("after", "", `how long without requests before sleeping, e.g. 30m, or "never" or "default"`)
	pos, err := splitArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return errors.New("usage: haven sleep APP [--after 30m|never|default]")
	}
	what := *after
	if what == "" {
		what = "now"
	}
	body, _ := json.Marshal(map[string]string{"after": what})
	resp, err := c.request(http.MethodPost, "/v1/apps/"+pos[0]+"/sleep", "application/json", strings.NewReader(string(body)))
	if err != nil {
		return c.unreachable(err)
	}
	var info struct {
		SleepAfter string `json:"sleep_after"`
	}
	if err := decode(resp, &info, http.StatusOK); err != nil {
		return err
	}
	if what == "now" {
		fmt.Fprintf(c.out, "%s is asleep; the next request wakes it\n", pos[0])
	} else {
		fmt.Fprintf(c.out, "%s sleeps after: %s without requests\n", pos[0], info.SleepAfter)
	}
	return nil
}

func (c *cli) wake(args []string) error {
	if len(args) != 1 {
		return errors.New("usage: haven wake APP")
	}
	resp, err := c.request(http.MethodPost, "/v1/apps/"+args[0]+"/wake", "application/json", strings.NewReader("{}"))
	if err != nil {
		return c.unreachable(err)
	}
	var out map[string]any
	if err := decode(resp, &out, http.StatusOK); err != nil {
		return err
	}
	fmt.Fprintf(c.out, "Waking %s\n", args[0])
	return nil
}

func (c *cli) autoscale(args []string) error {
	fs := flag.NewFlagSet("autoscale", flag.ContinueOnError)
	fs.SetOutput(c.err)
	lo := fs.Int("min", 1, "fewest copies")
	hi := fs.Int("max", 5, "most copies")
	target := fs.Float64("target", 50, "requests per second each copy should take")
	off := fs.Bool("off", false, "stop autoscaling; the copies stay as they are")
	pos, err := splitArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return errors.New("usage: haven autoscale APP --min N --max N --target RPS | --off")
	}
	req := map[string]any{"min": *lo, "max": *hi, "target_rps": *target}
	if *off {
		req = map[string]any{"off": true}
	}
	body, _ := json.Marshal(req)
	resp, err := c.request(http.MethodPost, "/v1/apps/"+pos[0]+"/autoscale", "application/json", strings.NewReader(string(body)))
	if err != nil {
		return c.unreachable(err)
	}
	var info struct {
		Replicas int `json:"replicas"`
	}
	if err := decode(resp, &info, http.StatusOK); err != nil {
		return err
	}
	if *off {
		fmt.Fprintf(c.out, "%s: autoscaling off; %d copies\n", pos[0], info.Replicas)
	} else {
		fmt.Fprintf(c.out, "%s: %d to %d copies, about %g requests/s each (now %d)\n", pos[0], *lo, *hi, *target, info.Replicas)
	}
	return nil
}

func (c *cli) canary(args []string) error {
	fs := flag.NewFlagSet("canary", flag.ContinueOnError)
	fs.SetOutput(c.err)
	steps := fs.String("steps", "10,50", "percentages of requests the new release gets, in turn")
	bake := fs.Duration("bake", time.Minute, "how long each step runs")
	maxInc := fs.Float64("max-error-increase", 0.05, "roll back if the new release fails this much more often (0.05 = 5 points)")
	minReq := fs.Int("min-requests", 20, "requests needed before judging the new release")
	off := fs.Bool("off", false, "deploy new releases to everyone at once")
	pos, err := splitArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return errors.New("usage: haven canary APP [--steps 10,50] [--bake 60s] [--max-error-increase 0.05] | --off")
	}
	var pcts []int
	for _, f := range strings.Split(*steps, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(strings.TrimSuffix(f, "%")))
		if err != nil {
			return fmt.Errorf("--steps: %q is not a percentage", f)
		}
		pcts = append(pcts, n)
	}
	if *bake < time.Second || *bake%time.Second != 0 {
		return errors.New("--bake must be whole seconds, at least 1s")
	}
	req := map[string]any{"steps": pcts, "bake_seconds": int(*bake / time.Second),
		"max_error_increase": *maxInc, "min_requests": *minReq}
	if *off {
		req = map[string]any{"off": true}
	}
	body, _ := json.Marshal(req)
	resp, err := c.request(http.MethodPost, "/v1/apps/"+pos[0]+"/canary", "application/json", strings.NewReader(string(body)))
	if err != nil {
		return c.unreachable(err)
	}
	var info map[string]any
	if err := decode(resp, &info, http.StatusOK); err != nil {
		return err
	}
	if *off {
		fmt.Fprintf(c.out, "%s: canary deploys off; new releases replace the old one at once\n", pos[0])
	} else {
		fmt.Fprintf(c.out, "%s: new releases get %v%% of requests in turn, %s each; rolled back if they fail %.3g points more often\n",
			pos[0], pcts, *bake, 100**maxInc)
	}
	return nil
}
