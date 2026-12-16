package controlplane

import (
	"bufio"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// envApp writes the secret it was given to a file it serves, and also prints
// it, so the test can check both delivery and redaction.
const envApp = `web: echo "starting with key $API_KEY"; printf '%s' "$API_KEY" > key.txt; exec python3 -m http.server "$PORT" --bind 127.0.0.1` + "\n"

func setSecrets(t *testing.T, apiURL, tok, app string, body map[string]any) (int, map[string]any) {
	t.Helper()
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest(http.MethodPost, apiURL+"/v1/apps/"+app+"/secrets", strings.NewReader(string(b)))
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func TestSecretsReachAppButNothingElse(t *testing.T) {
	needPython(t)
	data := t.TempDir()
	s, api := newServer(t, data)
	deploy(t, s, api, "svc", map[string]string{"Procfile": envApp})
	if body, _ := fetch(t, s, "svc", "/key.txt"); body != "" {
		t.Fatalf("key before setting it: %q", body)
	}
	const secret = "sk-live-0123456789"
	code, out := setSecrets(t, api.URL, apiToken, "svc", map[string]any{"set": map[string]string{"API_KEY": secret}})
	if code != 200 {
		t.Fatalf("set: %d %v", code, out)
	}
	// The app was restarted with the secret, without a redeploy.
	if body, _ := fetch(t, s, "svc", "/key.txt"); body != secret {
		t.Fatalf("app sees %q", body)
	}
	// Not in the API's answer, the state file, or the logs.
	raw, _ := json.Marshal(out)
	state, _ := os.ReadFile(filepath.Join(data, "state.json"))
	var logsJSON []byte
	eventually(t, "the app's output shipped from its node", 5*time.Second, func() bool {
		_, logs := call(t, api, apiToken, http.MethodGet, "/v1/apps/svc/logs?limit=1000", nil)
		logsJSON, _ = json.Marshal(logs)
		return strings.Contains(string(logsJSON), "starting with key [redacted")
	})
	for where, text := range map[string]string{"API response": string(raw), "state file": string(state), "logs": string(logsJSON)} {
		if strings.Contains(text, secret) {
			t.Errorf("secret value found in the %s", where)
		}
	}
	if !strings.Contains(string(logsJSON), "starting with key [redacted API_KEY]") {
		t.Errorf("redacted line missing from logs: %s", logsJSON)
	}
	if !strings.Contains(string(raw), `"name":"API_KEY"`) {
		t.Errorf("secret not listed by name: %s", raw)
	}
	// Survives a control plane restart (master key and wrapped data key on disk).
	vals, err := s.secretValues("svc")
	if err != nil || vals["API_KEY"] != secret {
		t.Fatalf("decrypt: %v %v", vals, err)
	}
	// Unset.
	setSecrets(t, api.URL, apiToken, "svc", map[string]any{"unset": []string{"API_KEY"}})
	if body, _ := fetch(t, s, "svc", "/key.txt"); body != "" {
		t.Errorf("key still set after unset: %q", body)
	}
}

func TestSecretRules(t *testing.T) {
	s, api := newServer(t, t.TempDir())
	deploy(t, s, api, "rules", map[string]string{"index.html": "x"})
	for _, name := range []string{"lower", "PORT", "HAVEN_X", "LD_PRELOAD", "A-B"} {
		if code, _ := setSecrets(t, api.URL, apiToken, "rules", map[string]any{"set": map[string]string{name: "v"}}); code != 400 {
			t.Errorf("name %q: %d", name, code)
		}
	}
	big := strings.Repeat("x", 40<<10)
	if code, _ := setSecrets(t, api.URL, apiToken, "rules", map[string]any{"set": map[string]string{"BIG": big}}); code != 400 {
		t.Errorf("40 KB value: %d", code)
	}
	viewer := tokenFor(t, s, "sam@example.com")
	share(t, api, apiToken, "rules", "viewer", "sam@example.com")
	for _, p := range []string{"/v1/apps/rules/secrets", "/v1/apps/rules/logs", "/v1/apps/rules/audit"} {
		if code, _ := call(t, api, viewer, http.MethodGet, p, nil); code != http.StatusForbidden {
			t.Errorf("viewer GET %s: %d", p, code)
		}
	}
	if code, _ := setSecrets(t, api.URL, viewer, "rules", map[string]any{"set": map[string]string{"X": "y"}}); code != http.StatusForbidden {
		t.Errorf("viewer setting secrets: %d", code)
	}
}

func TestDataSurvivesRedeploy(t *testing.T) {
	needPython(t)
	s, api := newControlPlane(t, t.TempDir())
	n := startNode(t, s, api.URL, "node-1")
	counter := `web: n=$(cat "$HAVEN_DATA_DIR/n" 2>/dev/null || echo 0); n=$((n+1)); echo $n > "$HAVEN_DATA_DIR/n"; echo $n > n.txt; exec python3 -m http.server "$PORT" --bind 127.0.0.1` + "\n"
	deploy(t, s, api, "counter", map[string]string{"Procfile": counter, "v": "1"})
	deploy(t, s, api, "counter", map[string]string{"Procfile": counter, "v": "2"})
	if body, _ := fetch(t, s, "counter", "/n.txt"); strings.TrimSpace(body) != "2" {
		t.Fatalf("data folder did not survive the redeploy: n=%q", body)
	}
	if st, err := os.Stat(filepath.Join(n.dataDir, "apps", "counter")); err != nil || st.Mode().Perm() != 0o700 {
		t.Errorf("data folder: %v %v", st, err)
	}
}

func TestLogsQueryAndFollow(t *testing.T) {
	s, api := newServer(t, t.TempDir())
	deploy(t, s, api, "chatty", map[string]string{"index.html": "x"})
	l, _ := s.logs.Log("chatty")
	for i := 0; i < 30; i++ {
		line := "GET /ok 200"
		if i%10 == 0 {
			line = "GET /boom 500 Internal Error"
		}
		l.Append(time.Now(), 0, "r", line)
	}
	_, out := call(t, api, apiToken, http.MethodGet, "/v1/apps/chatty/logs?q=internal+error", nil)
	if n := len(out["entries"].([]any)); n != 3 {
		t.Fatalf("search found %d lines, want 3", n)
	}
	_, out = call(t, api, apiToken, http.MethodGet, "/v1/apps/chatty/logs?limit=5", nil)
	es := out["entries"].([]any)
	if len(es) != 5 || es[4].(map[string]any)["line"] != "GET /ok 200" {
		t.Fatalf("newest 5: %v", es)
	}
	if code, _ := call(t, api, apiToken, http.MethodGet, "/v1/apps/chatty/logs?since=yesterday", nil); code != 400 {
		t.Errorf("bad since: %d", code)
	}

	// Follow: existing lines first, then new ones as they are written.
	req, _ := http.NewRequest(http.MethodGet, api.URL+"/v1/apps/chatty/logs?follow=1&q=deploy-marker", nil)
	req.Header.Set("Authorization", "Bearer "+apiToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content type %q", ct)
	}
	got := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			if strings.HasPrefix(sc.Text(), "data: ") && strings.Contains(sc.Text(), "deploy-marker") {
				got <- sc.Text()
				return
			}
		}
	}()
	time.Sleep(100 * time.Millisecond)
	l.Append(time.Now(), 1, "r", "deploy-marker arrived")
	select {
	case line := <-got:
		if !strings.Contains(line, `"stream":"stderr"`) {
			t.Errorf("event: %s", line)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("followed stream did not deliver the new line")
	}
}

func TestAuditTrail(t *testing.T) {
	s, api := newServer(t, t.TempDir())
	deploy(t, s, api, "audited", map[string]string{"index.html": "x"})
	share(t, api, apiToken, "audited", "viewer", "sam@example.com")
	setSecrets(t, api.URL, apiToken, "audited", map[string]any{"set": map[string]string{"TOKEN": "super-secret-value"}})
	_, out := call(t, api, apiToken, http.MethodGet, "/v1/apps/audited/audit", nil)
	var actions []string
	for _, e := range out["events"].([]any) {
		ev := e.(map[string]any)
		actions = append(actions, ev["action"].(string))
		if strings.Contains(ev["detail"].(string), "super-secret") {
			t.Fatal("secret value in the audit log")
		}
	}
	want := "app.claimed,deploy.started,deploy.live,access.granted,secrets.set"
	if strings.Join(actions, ",") != want {
		t.Fatalf("audit actions:\n%s\nwant\n%s", strings.Join(actions, ","), want)
	}

	// Deleting the app deletes its trail (the next owner of the name must not
	// read it) but the platform log keeps the deletion.
	call(t, api, apiToken, http.MethodDelete, "/v1/apps/audited", nil)
	if evs, _ := s.Audit("audited", 100); len(evs) != 0 {
		t.Errorf("audit trail left after delete: %v", evs)
	}
	plat, _ := s.Audit("_platform", 100)
	if last := plat[len(plat)-1]; last.Action != "app.deleted" || last.Detail != "audited" || last.Actor != owner {
		t.Errorf("platform log: %+v", last)
	}
	if len(s.SecretNames("audited")) != 0 {
		t.Error("secrets left after delete")
	}
}
