// Package store keeps the control plane's state: apps and their releases.
//
// M1 keeps it in one JSON file, written atomically (temp file, fsync, rename)
// so a crash mid-write leaves the old state intact. The control plane moves
// to Postgres in M4, when several machines share it; the Store interface is
// the seam for that.
package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/Kanchi11/haven/internal/authz"
	"github.com/Kanchi11/haven/internal/detect"
)

// Release statuses.
const (
	Building   = "building"
	Starting   = "starting"
	Live       = "live"
	Failed     = "failed"
	Superseded = "superseded"
)

// App is a deployed application.
type App struct {
	Name    string    `json:"name"`
	Created time.Time `json:"created"`
	// Current is the release that should be serving: the control plane's
	// desired state, which the scheduler keeps running.
	Current string `json:"current,omitempty"`
	// Pending is a release being rolled out next to Current; it becomes
	// Current once enough of its copies answer.
	Pending string `json:"pending,omitempty"`
	// Replicas is how many copies should run (at least 1).
	Replicas int `json:"replicas,omitempty"`
	// Gen counts configuration changes (secrets): bumping it rolls every
	// copy over to the new configuration.
	Gen int `json:"gen,omitempty"`
	// Asleep: scaled to zero after a quiet period; a request wakes it.
	Asleep bool `json:"asleep,omitempty"`
	// SleepAfter: seconds without requests before sleeping; 0 = the
	// platform's default, -1 = never.
	SleepAfter int `json:"sleep_after,omitempty"`
	// Autoscale, when set, makes the control plane choose Replicas from the
	// request rate.
	Autoscale *Autoscale `json:"autoscale,omitempty"`
	// Canary, when set, makes deploys try a new release on a share of the
	// requests first, rolling it back if its error rate rises.
	Canary *Canary `json:"canary,omitempty"`
	// CanaryPercent is the share of requests the Pending release gets now
	// (0: none, or not a canary deploy).
	CanaryPercent int `json:"canary_percent,omitempty"`
	// SLO, when set, replaces the platform's default objectives.
	SLO *SLO `json:"slo,omitempty"`
	// Egress lists the hosts the app may connect to, through its egress
	// proxy (empty: none, the default).
	Egress []string `json:"egress,omitempty"`
}

// SLO is an app's service level objectives: Availability is the share of
// requests that must not fail; LatencyTarget the share that must answer
// within LatencyMS milliseconds.
type SLO struct {
	Availability  float64 `json:"availability"`
	LatencyMS     float64 `json:"latency_ms"`
	LatencyTarget float64 `json:"latency_target"`
}

// Canary is how a new release is tried: for each step's percentage of the
// requests in turn, it serves for BakeSeconds; the deploy rolls back if its
// error rate exceeds the serving release's by more than MaxErrorIncrease
// (0.05 = five percentage points), once at least MinRequests reached it.
type Canary struct {
	Steps            []int   `json:"steps"`
	BakeSeconds      int     `json:"bake_seconds"`
	MaxErrorIncrease float64 `json:"max_error_increase"`
	MinRequests      int     `json:"min_requests"`
}

// Autoscale keeps between Min and Max copies, aiming for TargetRPS requests
// per second per copy.
type Autoscale struct {
	Min       int     `json:"min"`
	Max       int     `json:"max"`
	TargetRPS float64 `json:"target_rps"`
}

// Copies is Replicas, at least 1.
func (a *App) Copies() int { return max(a.Replicas, 1) }

// Release is one deploy of an app's source.
type Release struct {
	ID       string       `json:"id"`
	App      string       `json:"app"`
	Status   string       `json:"status"`
	Plan     *detect.Plan `json:"plan,omitempty"`
	Artifact string       `json:"artifact,omitempty"` // SHA-256 of the source archive agents run
	Error    string       `json:"error,omitempty"`
	Created  time.Time    `json:"created"`
	Finished time.Time    `json:"finished,omitzero"`
}

// Token is a CLI or API token. Only a SHA-256 hash of the token is stored,
// so a leaked state file does not leak working tokens.
type Token struct {
	Email   string    `json:"email"`
	Created time.Time `json:"created"`
}

// AppSecrets are one app's secrets, encrypted: Key is the app's data key
// wrapped by the master key; each value is sealed with the data key.
type AppSecrets struct {
	Key    string                  `json:"key"`
	Values map[string]*SealedValue `json:"values"`
}

// SealedValue is one encrypted secret.
type SealedValue struct {
	Cipher  string    `json:"cipher"`
	Updated time.Time `json:"updated"`
	By      string    `json:"by"`
}

// State is everything the control plane remembers.
type State struct {
	Apps     map[string]*App        `json:"apps"`
	Releases map[string]*Release    `json:"releases"`
	Tuples   []authz.Tuple          `json:"tuples"`
	Tokens   map[string]*Token      `json:"tokens"` // by SHA-256 hex of the token
	Secrets  map[string]*AppSecrets `json:"secrets,omitempty"`
}

// Store reads and changes State. Update runs fn under an exclusive lock and
// saves the result only if fn returns nil.
type Store interface {
	View(fn func(*State))
	Update(fn func(*State) error) error
}

// ErrNotFound is returned for unknown apps or releases.
var ErrNotFound = errors.New("not found")

// File is a Store backed by one JSON file.
type File struct {
	path  string
	mu    sync.RWMutex
	state *State
}

// OpenFile loads the state at path, or starts empty if the file does not exist.
func OpenFile(path string) (*File, error) {
	f := &File{path: path, state: &State{Apps: map[string]*App{}, Releases: map[string]*Release{}, Tokens: map[string]*Token{}}}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return f, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, f.state); err != nil {
		return nil, fmt.Errorf("store: %s is corrupt: %w", path, err)
	}
	if f.state.Apps == nil {
		f.state.Apps = map[string]*App{}
	}
	if f.state.Releases == nil {
		f.state.Releases = map[string]*Release{}
	}
	if f.state.Tokens == nil {
		f.state.Tokens = map[string]*Token{}
	}
	return f, nil
}

// View runs fn with a read lock. fn must not keep or change what it sees.
func (f *File) View(fn func(*State)) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	fn(f.state)
}

// Update runs fn on a copy of the state and, if fn succeeds, saves the copy
// and makes it current. A failed fn or save leaves the state untouched.
func (f *File) Update(fn func(*State) error) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	next, err := clone(f.state)
	if err != nil {
		return err
	}
	if err := fn(next); err != nil {
		return err
	}
	if err := writeAtomic(f.path, next); err != nil {
		return err
	}
	f.state = next
	return nil
}

func clone(s *State) (*State, error) {
	raw, err := json.Marshal(s)
	if err != nil {
		return nil, err
	}
	var c State
	return &c, json.Unmarshal(raw, &c)
}

func writeAtomic(path string, s *State) error {
	raw, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".state-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // no-op after a successful rename
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// ReleasesOf returns an app's releases, newest first.
func (s *State) ReleasesOf(app string) []*Release {
	var out []*Release
	for _, r := range s.Releases {
		if r.App == app {
			out = append(out, r)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID > out[j].ID })
	return out
}
