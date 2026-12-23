//go:build linux

package sandbox

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Limits caps one app copy. Zero means the default.
type Limits struct {
	MemoryMB  int // hard limit; the kernel's OOM killer stops the copy above it
	PIDs      int // processes and threads; stops fork bombs
	CPUWeight int // share of CPU under contention (100 is everyone's default)
}

func (l Limits) withDefaults() Limits {
	if l.MemoryMB <= 0 {
		l.MemoryMB = 256
	}
	if l.PIDs <= 0 {
		l.PIDs = 256
	}
	if l.CPUWeight <= 0 {
		l.CPUWeight = 100
	}
	return l
}

// Cgroups manages one cgroup v2 folder per app copy, under the agent's own
// cgroup (systemd hands it over with Delegate=yes).
type Cgroups struct{ base string }

const cgroupRoot = "/sys/fs/cgroup"

// SetupCgroups prepares the agent's cgroup for app copies: it moves the agent
// itself into a leaf (cgroup v2 allows processes only in leaves once
// controllers are enabled below), enables the memory, pids and cpu
// controllers, and makes the folder copies go in. It fails on machines
// without a unified cgroup v2 hierarchy.
func SetupCgroups() (*Cgroups, error) {
	if _, err := os.Stat(cgroupRoot + "/cgroup.controllers"); err != nil {
		return nil, errors.New("cgroups: no unified cgroup v2 hierarchy")
	}
	own, err := ownCgroup()
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(cgroupRoot, own)
	if filepath.Base(dir) == "agent" { // already moved by an earlier setup
		dir = filepath.Dir(dir)
	}
	if err := os.MkdirAll(dir+"/agent", 0o755); err != nil {
		return nil, fmt.Errorf("cgroups: %w", err)
	}
	if err := write(dir+"/agent/cgroup.procs", strconv.Itoa(os.Getpid())); err != nil {
		return nil, fmt.Errorf("cgroups: move the agent into a leaf: %w", err)
	}
	if err := write(dir+"/cgroup.subtree_control", "+memory +pids +cpu"); err != nil {
		return nil, fmt.Errorf("cgroups: enable controllers (is the service Delegate=yes?): %w", err)
	}
	base := dir + "/apps"
	if err := os.MkdirAll(base, 0o755); err != nil {
		return nil, err
	}
	if err := write(base+"/cgroup.subtree_control", "+memory +pids +cpu"); err != nil {
		return nil, fmt.Errorf("cgroups: %w", err)
	}
	return &Cgroups{base: base}, nil
}

func ownCgroup() (string, error) {
	f, err := os.Open("/proc/self/cgroup")
	if err != nil {
		return "", err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if p, ok := strings.CutPrefix(sc.Text(), "0::"); ok {
			return p, nil
		}
	}
	return "", errors.New("cgroups: not in a cgroup v2 hierarchy")
}

// Create makes the cgroup for one copy, with its limits, and returns its
// folder (Config.Cgroup). A stale folder of the same name is replaced.
func (c *Cgroups) Create(name string, l Limits) (string, error) {
	l = l.withDefaults()
	dir := filepath.Join(c.base, name)
	os.Remove(dir)
	if err := os.Mkdir(dir, 0o755); err != nil {
		return "", fmt.Errorf("cgroups: %w", err)
	}
	for file, v := range map[string]string{
		"memory.max":      strconv.Itoa(l.MemoryMB << 20),
		"memory.swap.max": "0",
		"pids.max":        strconv.Itoa(l.PIDs),
		"cpu.weight":      strconv.Itoa(l.CPUWeight),
	} {
		if err := write(filepath.Join(dir, file), v); err != nil && file != "memory.swap.max" { // no swap accounting on some kernels
			os.Remove(dir)
			return "", fmt.Errorf("cgroups: %s: %w", file, err)
		}
	}
	return dir, nil
}

// OOMKills is how many times the kernel killed a process in the cgroup for
// going over its memory limit.
func OOMKills(dir string) int {
	b, err := os.ReadFile(filepath.Join(dir, "memory.events"))
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(line, "oom_kill "); ok {
			n, _ := strconv.Atoi(v)
			return n
		}
	}
	return 0
}

// Remove deletes a copy's cgroup once its processes are gone (the kernel
// may take a moment to empty it).
func Remove(dir string) error {
	var err error
	for range 50 {
		if err = os.Remove(dir); err == nil || os.IsNotExist(err) {
			return nil
		}
		time.Sleep(20 * time.Millisecond)
	}
	return err
}

func write(path, v string) error { return os.WriteFile(path, []byte(v), 0o644) }
