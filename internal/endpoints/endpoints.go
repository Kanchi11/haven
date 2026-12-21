// Package endpoints lets a client talk to whichever of several control
// planes is answering. Only the leader listens; a standby starts serving when
// it takes over. A client keeps using one address until a request to it
// cannot even connect, then moves to the next.
package endpoints

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"sync/atomic"
	"syscall"
)

type List struct {
	urls []string
	cur  atomic.Int64
}

// Parse reads a comma-separated list of base URLs.
func Parse(s string) (*List, error) {
	var urls []string
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimRight(strings.TrimSpace(part), "/")
		if part == "" {
			continue
		}
		u, err := url.Parse(part)
		if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
			return nil, fmt.Errorf("endpoints: %q is not an http(s) URL", part)
		}
		urls = append(urls, part)
	}
	if len(urls) == 0 {
		return nil, errors.New("endpoints: no control plane URL given")
	}
	return &List{urls: urls}, nil
}

// MustParse is Parse for tests and fixed strings.
func MustParse(s string) *List {
	l, err := Parse(s)
	if err != nil {
		panic(err)
	}
	return l
}

// Base is the address to use now.
func (l *List) Base() string { return l.urls[int(l.cur.Load())%len(l.urls)] }

// Len is the number of addresses.
func (l *List) Len() int { return len(l.urls) }

// Failed reports that base did not answer. If it is still the current
// address, the next one becomes current; reports about an address already
// replaced (by a concurrent request) change nothing.
func (l *List) Failed(base string) {
	for {
		i := l.cur.Load()
		if l.urls[int(i)%len(l.urls)] != base {
			return
		}
		if l.cur.CompareAndSwap(i, i+1) {
			return
		}
	}
}

// Unreachable says whether err means the server did not take the request:
// nothing listening, the host unreachable, or no connection in time. A
// request that reached a server and failed later is not retried elsewhere,
// since it may have taken effect.
func Unreachable(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	if errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.EHOSTUNREACH) || errors.Is(err, syscall.ENETUNREACH) {
		return true
	}
	var op *net.OpError
	if errors.As(err, &op) && op.Op == "dial" {
		return true
	}
	var dns *net.DNSError
	return errors.As(err, &dns)
}
