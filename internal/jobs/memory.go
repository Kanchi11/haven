package jobs

import (
	"context"
	"encoding/json"
	"sort"
	"sync"
	"time"
)

// Memory is a Queue held in memory: jobs do not outlive the process.
type Memory struct {
	mu   sync.Mutex
	next int64
	jobs map[int64]*memJob
	Now  func() time.Time // for tests; nil means time.Now
}

type memJob struct {
	Info
	max         int
	lockedUntil time.Time
}

// NewMemory returns an empty queue.
func NewMemory() *Memory { return &Memory{jobs: map[int64]*memJob{}} }

func (m *Memory) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

func (m *Memory) Enqueue(_ context.Context, kind string, payload any, maxAttempts int) (int64, error) {
	data, err := encode(payload)
	if err != nil {
		return 0, err
	}
	if maxAttempts < 1 {
		maxAttempts = 3
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.next++
	m.jobs[m.next] = &memJob{Info: Info{ID: m.next, Kind: kind, Payload: data, State: "ready", RunAt: m.now()}, max: maxAttempts}
	return m.next, nil
}

func (m *Memory) Claim(_ context.Context, kinds []string, lease time.Duration) (*Job, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	var best *memJob
	for _, j := range m.jobs {
		if j.State != "ready" || !contains(kinds, j.Kind) || j.RunAt.After(now) || j.lockedUntil.After(now) {
			continue
		}
		if j.Attempts >= j.max { // its last worker died holding it
			j.State, j.LastError = "dead", lastWords(j.LastError)
			continue
		}
		if best == nil || j.RunAt.Before(best.RunAt) || (j.RunAt.Equal(best.RunAt) && j.ID < best.ID) {
			best = j
		}
	}
	if best == nil {
		return nil, nil
	}
	best.Attempts++
	best.lockedUntil = now.Add(lease)
	return &Job{ID: best.ID, Kind: best.Kind, Payload: append(json.RawMessage(nil), best.Payload...), Attempts: best.Attempts}, nil
}

func (m *Memory) held(id int64) (*memJob, error) {
	j := m.jobs[id]
	if j == nil || j.State != "ready" || !j.lockedUntil.After(m.now()) {
		return nil, ErrLost
	}
	return j, nil
}

func (m *Memory) Extend(_ context.Context, id int64, lease time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	j, err := m.held(id)
	if err == nil {
		j.lockedUntil = m.now().Add(lease)
	}
	return err
}

func (m *Memory) Complete(_ context.Context, id int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	j, err := m.held(id)
	if err == nil {
		j.State, j.lockedUntil = "done", time.Time{}
	}
	return err
}

func (m *Memory) Fail(_ context.Context, id int64, cause error) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	j, err := m.held(id)
	if err != nil {
		return err
	}
	j.LastError, j.lockedUntil = cause.Error(), time.Time{}
	if j.Attempts >= j.max {
		j.State = "dead"
	} else {
		j.RunAt = m.now().Add(Backoff(j.Attempts))
	}
	return nil
}

func (m *Memory) Pending(_ context.Context, kind string) ([]Info, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Info
	for _, j := range m.jobs {
		if j.Kind == kind && j.State != "done" {
			out = append(out, j.Info)
		}
	}
	sort.Slice(out, func(a, b int) bool { return out[a].ID < out[b].ID })
	return out, nil
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func lastWords(prev string) string {
	if prev != "" {
		return prev
	}
	return "the worker stopped answering on its last attempt"
}
