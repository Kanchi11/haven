package controlplane

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// sleepyServer is a cluster whose apps sleep after one quiet second.
func sleepyServer(t *testing.T, after time.Duration) (*Server, *httptest.Server) {
	t.Helper()
	cfg := testConfig(t.TempDir())
	cfg.SleepAfter = after
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	api := httptest.NewServer(s.Handler())
	t.Cleanup(func() { api.Close(); s.Close() })
	apiToken = tokenFor(t, s, owner)
	startNode(t, s, api.URL, "node-1")
	return s, api
}

func auditActions(t *testing.T, s *Server, app string) string {
	evs, _ := s.Audit(app, 100)
	var a []string
	for _, e := range evs {
		a = append(a, e.Action)
	}
	return strings.Join(a, ",")
}

func TestIdleAppSleepsAndWakes(t *testing.T) {
	s, api := sleepyServer(t, time.Second)
	deploy(t, s, api, "napper", map[string]string{"index.html": "awake"})
	eventually(t, "asleep with no copies and no route, but listed as asleep", 5*time.Second, func() bool {
		info := appInfo(t, s, "napper")
		r, _ := s.Routes()
		return info.Asleep && len(info.Instances) == 0 && len(r[s.Host("napper")]) == 0 &&
			strings.Join(s.AsleepHosts(), ",") == s.Host("napper")
	})
	internal := s.secrets.InternalToken
	if code, _ := call(t, api, internal, http.MethodPost, "/v1/wake", jsonBody(map[string]string{"host": "napper.localhost:8080"})); code != 200 {
		t.Fatalf("wake: %d", code)
	}
	eventually(t, "running and routed again", 10*time.Second, func() bool {
		body, err := fetch(t, s, "napper", "/")
		return err == nil && body == "awake" && !appInfo(t, s, "napper").Asleep
	})
	s.noteColdStarts(func() map[string][]string { r, _ := s.Routes(); return r }())
	if got := auditActions(t, s, "napper"); !strings.Contains(got, "app.slept,app.woke,app.ready") {
		t.Errorf("audit: %s", got)
	}
}

func TestTrafficKeepsAnAppAwake(t *testing.T) {
	s, api := sleepyServer(t, time.Second)
	deploy(t, s, api, "busy", map[string]string{"index.html": "x"})
	internal := s.secrets.InternalToken
	for i := 0; i < 8; i++ { // 2.4 s of steady traffic, well past the 1 s idle period
		call(t, api, internal, http.MethodPost, "/v1/activity", jsonBody(map[string][]string{"hosts": {"busy.localhost"}}))
		time.Sleep(300 * time.Millisecond)
		if appInfo(t, s, "busy").Asleep {
			t.Fatal("put to sleep while it had traffic")
		}
	}
}

func TestRestartDoesNotPutEverythingToSleep(t *testing.T) {
	data := t.TempDir()
	cfg := testConfig(data)
	cfg.SleepAfter = 2 * time.Second
	s1, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	api1 := httptest.NewServer(s1.Handler())
	apiToken = tokenFor(t, s1, owner)
	n := startNode(t, s1, api1.URL, "node-1")
	deploy(t, s1, api1, "steady", map[string]string{"index.html": "x"})
	s1.Close()
	api1.Close()
	n.stop()

	time.Sleep(2500 * time.Millisecond) // longer than the idle period, with nobody watching
	s2, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	time.Sleep(time.Second)
	s2.sleepIdle()
	if appInfo(t, s2, "steady").Asleep {
		t.Fatal("a restart put an app to sleep for silence the control plane never observed")
	}
}

func TestSecretsAndDeploysWhileAsleep(t *testing.T) {
	needPython(t)
	s, api := sleepyServer(t, time.Second)
	deploy(t, s, api, "dozer", map[string]string{"Procfile": envApp})
	eventually(t, "asleep", 5*time.Second, func() bool { return appInfo(t, s, "dozer").Asleep })

	// Setting a secret must not hang waiting for copies of a sleeping app.
	start := time.Now()
	if code, out := setSecrets(t, api.URL, apiToken, "dozer", map[string]any{"set": map[string]string{"API_KEY": "while-asleep"}}); code != 200 {
		t.Fatalf("set while asleep: %d %v", code, out)
	}
	if time.Since(start) > 3*time.Second {
		t.Fatal("setting a secret on a sleeping app waited for it")
	}
	// A deploy wakes it, and the new copy has the new secret.
	rel := deploy(t, s, api, "dozer", map[string]string{"Procfile": envApp, "v": "2"})
	if rel.Status != "live" {
		t.Fatalf("deploy while asleep: %s %s", rel.Status, rel.Error)
	}
	if body, _ := fetch(t, s, "dozer", "/key.txt"); body != "while-asleep" {
		t.Fatalf("key after waking: %q", body)
	}
}

func TestSleepControls(t *testing.T) {
	s, api := sleepyServer(t, time.Hour)
	deploy(t, s, api, "ctl", map[string]string{"index.html": "x"})
	post := func(after string) int {
		code, _ := call(t, api, apiToken, http.MethodPost, "/v1/apps/ctl/sleep", jsonBody(map[string]string{"after": after}))
		return code
	}
	if post("now") != 200 || !appInfo(t, s, "ctl").Asleep {
		t.Fatal("sleep now")
	}
	if code, _ := call(t, api, apiToken, http.MethodPost, "/v1/apps/ctl/wake", jsonBody(map[string]string{})); code != 200 {
		t.Fatal("wake")
	}
	eventually(t, "awake", 10*time.Second, func() bool { return appInfo(t, s, "ctl").Running })
	if post("never") != 200 || appInfo(t, s, "ctl").SleepAfter != "never" {
		t.Errorf("never: %s", appInfo(t, s, "ctl").SleepAfter)
	}
	if post("30m") != 200 || appInfo(t, s, "ctl").SleepAfter != "30m0s" {
		t.Errorf("30m: %s", appInfo(t, s, "ctl").SleepAfter)
	}
	for _, bad := range []string{"soon", "1s", "9999h", ""} {
		if post(bad) != 400 {
			t.Errorf("after=%q accepted", bad)
		}
	}
	viewer := tokenFor(t, s, "sam@example.com")
	share(t, api, apiToken, "ctl", "viewer", "sam@example.com")
	if code, _ := call(t, api, viewer, http.MethodPost, "/v1/apps/ctl/sleep", jsonBody(map[string]string{"after": "now"})); code != 403 {
		t.Errorf("viewer put the app to sleep: %d", code)
	}
	for _, p := range []string{"/v1/activity", "/v1/wake"} {
		if code, _ := call(t, api, apiToken, http.MethodPost, p, jsonBody(map[string]any{})); code != 401 {
			t.Errorf("user token on %s: %d", p, code)
		}
	}
}

func TestNeverSleepingApp(t *testing.T) {
	s, api := sleepyServer(t, time.Second)
	deploy(t, s, api, "always", map[string]string{"index.html": "x"})
	call(t, api, apiToken, http.MethodPost, "/v1/apps/always/sleep", jsonBody(map[string]string{"after": "never"}))
	time.Sleep(2 * time.Second)
	if appInfo(t, s, "always").Asleep {
		t.Fatal("an app set to never sleep fell asleep")
	}
}
