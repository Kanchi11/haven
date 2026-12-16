package controlplane

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Kanchi11/haven/internal/agentapi"
	"github.com/Kanchi11/haven/internal/logstore"
	"github.com/Kanchi11/haven/internal/store"
)

func appInfo(t *testing.T, s *Server, app string) AppInfo {
	t.Helper()
	info, err := s.App(app)
	if err != nil {
		t.Fatal(err)
	}
	return info
}

func TestNodeDeathMovesApps(t *testing.T) {
	s, api := newControlPlane(t, t.TempDir())
	nodes := map[string]*testNode{
		"node-a": startNode(t, s, api.URL, "node-a"),
		"node-b": startNode(t, s, api.URL, "node-b"),
	}
	rel := deploy(t, s, api, "mover", map[string]string{"index.html": "moved fine"})
	if rel.Status != "live" {
		t.Fatalf("deploy: %s %s", rel.Status, rel.Error)
	}
	first := appInfo(t, s, "mover").Instances[0].Node

	nodes[first].crash() // the machine dies, and its app with it; no goodbye
	eventually(t, "the app running and served from the other node", 10*time.Second, func() bool {
		info := appInfo(t, s, "mover")
		if len(info.Instances) != 1 || info.Instances[0].Node == first || info.Instances[0].State != agentapi.Ready {
			return false
		}
		body, err := fetch(t, s, "mover", "/")
		return err == nil && body == "moved fine"
	})
	for _, n := range s.Nodes() {
		if n.Name == first && n.Alive {
			t.Errorf("dead node %s still listed alive", first)
		}
	}
	plat, _ := s.Audit("_platform", 100)
	found := false
	for _, ev := range plat {
		found = found || (ev.Action == "node.lost" && strings.Contains(ev.Detail, first))
	}
	if !found {
		t.Error("node loss not in the platform audit log")
	}
}

func TestPlannedShutdownMovesAppsWithoutWaitingForTheLease(t *testing.T) {
	cfg := testConfig(t.TempDir())
	cfg.LeaseTTL = time.Minute // long: only the goodbye can explain a quick move
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	api := httptest.NewServer(s.Handler())
	t.Cleanup(func() { api.Close(); s.Close() })
	apiToken = tokenFor(t, s, owner)
	nodes := map[string]*testNode{"node-a": startNode(t, s, api.URL, "node-a"), "node-b": startNode(t, s, api.URL, "node-b")}
	deploy(t, s, api, "polite", map[string]string{"index.html": "x"})
	first := appInfo(t, s, "polite").Instances[0].Node
	nodes[first].stop() // Ctrl-C: a planned shutdown
	eventually(t, "the app moved well before the one-minute lease", 5*time.Second, func() bool {
		info := appInfo(t, s, "polite")
		return len(info.Instances) == 1 && info.Instances[0].Node != first && info.Running
	})
}

func TestReplicasSpreadAcrossNodes(t *testing.T) {
	s, api := newControlPlane(t, t.TempDir())
	startNode(t, s, api.URL, "node-a")
	startNode(t, s, api.URL, "node-b")
	deploy(t, s, api, "wide", map[string]string{"index.html": "x"})
	code, _ := call(t, api, apiToken, http.MethodPost, "/v1/apps/wide/scale", jsonBody(map[string]int{"replicas": 2}))
	if code != 200 {
		t.Fatalf("scale: %d", code)
	}
	eventually(t, "two ready copies, one per node, both routed", 10*time.Second, func() bool {
		info := appInfo(t, s, "wide")
		nodes := map[string]bool{}
		for _, in := range info.Instances {
			if in.State == agentapi.Ready {
				nodes[in.Node] = true
			}
		}
		r, _ := s.Routes()
		return len(nodes) == 2 && len(r[s.Host("wide")]) == 2
	})
	call(t, api, apiToken, http.MethodPost, "/v1/apps/wide/scale", jsonBody(map[string]int{"replicas": 1}))
	eventually(t, "back to one copy", 10*time.Second, func() bool {
		r, _ := s.Routes()
		return len(appInfo(t, s, "wide").Instances) == 1 && len(r[s.Host("wide")]) == 1
	})
	for _, n := range []int{0, MaxReplicas + 1} {
		if code, _ := call(t, api, apiToken, http.MethodPost, "/v1/apps/wide/scale", jsonBody(map[string]int{"replicas": n})); code != 400 {
			t.Errorf("replicas=%d: %d", n, code)
		}
	}
}

