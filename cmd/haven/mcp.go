package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/Kanchi11/haven/internal/controlplane"
	"github.com/Kanchi11/haven/internal/version"
)

// `haven mcp` is an MCP server on stdin and stdout, so a coding agent
// (Claude Code, Cursor, any MCP client) can deploy, inspect and share apps.
// Each tool runs the matching CLI command with its output captured: the
// agent gets exactly what a person typing the command gets, with the same
// checks and the same sign-in (run `haven login` once, or set HAVEN_TOKEN).
//
// Add it to an agent with, for example:
//
//	claude mcp add haven -- haven mcp

const mcpProtocol = "2025-06-18"

// maxToolOutput keeps a long build log from flooding the agent's context:
// the end of it, where the result and any error are, is kept.
const maxToolOutput = 12 << 10

type mcpTool struct {
	Name        string         `json:"name"`
	Title       string         `json:"title,omitempty"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
	Annotations map[string]any `json:"annotations,omitempty"`
	// args turns the call's arguments into a CLI command line.
	args func(a map[string]any) ([]string, error) `json:"-"`
}

func obj(props map[string]any, required ...string) map[string]any {
	s := map[string]any{"type": "object", "properties": props, "additionalProperties": false}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

func str(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }

// arg reads a string argument. Values may not start with "-", so an
// argument can never be read by the CLI as a flag.
func arg(a map[string]any, key string, required bool) (string, error) {
	v, ok := a[key]
	if !ok || v == nil || v == "" {
		if required {
			return "", fmt.Errorf("%s is required", key)
		}
		return "", nil
	}
	s, ok := v.(string)
	if !ok {
		return "", fmt.Errorf("%s must be a string", key)
	}
	if strings.HasPrefix(s, "-") {
		return "", fmt.Errorf("%s may not start with '-'", key)
	}
	return s, nil
}

func appArg(a map[string]any) (string, error) {
	app, err := arg(a, "app", true)
	if err == nil {
		err = controlplane.ValidName(app)
	}
	return app, err
}

func intArg(a map[string]any, key string, def, lo, hi int) (int, error) {
	v, ok := a[key]
	if !ok || v == nil {
		return def, nil
	}
	f, ok := v.(float64) // JSON numbers
	if !ok || f != float64(int(f)) || int(f) < lo || int(f) > hi {
		return 0, fmt.Errorf("%s must be a whole number from %d to %d", key, lo, hi)
	}
	return int(f), nil
}

var appProp = str("the app's name, as listed by list_apps")

func mcpTools() []mcpTool {
	readOnly := map[string]any{"readOnlyHint": true, "openWorldHint": false}
	return []mcpTool{
		{Name: "whoami", Title: "Who am I", Description: "The email this Haven session is signed in as.",
			InputSchema: obj(map[string]any{}), Annotations: readOnly,
			args: func(map[string]any) ([]string, error) { return []string{"whoami"}, nil }},
		{Name: "list_apps", Title: "List apps", Description: "Apps the signed-in person can see, with state (running, asleep, stopped), restarts and URL.",
			InputSchema: obj(map[string]any{}), Annotations: readOnly,
			args: func(map[string]any) ([]string, error) { return []string{"apps"}, nil }},
		{Name: "deploy", Title: "Deploy an app",
			Description: "Deploy a folder (a static site with index.html, a Python app with requirements.txt, a Node app with package.json) or a container image. " +
				"Waits until the release is live or failed and returns the build log. A new app is private: only the deployer can open it until shared. " +
				"Re-deploying an existing name replaces its release with no downtime.",
			InputSchema: obj(map[string]any{
				"path":  str("folder to deploy, absolute or relative to where `haven mcp` runs; leave out for an image"),
				"image": str("container image reference, e.g. nginxinc/nginx-unprivileged:alpine; it runs as an ordinary user on a read-only filesystem and must listen on $PORT or its declared port"),
				"name":  str("app name: lower-case letters, digits and dashes (default: the folder's name; required for an image)"),
				"scratch": map[string]any{"type": "array", "items": map[string]any{"type": "string"},
					"description": "for an image: folders it must write in (e.g. /var/cache/nginx); each gets an empty writable folder on every start"},
			}),
			Annotations: map[string]any{"destructiveHint": false, "idempotentHint": false, "openWorldHint": true},
			args: func(a map[string]any) ([]string, error) {
				path, err := arg(a, "path", false)
				if err != nil {
					return nil, err
				}
				image, err := arg(a, "image", false)
				if err != nil {
					return nil, err
				}
				name, err := arg(a, "name", false)
				if err != nil {
					return nil, err
				}
				if (path == "") == (image == "") {
					return nil, fmt.Errorf("give either path or image")
				}
				cmd := []string{"deploy"}
				if image != "" {
					cmd = append(cmd, "--image", image)
				} else {
					cmd = append(cmd, path)
				}
				if name != "" {
					cmd = append(cmd, "--name", name)
				}
				if raw, ok := a["scratch"].([]any); ok && len(raw) > 0 {
					if image == "" {
						return nil, fmt.Errorf("scratch is only for images")
					}
					var folders []string
					for _, f := range raw {
						s, ok := f.(string)
						if !ok || !strings.HasPrefix(s, "/") || strings.Contains(s, ",") {
							return nil, fmt.Errorf("scratch folders must be absolute paths")
						}
						folders = append(folders, s)
					}
					cmd = append(cmd, "--scratch", strings.Join(folders, ","))
				}
				return cmd, nil
			}},
		{Name: "app_logs", Title: "App logs", Description: "Recent output of an app (its stdout and stderr, and Haven's own lines about starts and crashes). Secret values are redacted.",
			InputSchema: obj(map[string]any{"app": appProp,
				"lines": map[string]any{"type": "integer", "description": "how many recent lines (default 100, at most 1000)"},
				"grep":  str("only lines containing this text"),
				"since": str("only lines from this long ago, e.g. 10m or 2h")}, "app"),
			Annotations: readOnly,
			args: func(a map[string]any) ([]string, error) {
				app, err := appArg(a)
				if err != nil {
					return nil, err
				}
				n, err := intArg(a, "lines", 100, 1, 1000)
				if err != nil {
					return nil, err
				}
				cmd := []string{"logs", app, "-n", strconv.Itoa(n)}
				for _, k := range []string{"grep", "since"} {
					v, err := arg(a, k, false)
					if err != nil {
						return nil, err
					}
					if v != "" {
						cmd = append(cmd, "--"+k, v)
					}
				}
				return cmd, nil
			}},
		{Name: "diagnose", Title: "Why is this app failing",
			Description: "Explains why an app's last deploy failed or why it keeps crashing, from its build log and output: each problem with the log line that shows it and the change that fixes it (a dependency to add, the port to read, a folder to write in, a host to allow, a secret to set). " +
				"Call it after a failed deploy, apply the fix in the code, and deploy again.",
			InputSchema: obj(map[string]any{"app": appProp}, "app"), Annotations: readOnly,
			args: func(a map[string]any) ([]string, error) {
				app, err := appArg(a)
				return []string{"why", app}, err
			}},
		{Name: "app_metrics", Title: "App metrics", Description: "Requests per second, error rate, latency percentiles and SLO status for an app.",
			InputSchema: obj(map[string]any{"app": appProp, "window": str("how far back, e.g. 15m, 1h or 6h (default 1h)")}, "app"),
			Annotations: readOnly,
			args: func(a map[string]any) ([]string, error) {
				app, err := appArg(a)
				if err != nil {
					return nil, err
				}
				w, err := arg(a, "window", false)
				if err != nil {
					return nil, err
				}
				if w == "" {
					w = "1h"
				}
				return []string{"metrics", app, "--window", w}, nil
			}},
		{Name: "access", Title: "Who has access", Description: "Who can open an app, and in which role.",
			InputSchema: obj(map[string]any{"app": appProp}, "app"), Annotations: readOnly,
			args: func(a map[string]any) ([]string, error) {
				app, err := appArg(a)
				return []string{"access", app}, err
			}},
		{Name: "share", Title: "Share an app",
			Description: "Give someone access to an app. WHO is an email (sam@example.com), a whole domain (@example.com), 'anyone' (every signed-in person) or a group (group:eng#member). " +
				"Confirm with the person before sharing beyond the people they named.",
			InputSchema: obj(map[string]any{"app": appProp, "who": str("who to share with"),
				"role": map[string]any{"type": "string", "enum": []string{"viewer", "editor", "owner"}, "description": "default viewer"}}, "app", "who"),
			Annotations: map[string]any{"destructiveHint": false, "idempotentHint": true, "openWorldHint": false},
			args: func(a map[string]any) ([]string, error) {
				app, err := appArg(a)
				if err != nil {
					return nil, err
				}
				who, err := arg(a, "who", true)
				if err != nil {
					return nil, err
				}
				role, err := arg(a, "role", false)
				if err != nil {
					return nil, err
				}
				cmd := []string{"share", app, who}
				if role != "" {
					cmd = append(cmd, "--role", role)
				}
				return cmd, nil
			}},
		{Name: "unshare", Title: "Stop sharing", Description: "Take someone's access to an app away.",
			InputSchema: obj(map[string]any{"app": appProp, "who": str("as given to share")}, "app", "who"),
			Annotations: map[string]any{"destructiveHint": true, "idempotentHint": true, "openWorldHint": false},
			args: func(a map[string]any) ([]string, error) {
				app, err := appArg(a)
				if err != nil {
					return nil, err
				}
				who, err := arg(a, "who", true)
				return []string{"unshare", app, who}, err
			}},
		{Name: "scale", Title: "Scale an app", Description: "Run this many copies of an app, spread over the machines.",
			InputSchema: obj(map[string]any{"app": appProp, "copies": map[string]any{"type": "integer", "minimum": 1, "maximum": 20}}, "app", "copies"),
			Annotations: map[string]any{"destructiveHint": false, "idempotentHint": true, "openWorldHint": false},
			args: func(a map[string]any) ([]string, error) {
				app, err := appArg(a)
				if err != nil {
					return nil, err
				}
				n, err := intArg(a, "copies", 0, 1, 20)
				if err == nil && n == 0 {
					err = fmt.Errorf("copies is required")
				}
				return []string{"scale", app, strconv.Itoa(n)}, err
			}},
		{Name: "delete_app", Title: "Delete an app",
			Description: "Stop an app and delete its releases, data, secrets, logs and sharing. It cannot be undone: only call it when the person asked for this app to be deleted, " +
				"and pass its name again as confirm.",
			InputSchema: obj(map[string]any{"app": appProp, "confirm": str("the app's name again")}, "app", "confirm"),
			Annotations: map[string]any{"destructiveHint": true, "idempotentHint": true, "openWorldHint": false},
			args: func(a map[string]any) ([]string, error) {
				app, err := appArg(a)
				if err != nil {
					return nil, err
				}
				if c, _ := a["confirm"].(string); c != app {
					return nil, fmt.Errorf("confirm must repeat the app's name exactly")
				}
				return []string{"delete", app}, nil
			}},
	}
}

type mcpMsg struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// serveMCP answers MCP requests, one JSON message a line, until in ends.
// Nothing but protocol messages goes to out.
func (c *cli) serveMCP(in io.Reader, out io.Writer) error {
	tools := mcpTools()
	byName := map[string]mcpTool{}
	for _, t := range tools {
		byName[t.Name] = t
	}
	enc := json.NewEncoder(out)
	reply := func(id json.RawMessage, result any) {
		enc.Encode(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
	}
	fail := func(id json.RawMessage, code int, msg string) {
		if len(id) == 0 {
			id = json.RawMessage("null")
		}
		enc.Encode(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": code, "message": msg}})
	}
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var m mcpMsg
		if err := json.Unmarshal(line, &m); err != nil {
			fail(nil, -32700, "parse error")
			continue
		}
		if len(m.ID) == 0 {
			continue // a notification (initialized, cancelled): nothing to answer
		}
		switch m.Method {
		case "initialize":
			var p struct {
				ProtocolVersion string `json:"protocolVersion"`
			}
			json.Unmarshal(m.Params, &p)
			v := mcpProtocol
			if p.ProtocolVersion == "2025-03-26" || p.ProtocolVersion == "2024-11-05" {
				v = p.ProtocolVersion // an older client: speak its version
			}
			reply(m.ID, map[string]any{
				"protocolVersion": v,
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]any{"name": "haven", "title": "Haven", "version": version.Version},
				"instructions": "Haven hosts small web apps: deploy a folder or a container image and get a private HTTPS URL. " +
					"Apps are private to their deployer until shared. Ask before sharing an app beyond the people the user named, and before deleting one.",
			})
		case "ping":
			reply(m.ID, map[string]any{})
		case "tools/list":
			reply(m.ID, map[string]any{"tools": tools})
		case "tools/call":
			var p struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			}
			if err := json.Unmarshal(m.Params, &p); err != nil {
				fail(m.ID, -32602, "bad params")
				continue
			}
			t, ok := byName[p.Name]
			if !ok {
				fail(m.ID, -32602, "no tool named "+p.Name)
				continue
			}
			if p.Arguments == nil {
				p.Arguments = map[string]any{}
			}
			text, isErr := c.runTool(t, p.Arguments)
			reply(m.ID, map[string]any{"content": []any{map[string]any{"type": "text", "text": text}}, "isError": isErr})
		default:
			fail(m.ID, -32601, "method not found: "+m.Method)
		}
	}
	return sc.Err()
}

// runTool runs one tool as a CLI command and returns its output.
func (c *cli) runTool(t mcpTool, a map[string]any) (string, bool) {
	cmd, err := t.args(a)
	if err != nil {
		return "Invalid arguments: " + err.Error(), true
	}
	var buf bytes.Buffer
	sub := *c
	sub.out, sub.err = &buf, &buf
	code := sub.run(cmd)
	text := strings.TrimSpace(buf.String())
	if len(text) > maxToolOutput {
		text = "[earlier output cut]\n" + text[len(text)-maxToolOutput:]
	}
	if text == "" {
		text = "Done."
	}
	if code != 0 && strings.Contains(text, "not signed in") {
		text += "\n\nThe person needs to run `haven login` in a terminal once (or set HAVEN_TOKEN), then try again."
	}
	return text, code != 0
}
