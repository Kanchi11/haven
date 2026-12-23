//go:build !linux

// Package sandbox isolates app code on Linux; elsewhere (a Mac, for
// development) apps run as plain processes and nothing here is available.
package sandbox

import (
	"errors"
	"os/exec"
)

const (
	RunUID   = 200000
	BuildUID = 250000
	MaxApps  = 50000
)

type Config struct {
	UID, GID                 int
	Hostname                 string
	Writable, ReadOnly, Hide []string
	RootBase, Cgroup         string
}

type Limits struct{ MemoryMB, PIDs, CPUWeight int }

type Cgroups struct{}

var ErrUnsupported = errors.New("sandbox: needs Linux and root")

func Supported() error                                              { return ErrUnsupported }
func MaybeInit()                                                    {}
func InstallFirewall() error                                        { return ErrUnsupported }
func SetupCgroups() (*Cgroups, error)                               { return nil, ErrUnsupported }
func (c *Cgroups) Create(string, Limits) (string, error)            { return "", ErrUnsupported }
func OOMKills(string) int                                           { return 0 }
func Remove(string) error                                           { return nil }
func Release(*exec.Cmd)                                             {}
func Command(Config, string, []string, []string) (*exec.Cmd, error) { return nil, ErrUnsupported }
