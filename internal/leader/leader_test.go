package leader_test

import (
	"context"
	"testing"
	"time"

	"github.com/Kanchi11/haven/internal/leader"
	"github.com/Kanchi11/haven/internal/pgtest"
	"github.com/Kanchi11/haven/internal/store"
)

func electors(t *testing.T, ttl time.Duration) (*leader.Elector, *leader.Elector) {
	dsn := pgtest.NewDatabase(t)
	p, err := store.OpenPostgres(context.Background(), dsn) // applies the migrations
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	mk := func(h string) *leader.Elector {
		return &leader.Elector{Pool: p.Pool(), Name: "control-plane", Holder: h, TTL: ttl}
	}
	return mk("a"), mk("b")
}

func TestOneLeaderAndTakeoverAfterExpiry(t *testing.T) {
	a, b := electors(t, 600*time.Millisecond)
	ctx := context.Background()
	t1, ok, err := a.TryAcquire(ctx)
	if !ok || err != nil {
		t.Fatal("a could not lead", err)
	}
	if _, ok, _ := b.TryAcquire(ctx); ok {
		t.Fatal("two leaders")
	}
	start := time.Now()
	t2, err := b.Campaign(ctx) // a never renews
	if err != nil || t2 != t1+1 {
		t.Fatalf("term %d after %d: %v", t2, t1, err)
	}
	if d := time.Since(start); d < 300*time.Millisecond {
		t.Fatalf("took over after %v, before the lease ran out", d)
	}
}

func TestHoldRenewsAndResignHandsOver(t *testing.T) {
	a, b := electors(t, 450*time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	term, err := a.Campaign(ctx)
	if err != nil {
		t.Fatal(err)
	}
	lost := a.Hold(ctx, term)
	time.Sleep(1500 * time.Millisecond) // more than three lease lengths
	if _, ok, _ := b.TryAcquire(ctx); ok {
		t.Fatal("lease lapsed while being renewed")
	}
	select {
	case <-lost:
		t.Fatal("reported lost while renewing")
	default:
	}
	cancel() // stop renewing, then resign
	if err := a.Resign(context.Background(), term); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if _, ok, err := b.TryAcquire(context.Background()); !ok || err != nil {
		t.Fatalf("no immediate handover after resigning: %v", err)
	}
	if time.Since(start) > 200*time.Millisecond {
		t.Fatal("handover waited for expiry")
	}
}

func TestHoldNoticesLoss(t *testing.T) {
	a, b := electors(t, 300*time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	term, _ := a.Campaign(ctx)
	// Simulate a too-long pause: the lease expires and b takes it before a
	// renews again.
	if _, err := a.Pool.Exec(ctx, `UPDATE haven_leader SET expires = now() - interval '1 second'`); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := b.TryAcquire(ctx); !ok {
		t.Fatal("b could not take the expired lease")
	}
	select {
	case <-a.Hold(ctx, term):
	case <-time.After(2 * time.Second):
		t.Fatal("a did not notice it lost the lease")
	}
}
