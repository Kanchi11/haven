package store_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/Kanchi11/haven/internal/leader"
	"github.com/Kanchi11/haven/internal/pgtest"
	"github.com/Kanchi11/haven/internal/store"
)

func open(t *testing.T, dsn string) *store.Postgres {
	t.Helper()
	p, err := store.OpenPostgres(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	return p
}

func addApp(name string) func(*store.State) error {
	return func(s *store.State) error {
		s.Apps[name] = &store.App{Name: name, Created: time.Now().UTC()}
		return nil
	}
}

func apps(p *store.Postgres) (names []string) {
	p.View(func(s *store.State) {
		for n := range s.Apps {
			names = append(names, n)
		}
	})
	return
}

func TestPostgresPersistsAndMigratesOnce(t *testing.T) {
	dsn := pgtest.NewDatabase(t)
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for i := 0; i < 4; i++ { // control planes starting together migrate once
		wg.Add(1)
		go func() {
			defer wg.Done()
			p, err := store.OpenPostgres(context.Background(), dsn)
			if err == nil {
				p.Close()
			}
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	a := open(t, dsn)
	if err := a.Update(addApp("notes")); err != nil {
		t.Fatal(err)
	}
	failing := errors.New("no")
	if err := a.Update(func(s *store.State) error { s.Apps["ghost"] = &store.App{}; return failing }); !errors.Is(err, failing) {
		t.Fatal(err)
	}
	b := open(t, dsn)
	if got := apps(b); len(got) != 1 || got[0] != "notes" {
		t.Fatalf("reopened: %v", got)
	}
}

func TestConcurrentWritersConflict(t *testing.T) {
	dsn := pgtest.NewDatabase(t)
	a, b := open(t, dsn), open(t, dsn)
	if err := a.Update(addApp("one")); err != nil {
		t.Fatal(err)
	}
	// b read before a's write: its write must not erase "one".
	if err := b.Update(addApp("two")); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("stale write: %v", err)
	}
	if got := apps(b); len(got) != 1 {
		t.Fatalf("b did not reload: %v", got)
	}
	if err := b.Update(addApp("two")); err != nil { // retry after reload
		t.Fatal(err)
	}
	c := open(t, dsn)
	if got := apps(c); len(got) != 2 {
		t.Fatalf("lost an update: %v", got)
	}
}

// Fencing: a leader whose lease was taken over cannot write, even if it does
// not know yet that it was replaced (a long pause, a network partition).
func TestFencedWritesStopAFormerLeader(t *testing.T) {
	dsn := pgtest.NewDatabase(t)
	old, next := open(t, dsn), open(t, dsn)
	elect := func(p *store.Postgres, holder string) int64 {
		e := &leader.Elector{Pool: p.Pool(), Name: "control-plane", Holder: holder, TTL: 400 * time.Millisecond}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		term, err := e.Campaign(ctx)
		if err != nil {
			t.Fatal(err)
		}
		p.SetFence(store.Fence{Name: "control-plane", Holder: holder, Term: term})
		return term
	}
	t1 := elect(old, "old")
	if err := old.Update(addApp("before")); err != nil {
		t.Fatal(err)
	}
	// "old" stops renewing (paused); its lease runs out and "next" takes over.
	t2 := elect(next, "next")
	if t2 <= t1 {
		t.Fatalf("terms %d then %d", t1, t2)
	}
	if err := next.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := next.Update(addApp("after")); err != nil {
		t.Fatal(err)
	}
	if err := old.Update(addApp("zombie")); !errors.Is(err, store.ErrNotLeader) {
		t.Fatalf("former leader wrote: %v", err)
	}
	if got := apps(open(t, dsn)); len(got) != 2 {
		t.Fatalf("state: %v", got)
	}
}
