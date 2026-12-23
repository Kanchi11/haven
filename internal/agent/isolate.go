package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sync"

	"github.com/Kanchi11/haven/internal/sandbox"
)

// isolation runs builds and apps in sandboxes (M6): each app gets two Linux
// users, one to build as (may reach the internet, never metadata or private
// networks) and one to run as (no outgoing connections), sharing a group so
// the app can read what its build wrote.
type isolation struct {
	cg       *sandbox.Cgroups // nil: this machine cannot limit apps
	rootBase string
	hide     []string

	mu    sync.Mutex
	path  string
	state uidState
}

type uidState struct {
	Next int            `json:"next"`
	Apps map[string]int `json:"apps"` // app -> index; never reused, so no new app inherits old files
}

func newIsolation(dataDir string, hide []string, log *slog.Logger) (*isolation, error) {
	if err := sandbox.Supported(); err != nil {
		return nil, err
	}
	if err := sandbox.InstallFirewall(); err != nil {
		return nil, fmt.Errorf("isolation: firewall: %w", err)
	}
	iso := &isolation{rootBase: filepath.Join(dataDir, "sandbox-root"), hide: hide, path: filepath.Join(dataDir, "uids.json"),
		state: uidState{Apps: map[string]int{}}}
	if err := os.MkdirAll(iso.rootBase, 0o755); err != nil {
		return nil, err
	}
	if b, err := os.ReadFile(iso.path); err == nil {
		if err := json.Unmarshal(b, &iso.state); err != nil {
			return nil, fmt.Errorf("isolation: %s: %w", iso.path, err)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if iso.state.Apps == nil {
		iso.state.Apps = map[string]int{}
	}
	cg, err := sandbox.SetupCgroups()
	if err != nil {
		log.Warn("apps will run without memory, process and CPU limits", "err", err)
	} else {
		iso.cg = cg
	}
	return iso, nil
}

// index returns app's number, giving it the next one the first time.
func (iso *isolation) index(app string) (int, error) {
	iso.mu.Lock()
	defer iso.mu.Unlock()
	if k, ok := iso.state.Apps[app]; ok {
		return k, nil
	}
	if iso.state.Next >= sandbox.MaxApps {
		return 0, errors.New("isolation: out of app user ids")
	}
	k := iso.state.Next
	iso.state.Apps[app] = k
	iso.state.Next++
	b, _ := json.Marshal(iso.state)
	tmp := iso.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return 0, err
	}
	return k, os.Rename(tmp, iso.path)
}

// chown gives a folder tree to uid:gid.
func chown(root string, uid, gid int) error {
	return filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		return os.Lchown(p, uid, gid)
	})
}

// forBuild returns the sandbox for building app in src, giving src to the
// build user.
func (iso *isolation) forBuild(app, src string) (*sandbox.Config, error) {
	k, err := iso.index(app)
	if err != nil {
		return nil, err
	}
	if err := chown(src, sandbox.BuildUID+k, sandbox.RunUID+k); err != nil {
		return nil, err
	}
	return &sandbox.Config{UID: sandbox.BuildUID + k, GID: sandbox.RunUID + k, Hostname: app,
		Writable: []string{src}, Hide: iso.hide, RootBase: iso.rootBase}, nil
}

// forRun returns the sandbox for running app: its code read-only, its data
// folder (given to the run user) writable.
func (iso *isolation) forRun(app, src, data string) (*sandbox.Config, error) {
	k, err := iso.index(app)
	if err != nil {
		return nil, err
	}
	if err := chown(data, sandbox.RunUID+k, sandbox.RunUID+k); err != nil {
		return nil, err
	}
	return &sandbox.Config{UID: sandbox.RunUID + k, GID: sandbox.RunUID + k, Hostname: app,
		ReadOnly: []string{src}, Writable: []string{data}, Hide: iso.hide, RootBase: iso.rootBase}, nil
}

// limit puts cfg in a new cgroup named name, if this machine has cgroups,
// and returns a function that removes it.
func (iso *isolation) limit(cfg *sandbox.Config, name string, l sandbox.Limits) (func() int, error) {
	if iso.cg == nil {
		return func() int { return 0 }, nil
	}
	dir, err := iso.cg.Create(name, l)
	if err != nil {
		return nil, err
	}
	cfg.Cgroup = dir
	return func() int { // returns how many OOM kills happened
		n := sandbox.OOMKills(dir)
		sandbox.Remove(dir)
		return n
	}, nil
}

// forImage returns the sandbox for an image app: the image as its whole,
// read-only root, and its data folder at /data.
func (iso *isolation) forImage(app, rootfs, data string) (*sandbox.Config, error) {
	k, err := iso.index(app)
	if err != nil {
		return nil, err
	}
	if err := chown(data, sandbox.RunUID+k, sandbox.RunUID+k); err != nil {
		return nil, err
	}
	return &sandbox.Config{UID: sandbox.RunUID + k, GID: sandbox.RunUID + k, Hostname: app, Rootfs: rootfs,
		Mounts: []sandbox.Mount{{Src: data, Dst: "/data"}}, RootBase: iso.rootBase}, nil
}