func TestPlacementRules(t *testing.T) {
	s := &Server{nodes: map[string]*node{}, placements: map[string]*placement{}}
	add := func(name string, capacity int, alive bool) {
		s.nodes[name] = &node{name: name, capacityMB: capacity, alive: alive}
	}
	place := func(app, n string, mem int) {
		id := app + "-" + n + "-" + hex8()
		s.placements[id] = &placement{id: id, app: app, node: n, memMB: mem}
	}
	add("big", 4096, true)
	add("small", 1024, true)
	add("dead", 8192, false)
	place("other", "small", 512)

	// Best fit: the node left with the least room after placing.
	if n := s.pickNodeLocked("web", 256); n.name != "small" {
		t.Errorf("best fit chose %s, want small", n.name)
	}
	// Spreading beats packing: a second copy of web avoids the node with the first.
	place("web", "small", 256)
	if n := s.pickNodeLocked("web", 256); n.name != "big" {
		t.Errorf("second copy went to %s, want big", n.name)
	}
	// Dead nodes and full nodes are never chosen.
	if n := s.pickNodeLocked("huge", 4000); n.name != "big" {
		t.Errorf("4000 MB went to %s", n.name)
	}
	if n := s.pickNodeLocked("huge", 5000); n != nil {
		t.Errorf("5000 MB placed on %s, which has no room (and dead nodes must not count)", n.name)
	}
}

func TestUnschedulableIsReported(t *testing.T) {
	s, api := newControlPlane(t, t.TempDir()) // no nodes at all
	code, out := upload(t, api, "homeless", pack(t, map[string]string{"index.html": "x"}))
	if code != http.StatusAccepted {
		t.Fatal(code, out)
	}
	eventually(t, "the app reported as unschedulable", 5*time.Second, func() bool {
		return appInfo(t, s, "homeless").Unschedulable != ""
	})
	// A node arriving later gets it.
	startNode(t, s, api.URL, "late-node")
	eventually(t, "placed once a node appears", 10*time.Second, func() bool {
		info := appInfo(t, s, "homeless")
		return info.Running && info.Unschedulable == ""
	})
}

func TestEachTokenOnlyOpensItsOwnDoors(t *testing.T) {
	s, api := newServer(t, t.TempDir())
	deploy(t, s, api, "doors", map[string]string{"index.html": "x"})
	nodeTok, internal := s.secrets.NodeToken, s.secrets.InternalToken
	hb := jsonBody(agentapi.Heartbeat{Addr: "127.0.0.1", CapacityMB: 1})

	for name, tok := range map[string]string{"user": apiToken, "router": internal, "none": ""} {
		if code, _ := call(t, api, tok, http.MethodPost, "/v1/nodes/x/heartbeat", hb); code != http.StatusUnauthorized {
			t.Errorf("%s token sent a heartbeat: %d", name, code)
		}
		if code, _ := call(t, api, tok, http.MethodGet, "/v1/nodes/x/assignments", nil); code != http.StatusUnauthorized {
			t.Errorf("%s token read assignments (they contain secrets): %d", name, code)
		}
	}
	for _, p := range []string{"/v1/apps", "/v1/routes", "/v1/whoami"} {
		if code, _ := call(t, api, nodeTok, http.MethodGet, p, nil); code != http.StatusUnauthorized {
			t.Errorf("node token on %s: %d", p, code)
		}
	}
	if code, _ := call(t, api, nodeTok, http.MethodPost, "/v1/nodes/Bad_Name/heartbeat", hb); code != http.StatusBadRequest {
		t.Errorf("bad node name: %d", code)
	}
	if code, _ := call(t, api, nodeTok, http.MethodGet, "/v1/artifacts/../../state.json", nil); code == http.StatusOK {
		t.Error("artifact path traversal")
	}

	// A node may only write logs for apps placed on it.
	forged := agentapi.LogBatch{Lines: []agentapi.LogLine{{App: "doors", Release: "x", Time: time.Now(), Line: "forged"}}}
	b, _ := json.Marshal(forged)
	call(t, api, nodeTok, http.MethodPost, "/v1/nodes/intruder/logs", strings.NewReader(string(b)))
	l, _ := s.logs.Log("doors")
	es, _, _ := l.Read(logQ())
	for _, e := range es {
		if e.Line == "forged" {
			t.Fatal("a node wrote logs for an app it does not run")
		}
	}
}

func logQ() logstore.Query { return logstore.Query{Limit: 1000} }

func TestReleasesFromBeforeArtifactsAreMigrated(t *testing.T) {
	data := t.TempDir()
	s1, api1 := newServer(t, data)
	deploy(t, s1, api1, "old", map[string]string{"index.html": "from M4"})
	// Pretend the release predates artifacts.
	s1.setRelease(appInfo(t, s1, "old").Current, func(r *store.Release) { r.Artifact = "" })
	s1.Close()
	api1.Close()

	s2, api2 := newControlPlane(t, data)
	if r, _ := s2.Release("old", appInfo(t, s2, "old").Current); r.Artifact == "" {
		t.Fatal("no artifact packed on start")
	}
	startNode(t, s2, api2.URL, "node-2")
	eventually(t, "the old release running on a node", 10*time.Second, func() bool {
		body, err := fetch(t, s2, "old", "/")
		return err == nil && body == "from M4"
	})
}
