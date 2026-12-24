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
	Rootfs                   string
	Mounts                   []Mount
	Scratch                  []string
	NewNet                   bool
}

type Mount struct {
	Src, Dst string
	ReadOnly bool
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

type Net struct {
	Slot               int
	HostIf, HostIP, IP string
}

const MaxNetSlots = 1 << 14

func NetFor(slot int) Net                  { return Net{Slot: slot} }
func (n Net) Setup(int) error              { return ErrUnsupported }
func (n Net) Remove()                      {}
func Proceed(interface{ String() string }) {}
func Abandon(*exec.Cmd)                    {}

func AllowEgress(uid, port int) (func(), error)           { return nil, ErrUnsupported }
func AllowCopyEgress(ip string, port int) (func(), error) { return nil, ErrUnsupported }
