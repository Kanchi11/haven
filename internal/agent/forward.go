package agent

import (
	"errors"
	"fmt"
	"io"
	"net"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Kanchi11/haven/internal/oci"
	"github.com/Kanchi11/haven/internal/sandbox"
)

// forwarder passes TCP connections from a port on this machine to a copy
// with its own network, as docker-proxy does: routers keep reaching
// host:port, wherever they run.
type forwarder struct {
	ln   net.Listener
	wg   sync.WaitGroup
	once sync.Once
}

func forward(port int, target string) (*forwarder, error) {
	return forwardOn(":"+strconv.Itoa(port), target)
}

// forwardOn is forward on one address only.
func forwardOn(listen, target string) (*forwarder, error) {
	ln, err := net.Listen("tcp", listen)
	if err != nil {
		return nil, fmt.Errorf("forward: %w", err)
	}
	f := &forwarder{ln: ln}
	f.wg.Add(1)
	go func() {
		defer f.wg.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go pipe(c, target)
		}
	}()
	return f, nil
}

func pipe(c net.Conn, target string) {
	defer c.Close()
	up, err := net.DialTimeout("tcp", target, 5*time.Second)
	if err != nil {
		return // the copy is not listening (yet): the caller sees the connection close
	}
	defer up.Close()
	done := make(chan struct{}, 2)
	cp := func(dst, src net.Conn) {
		io.Copy(dst, src)
		if tc, ok := dst.(*net.TCPConn); ok {
			tc.CloseWrite()
		}
		done <- struct{}{}
	}
	go cp(up, c)
	go cp(c, up)
	<-done
	<-done
}

func (f *forwarder) Close() {
	f.once.Do(func() {
		f.ln.Close()
		f.wg.Wait()
	})
}

// imagePort is the port an image listens on: the lowest TCP port it
// declares, or 8080 (where it is told to listen through $PORT).
func imagePort(c oci.Config) int {
	var ports []int
	for p := range c.Config.ExposedPorts {
		num, proto, _ := strings.Cut(p, "/")
		if proto == "" || proto == "tcp" {
			if n, err := strconv.Atoi(num); err == nil && n > 0 && n < 65536 {
				ports = append(ports, n)
			}
		}
	}
	if len(ports) == 0 {
		return 8080
	}
	sort.Ints(ports)
	return ports[0]
}

// netSlot hands out network slots (sandbox.NetFor); freeSlot returns one.
func (a *Agent) netSlot() (int, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.slots == nil {
		a.slots = map[int]bool{}
	}
	for s := 0; s < sandbox.MaxNetSlots; s++ {
		if !a.slots[s] {
			a.slots[s] = true
			return s, nil
		}
	}
	return 0, errors.New("no network slots left on this machine")
}

func (a *Agent) freeSlot(s int) {
	a.mu.Lock()
	delete(a.slots, s)
	a.mu.Unlock()
}

// loopback reports whether addr (a host, without a port) is this machine's
// own loopback address, which needs no forwarder.
func loopback(addr string) bool {
	if addr == "localhost" {
		return true
	}
	ip := net.ParseIP(addr)
	return ip != nil && ip.IsLoopback()
}
