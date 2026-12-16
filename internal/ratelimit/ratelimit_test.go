package ratelimit

import (
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func clock(l *Limiter) *time.Time {
	t := time.Unix(1_700_000_000, 0)
	l.now = func() time.Time { return t }
	return &t
}

func TestBurstThenRate(t *testing.T) {
	l := New(10, 5) // 10/s, bursts of 5
	now := clock(l)
	for i := 0; i < 5; i++ {
		if ok, _ := l.Allow("a"); !ok {
			t.Fatalf("burst request %d refused", i)
		}
	}
	ok, wait := l.Allow("a")
	if ok || wait != 100*time.Millisecond {
		t.Fatalf("6th request: ok=%v wait=%v", ok, wait)
	}
	*now = now.Add(100 * time.Millisecond) // one token back
	if ok, _ := l.Allow("a"); !ok {
		t.Fatal("refused after a refill")
	}
	if ok, _ := l.Allow("a"); ok {
		t.Fatal("allowed beyond the refill")
	}
	// Other keys are independent.
	if ok, _ := l.Allow("b"); !ok {
		t.Fatal("key b limited by key a")
	}
	// A long pause refills to the burst, not beyond.
	*now = now.Add(time.Hour)
	allowed := 0
	for i := 0; i < 20; i++ {
		if ok, _ := l.Allow("a"); ok {
			allowed++
		}
	}
	if allowed != 5 {
		t.Fatalf("after an hour idle: %d allowed, want the burst of 5", allowed)
	}
}

func TestSustainedRate(t *testing.T) {
	l := New(50, 10)
	now := clock(l)
	allowed := 0
	for i := 0; i < 10_000; i++ { // 10 seconds at 1,000 requests per second
		*now = now.Add(time.Millisecond)
		if ok, _ := l.Allow("k"); ok {
			allowed++
		}
	}
	if allowed < 505 || allowed > 515 { // 50/s for 10 s, plus the burst
		t.Fatalf("allowed %d in 10 s, want about 510", allowed)
	}
}

func TestSweepForgetsIdleKeys(t *testing.T) {
	l := New(10, 10)
	now := clock(l)
	for i := 0; i < 1000; i++ {
		l.Allow(fmt.Sprint("ip-", i))
	}
	if l.Len() != 1000 {
		t.Fatalf("tracked %d", l.Len())
	}
	*now = now.Add(2 * time.Minute)
	for i := 0; i < 500; i++ { // with 500 keys every one of the 32 shards is touched and sweeps
		l.Allow(fmt.Sprint("new-", i))
	}
	for i := range l.shards {
		for k := range l.shards[i].buckets {
			if strings.HasPrefix(k, "ip-") {
				t.Fatalf("idle key %s kept after its shard swept", k)
			}
		}
	}
}

func TestConcurrent(t *testing.T) {
	l := New(1, 100) // effectively a cap of 100 during the test
	var ok atomic.Int64
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				if a, _ := l.Allow("shared"); a {
					ok.Add(1)
				}
			}
		}()
	}
	wg.Wait()
	if n := ok.Load(); n < 100 || n > 101 {
		t.Fatalf("allowed %d of 800 concurrent requests, want 100", n)
	}
}

func BenchmarkAllow(b *testing.B) {
	l := New(1e9, 1e9)
	b.RunParallel(func(pb *testing.PB) {
		i := 0
		for pb.Next() {
			l.Allow(fmt.Sprint("user-", i%1000))
			i++
		}
	})
}
