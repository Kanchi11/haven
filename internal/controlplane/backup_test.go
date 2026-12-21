package controlplane

import (
	"bytes"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Kanchi11/haven/internal/backup"
)

// The restore drill: back up a running control plane, restore the archive
// into a new folder, start a control plane there, and check that it holds the
// same apps, release, permissions, decryptable secrets, tokens and audit
// trail, and that a node can serve the app again.
func TestBackupRestoreDrill(t *testing.T) {
	data := t.TempDir()
	s, err := New(testConfig(data))
	if err != nil {
		t.Fatal(err)
	}
	api := httptest.NewServer(s.Handler())
	apiToken = tokenFor(t, s, owner)
	node := startNode(t, s, api.URL, "node-1")
	rel := deploy(t, s, api, "notes", map[string]string{"index.html": "my notes"})
	if code, _ := setSecrets(t, api.URL, apiToken, "notes", map[string]any{"set": map[string]string{"API_KEY": "s3cret"}}); code != 200 {
		t.Fatal("set secret")
	}
	if code := share(t, api, apiToken, "notes", "viewer", "sam@example.com"); code != 200 {
		t.Fatal("share")
	}

	var archive bytes.Buffer // taken while the control plane runs
	m, err := backup.Create(data, &archive)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, f := range m.Files {
		names = append(names, f.Path)
	}
	for _, want := range []string{"state.json", "secrets.json", "artifacts/"} {
		if !strings.Contains(strings.Join(names, " "), want) {
			t.Errorf("backup lacks %s: %v", want, names)
		}
	}
	s.Close()
	api.Close()
	node.stop()

	restored := filepath.Join(t.TempDir(), "restored")
	if _, err := backup.Restore(&archive, restored); err != nil {
		t.Fatal(err)
	}
	s2, err := New(testConfig(restored))
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	api2 := httptest.NewServer(s2.Handler())
	defer api2.Close()

	info := appInfo(t, s2, "notes")
	if info.Current != rel.ID {
		t.Errorf("current release %q, want %q", info.Current, rel.ID)
	}
	if !s2.Can("sam@example.com", "notes", "view") || s2.Can("eve@example.com", "notes", "view") {
		t.Error("permissions not restored")
	}
	vals, err := s2.secretValues("notes")
	if err != nil || vals["API_KEY"] != "s3cret" {
		t.Errorf("secret after restore: %v %v", vals, err)
	}
	if code, _ := call(t, api2, apiToken, "GET", "/v1/apps", nil); code != 200 {
		t.Errorf("the owner's token no longer works: %d", code)
	}
	evs, _ := s2.Audit("notes", 50)
	var actions []string
	for _, e := range evs {
		actions = append(actions, e.Action)
	}
	if !strings.Contains(strings.Join(actions, ","), "deploy.live") {
		t.Errorf("audit trail: %v", actions)
	}
	// A new machine joins the restored control plane and serves the app from
	// the restored artifact.
	startNode(t, s2, api2.URL, "node-2")
	eventually(t, "the app served again", 20*time.Second, func() bool {
		body, err := fetch(t, s2, "notes", "/")
		return err == nil && body == "my notes"
	})
}
