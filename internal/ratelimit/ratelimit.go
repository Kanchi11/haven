// Package ratelimit is a token-bucket rate limiter keyed by caller.
//
// Each key has a bucket holding up to Burst tokens, refilled at Rate tokens
// per second; a request spends one token or is refused. This allows short
// bursts (a page loading its assets) while capping sustained load. Buckets
// are stored lazily as (tokens, last update) and refilled by arithmetic on
// each request, so idle keys cost nothing until they are swept.
package ratelimit

import (
	"hash/fnv"
	"math"
	"sync"
	"time"
)

// Limiter limits requests per key. Safe for concurrent use; the key space is
// split over shards so unrelated keys do not contend for one lock.
type Limiter struct {
	rate  float64 // tokens per second
	burst float64
	now   func() time.Time

	shards [32]shard
}

type shard struct {
	mu      sync.Mutex
	buckets map[string]*bucket
	sweep   time.Time
}

type bucket struct {
	tokens float64
	last   time.Time
}

// New returns a limiter allowing rate requests per second per key, with
// bursts of up to burst.
func New(rate, burst float64) *Limiter {
	l := &Limiter{rate: rate, burst: burst, now: time.Now}
	for i := range l.shards {
		l.shards[i].buckets = map[string]*bucket{}
	}
	return l
}

// Allow spends a token for key. When refused, it says how long until the
// next token, for a Retry-After header.
func (l *Limiter) Allow(key string) (bool, time.Duration) {
	h := fnv.New32a()
	h.Write([]byte(key))
	s := &l.shards[h.Sum32()%uint32(len(l.shards))]
	now := l.now()

	s.mu.Lock()
	defer s.mu.Unlock()
	l.sweepLocked(s, now)
	b := s.buckets[key]
	if b == nil {
		b = &bucket{tokens: l.burst, last: now}
		s.buckets[key] = b
	}
	elapsed := now.Sub(b.last).Seconds()
	if elapsed > 0 {
		b.tokens = math.Min(l.burst, b.tokens+elapsed*l.rate)
		b.last = now
	}
	if b.tokens >= 1 {
		b.tokens--
		return true, 0
	}
	wait := time.Duration((1 - b.tokens) / l.rate * float64(time.Second))
	return false, wait
}

// sweepLocked drops buckets that have been full for a while: a full bucket is
// the same as no bucket, so memory tracks only recently active keys.
func (l *Limiter) sweepLocked(s *shard, now time.Time) {
	if now.Sub(s.sweep) < time.Minute {
		return
	}
	s.sweep = now
	full := time.Duration(l.burst / l.rate * float64(time.Second))
	for k, b := range s.buckets {
		if now.Sub(b.last) > full {
			delete(s.buckets, k)
		}
	}
}

// Len is the number of keys being tracked.
func (l *Limiter) Len() int {
	n := 0
	for i := range l.shards {
		l.shards[i].mu.Lock()
		n += len(l.shards[i].buckets)
		l.shards[i].mu.Unlock()
	}
	return n
}
