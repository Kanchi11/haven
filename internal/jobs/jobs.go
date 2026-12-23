// Package jobs is a durable job queue with leases.
//
// A worker claims a job for a lease and must finish it (Complete or Fail)
// or extend the lease before it runs out. A worker that dies simply stops
// extending: once the lease has run out the job is claimed again, so every
// job runs at least once, and a job's handler must be safe to run again.
// A job that keeps failing, or keeps losing its worker, is retried with
// growing back-off and then set aside as dead, for a person to look at.
//
// Postgres is the shared queue: workers on any machine claim from one
// table with FOR UPDATE SKIP LOCKED, so none waits on a row another holds.
// Memory is the same queue for a single process, for tests and for a
// control plane that keeps its state on local disk.
package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

// Job is a claimed job.
type Job struct {
	ID       int64
	Kind     string
	Payload  json.RawMessage
	Attempts int // including this one
}

// Info describes a job not yet finished, for listings.
type Info struct {
	ID        int64           `json:"id"`
	Kind      string          `json:"kind"`
	Payload   json.RawMessage `json:"payload"`
	State     string          `json:"state"`
	Attempts  int             `json:"attempts"`
	LastError string          `json:"last_error,omitempty"`
	RunAt     time.Time       `json:"run_at"`
}

// Queue is a job queue.
type Queue interface {
	// Enqueue adds a job; maxAttempts < 1 means 3.
	Enqueue(ctx context.Context, kind string, payload any, maxAttempts int) (int64, error)
	// Claim takes the oldest job of one of kinds that is due and not held
	// by a live lease, holding it for lease. It returns nil when none is.
	Claim(ctx context.Context, kinds []string, lease time.Duration) (*Job, error)
	// Extend renews a claim; ErrLost means the lease had already run out
	// and the job may be with another worker.
	Extend(ctx context.Context, id int64, lease time.Duration) error
	Complete(ctx context.Context, id int64) error
	// Fail records err and schedules a retry after Backoff(attempts), or
	// sets the job aside as dead after its last attempt.
	Fail(ctx context.Context, id int64, err error) error
	// Pending lists jobs of kind not yet done, dead ones included.
	Pending(ctx context.Context, kind string) ([]Info, error)
}

// ErrLost means a worker's lease on a job ran out.
var ErrLost = errors.New("jobs: lease lost")

// Backoff is the wait before retry n (n >= 1): 2s, 4s, 8s, ... up to 5 minutes.
func Backoff(n int) time.Duration {
	if n < 1 {
		n = 1
	}
	if n > 8 {
		return 5 * time.Minute
	}
	return min(time.Duration(1<<n)*time.Second, 5*time.Minute)
}

func encode(payload any) ([]byte, error) {
	if raw, ok := payload.(json.RawMessage); ok {
		return raw, nil
	}
	return json.Marshal(payload)
}
