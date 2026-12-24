package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type mcpReply struct {
	ID     int             `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// session sends the messages to serveMCP and returns its replies by id.
func session(t *testing.T, c *cli, msgs ...any) map[int]mcpReply {
	t.Helper()
	var in, out bytes.Buffer
	for _, m := range msgs {
		b, _ := json.Marshal(m)
		in.Write(append(b, '\n'))
	}
	if err := c.serveMCP(&in, &out); err != nil {
		t.Fatal(err)
	}
	replies := map[int]mcpReply{}
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		var r mcpReply
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatalf("not JSON on stdout: %q", line)
		}
		replies[r.ID] = r
	}
	return replies
}

func call(id int, tool string, args map[string]any) map[string]any {
	return map[string]any{"jsonrpc": "2.0", "id": id, "method": "tools/call", "params": map[string]any{"name": tool, "arguments": args}}
}

func toolText(t *testing.T, r mcpReply) (string, bool) {
	t.Helper()
	var res struct {
		Content []struct{ Text string } `json:"content"`
		IsError bool                    `json:"isError"`
	}
	if r.Error != nil || json.Unmarshal(r.Result, &res) != nil || len(res.Content) != 1 {
		t.Fatalf("bad tool result: %+v %s", r.Error, r.Result)
	}
	return res.Content[0].Text, res.IsError
}

// An agent deploys a site, lists it, reads its logs and shares it, all
// over MCP, and the guards hold.
func TestMCPServer(t *testing.T) {
	c, _, _ := newCLI(t)
	site := filepath.Join(t.TempDir(), "brief")
	os.MkdirAll(site, 0o755)
	os.WriteFile(filepath.Join(site, "index.html"), []byte("<h1>made by an agent</h1>"), 0o644)

	r := session(t, c,
		map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "test"}}},
		map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"},
		map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/list"},
		call(3, "deploy", map[string]any{"path": site}),
		call(4, "list_apps", nil),
		call(5, "app_logs", map[string]any{"app": "brief", "lines": 20}),
		call(6, "share", map[string]any{"app": "brief", "who": "sam@example.com"}),
		call(7, "access", map[string]any{"app": "brief"}),
		call(8, "share", map[string]any{"app": "brief", "who": "--role=owner"}),
		call(9, "delete_app", map[string]any{"app": "brief", "confirm": "brie"}),
		call(10, "deploy", map[string]any{"path": site, "image": "nginx"}),
		call(11, "scale", map[string]any{"app": "brief", "copies": 2.5}),
		map[string]any{"jsonrpc": "2.0", "id": 12, "method": "resources/list"},
	)

	var init struct {
		ProtocolVersion string `json:"protocolVersion"`
		ServerInfo      struct{ Name string }
	}
	json.Unmarshal(r[1].Result, &init)
	if init.ProtocolVersion != mcpProtocol || init.ServerInfo.Name != "haven" {
		t.Fatalf("initialize: %s", r[1].Result)
	}
	var list struct{ Tools []mcpTool }
	json.Unmarshal(r[2].Result, &list)
	if len(list.Tools) != len(mcpTools()) {
		t.Fatalf("%d tools listed", len(list.Tools))
	}

	want := map[int]struct {
		text  string
		isErr bool
	}{
		3:  {"Done. Open", false},
		4:  {"brief", false},
		5:  {"starting release", false},
		6:  {"sam@example.com", false},
		7:  {"sam@example.com", false},
		8:  {"may not start with '-'", true},
		9:  {"confirm must repeat", true},
		10: {"either path or image", true},
		11: {"whole number", true},
	}
	for id, w := range want {
		text, isErr := toolText(t, r[id])
		if !strings.Contains(text, w.text) || isErr != w.isErr {
			t.Errorf("call %d: error=%v %q; want error=%v and %q", id, isErr, text, w.isErr, w.text)
		}
	}
	if r[12].Error == nil || r[12].Error.Code != -32601 {
		t.Errorf("unknown method: %+v", r[12])
	}
}

func TestMCPSignedOut(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error":"sign in first"}`, http.StatusUnauthorized)
	}))
	defer srv.Close()
	c, _, _ := cliFor(t, srv.URL)
	r := session(t, c, call(1, "list_apps", nil))
	if text, isErr := toolText(t, r[1]); !isErr || !strings.Contains(text, "haven login") {
		t.Fatalf("signed out: error=%v %q", isErr, text)
	}
}
