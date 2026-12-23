package jobs

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/Kanchi11/haven/internal/pgtest"
	"github.com/Kanchi11/haven/internal/store"
	"github.com/jackc/pgx/v5/pgxpool"
)

// each runs a test against both queues. Postgres needs HAVEN_TEST_POSTGRES.
func each(t *testing.T, test func(t *testing.T, q Queue, wait func(time.Duration))) {
	t.Run("memory", func(t *testing.T) {
		clock := time.Now()
		var mu sync.Mutex
		m := NewMemory()
		m.Now = func() time.Time { mu.Lock(); defer mu.Unlock(); return clock }
		test(t, m, func(d time.Duration) { mu.Lock(); clock = clock.Add(d); mu.Unlock() })
	})
	t.Run("postgres", func(t *testing.T) {
		dsn := pgtest.NewDatabase(t)
		pool, err := pgxpool.New(context.Background(), dsn)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(pool.Close)
		if err := store.Migrate(context.Background(), pool); err != nil {
			t.Fatal(err)
		}
		test(t, NewPostgres(pool), func(d time.Duration) {
			// Postgres keeps its own clock: move the queue's times back instead.
			if _, err := pool.Exec(context.Background(),
				`UPDATE haven_jobs SET run_at = run_at - $1::interval, locked_until = locked_until - $1::interval`, d); err != nil {
				t.Fatal(err)
			}
		})
	})
}

var ctx = context.Background()

func TestClaimCompleteInOrder(t *testing.T) {
	each(t, func(t *testing.T, q Queue, _ func(time.Duration)) {
		a, _ := q.Enqueue(ctx, "deploy", map[string]string{"app": "a"}, 0)
		b, _ := q.Enqueue(ctx, "deploy", map[string]string{"app": "b"}, 0)
		q.Enqueue(ctx, "other", 1, 0)
		j, err := q.Claim(ctx, []string{"deploy"}, time.Minute)
		if err != nil || j == nil || j.ID != a || string(j.Payload) == "" || j.Attempts != 1 {
			t.Fatalf("first claim %+v %v", j, err)
		}
		j2, _ := q.Claim(ctx, []string{"deploy"}, time.Minute)
		if j2 == nil || j2.ID != b {
			t.Fatalf("second claim %+v, want job %d", j2, b)
		}
		if j3, _ := q.Claim(ctx, []string{"deploy"}, time.Minute); j3 != nil {
			t.Fatalf("claimed a held job: %+v", j3)
		}
		if err := q.Complete(ctx, a); err != nil {
			t.Fatal(err)
		}
		if err := q.Complete(ctx, a); !errors.Is(err, ErrLost) {
			t.Fatalf("completing twice: %v", err)
		}
		p, _ := q.Pending(ctx, "deploy")
		if len(p) != 1 || p[0].ID != b {
			t.Fatalf("pending %+v", p)
		}
	})
}

func TestDeadWorkerLosesItsLease(t *testing.T) {
	each(t, func(t *testing.T, q Queue, wait func(time.Duration)) {
		id, _ := q.Enqueue(ctx, "deploy", 1, 2)
		first, _ := q.Claim(ctx, []string{"deploy"}, time.Minute)
		wait(2 * time.Minute) // the worker died; nobody extended
		if err := q.Extend(ctx, id, time.Minute); !errors.Is(err, ErrLost) {
			t.Fatalf("extend after the lease ran out: %v", err)
		}
		second, _ := q.Claim(ctx, []string{"deploy"}, time.Minute)
		if second == nil || second.ID != first.ID || second.Attempts != 2 {
			t.Fatalf("reclaim %+v", second)
		}
		if err := q.Complete(ctx, first.ID); err != nil {
			t.Fatalf("the new worker completes: %v", err)
		}
	})
}

func TestRetriesThenDead(t *testing.T) {
	each(t, func(t *testing.T, q Queue, wait func(time.Duration)) {
		id, _ := q.Enqueue(ctx, "hook", 1, 2)
		j, _ := q.Claim(ctx, []string{"hook"}, time.Minute)
		q.Fail(ctx, j.ID, errors.New("connection refused"))
		if j, _ := q.Claim(ctx, []string{"hook"}, time.Minute); j != nil {
			t.Fatal("retried before its back-off")
		}
		wait(Backoff(1) + time.Second)
		j, _ = q.Claim(ctx, []string{"hook"}, time.Minute)
		if j == nil || j.Attempts != 2 {
			t.Fatalf("retry %+v", j)
		}
		q.Fail(ctx, j.ID, errors.New("still refused"))
		wait(time.Hour)
		if j, _ := q.Claim(ctx, []string{"hook"}, time.Minute); j != nil {
			t.Fatalf("a dead job was claimed: %+v", j)
		}
		p, _ := q.Pending(ctx, "hook")
		if len(p) != 1 || p[0].ID != id || p[0].State != "dead" || p[0].LastError != "still refused" {
			t.Fatalf("pending %+v", p)
		}
	})
}

// Many workers at once each get different jobs, and every job is run once.
func TestConcurrentWorkers(t *testing.T) {
	each(t, func(t *testing.T, q Queue, _ func(time.Duration)) {
		const n = 40
		for i := range n {
			q.Enqueue(ctx, "work", i, 0)
		}
		var mu sync.Mutex
		seen := map[int64]int{}
		var wg sync.WaitGroup
		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					j, err := q.Claim(ctx, []string{"work"}, time.Minute)
					if err != nil {
						t.Error(err)
						return
					}
					if j == nil {
						return
					}
					mu.Lock()
					seen[j.ID]++
					mu.Unlock()
					if err := q.Complete(ctx, j.ID); err != nil {
						t.Error(err)
					}
				}
			}()
		}
		wg.Wait()
		if len(seen) != n {
			t.Fatalf("%d jobs run, want %d", len(seen), n)
		}
		for id, c := range seen {
			if c != 1 {
				t.Fatalf("job %d run %d times", id, c)
			}
		}
	})
}

func TestBackoff(t *testing.T) {
	if Backoff(1) != 2*time.Second || Backoff(3) != 8*time.Second || Backoff(20) != 5*time.Minute {
		t.Fatal(Backoff(1), Backoff(3), Backoff(20))
	}
}
