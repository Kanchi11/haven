//go:build linux

package sandbox

import (
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
)

// Net is one copy's own network (M6): the copy gets a network namespace of
// its own, joined to the host by a point-to-point veth pair in
// 10.89.0.0/16 (a /30 per copy, 16,384 copies per machine). Inside, it may
// bind any port, 80 included, without root. The agent forwards a host port
// to it, as docker-proxy does, so routers reach it as before. The firewall
// (Ruleset) drops every connection a copy starts: replies pass, nothing
// else.
type Net struct {
	Slot   int
	HostIf string // hvN, the host's end
	HostIP string // the copy's gateway
	IP     string // the copy's address
}

// MaxNetSlots is how many copies can have a network at once.
const MaxNetSlots = 1 << 14

// NetFor returns the network of slot.
func NetFor(slot int) Net {
	base := slot * 4
	ip := func(n int) string { return fmt.Sprintf("10.89.%d.%d", (base+n)>>8, (base+n)&255) }
	return Net{Slot: slot, HostIf: "hv" + strconv.Itoa(slot), HostIP: ip(1), IP: ip(2)}
}

func runCmd(args ...string) error {
	out, err := exec.Command(args[0], args[1:]...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

// Setup wires the network namespace of process pid (started with NewNet):
// a veth pair with this end on the host and eth0 inside, the default route
// through the host, and ports below 1024 open to the copy's own user.
func (n Net) Setup(pid int) error {
	peer := "hc" + strconv.Itoa(n.Slot)
	ns := "--net=/proc/" + strconv.Itoa(pid) + "/ns/net"
	runCmd("ip", "link", "del", n.HostIf) // a leftover from a crash
	steps := [][]string{
		{"ip", "link", "add", "name", n.HostIf, "type", "veth", "peer", "name", peer},
		{"ip", "link", "set", peer, "netns", strconv.Itoa(pid)},
		{"ip", "addr", "add", n.HostIP + "/30", "dev", n.HostIf},
		{"ip", "link", "set", n.HostIf, "up"},
		{"nsenter", ns, "ip", "link", "set", peer, "name", "eth0"},
		{"nsenter", ns, "ip", "addr", "add", n.IP + "/30", "dev", "eth0"},
		{"nsenter", ns, "ip", "link", "set", "eth0", "up"},
		{"nsenter", ns, "ip", "link", "set", "lo", "up"},
		{"nsenter", ns, "ip", "route", "add", "default", "via", n.HostIP},
		// Per namespace: low ports need no privilege in here.
		{"nsenter", ns, "sysctl", "-q", "-w", "net.ipv4.ip_unprivileged_port_start=0"},
	}
	for _, s := range steps {
		if err := runCmd(s...); err != nil {
			n.Remove()
			return fmt.Errorf("sandbox: network: %w", err)
		}
	}
	return nil
}

// Remove deletes the host's end (the other end goes with the namespace).
func (n Net) Remove() { runCmd("ip", "link", "del", n.HostIf) }

// Copies started with NewNet wait for Proceed before the app starts, so the
// network is ready when it binds its port.
var waiting sync.Map // *exec.Cmd -> *os.File (the write end)

// Proceed lets a NewNet sandbox start its app.
func Proceed(cmd interface{ String() string }) {
	if w, ok := waiting.LoadAndDelete(cmd); ok {
		f := w.(*os.File)
		f.Write([]byte{1})
		f.Close()
	}
}
