package controlplane

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Kanchi11/haven/internal/pgtest"
	"github.com/Kanchi11/haven/internal/store"
)

// A control plane on another machine (its own, empty data folder) takes over
// from the same Postgres: it knows the apps and serves their artifacts to a
// new node from shared storage.
func TestTakeoverOnAnotherMachine(t *testing.T) {
	dsn := pgtest.NewDatabase(t)
	open := func() *store.Postgres {
		pg, err := store.OpenPostgres(context.Background(), dsn)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(pg.Close)
		return pg
	}

	pgA := open()
	cfgA := testConfig(t.TempDir())
	cfgA.Store, cfgA.Blobs = pgA, pgA
	a, err := New(cfgA)
	if err != nil {
		t.Fatal(err)
	}
	apiA := httptest.NewServer(a.Handler())
	apiToken = tokenFor(t, a, owner)
	nodeA := startNode(t, a, apiA.URL, "node-a")
	rel := deploy(t, a, apiA, "notes", map[string]string{"index.html": "shared notes"})
	a.Close()
	apiA.Close()
	nodeA.stop()

	pgB := open()
	cfgB := testConfig(t.TempDir()) // nothing on this disk
	cfgB.Store, cfgB.Blobs = pgB, pgB
	b, err := New(cfgB)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	apiB := httptest.NewServer(b.Handler())
	defer apiB.Close()
	if info := appInfo(t, b, "notes"); info.Current != rel.ID {
		t.Fatalf("current %q, want %q", info.Current, rel.ID)
	}
	startNode(t, b, apiB.URL, "node-b")
	eventually(t, "the app served from the other machine", 20*time.Second, func() bool {
		body, err := fetch(t, b, "notes", "/")
		return err == nil && body == "shared notes"
	})
}
