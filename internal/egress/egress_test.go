package egress

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
)

func TestCheckAndAllowed(t *testing.T) {
	good := []string{"api.openai.com", "*.example.com", "api.example.com:8443"}
	if err := Check(good); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"169.254.169.254", "10.0.0.1", "localhost", "api.example.com:0", "api.example.com:99999",
		"*example.com", "http://api.example.com", "api.example.com/path", "API.example.com", ""} {
		if Check([]string{bad}) == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	cases := []struct {
		host string
		port int
		ok   bool
	}{
		{"api.openai.com", 443, true},
		{"API.OpenAI.com.", 443, true},
		{"api.openai.com", 80, false},
		{"evil-api.openai.com", 443, false},
		{"files.example.com", 443, true},
		{"example.com", 443, false}, // *.example.com means subdomains only
		{"a.b.example.com", 443, true},
		{"example.com.evil.net", 443, false},
		{"api.example.com", 8443, true},
		{"api.example.com", 443, true}, // also matched by *.example.com
	}
	for _, c := range cases {
		if Allowed(good, c.host, c.port) != c.ok {
			t.Errorf("%s:%d allowed=%v", c.host, c.port, !c.ok)
		}
	}
}

func TestPublic(t *testing.T) {
	for _, s := range []string{"8.8.8.8", "1.1.1.1", "2606:4700:4700::1111"} {
		if !Public(net.ParseIP(s)) {
			t.Errorf("%s not public", s)
		}
	}
	for _, s := range []string{"169.254.169.254", "127.0.0.1", "10.89.0.1", "192.168.1.1", "172.16.0.1", "100.64.0.1", "0.0.0.0",
		"::1", "fe80::1", "fd00::1", "::ffff:169.254.169.254", "::ffff:127.0.0.1", "224.0.0.1", "255.255.255.255"} {
		if Public(net.ParseIP(s)) {
			t.Errorf("%s counted as public", s)
		}
	}
}

// proxyFor runs a proxy whose "internet" is an echo server, with DNS from a table.
func proxyFor(t *testing.T, allow []string, dns map[string][]string, from func(net.IP) bool) (*Proxy, *[]string, *[]string) {
	echo, _ := net.Listen("tcp", "127.0.0.1:0")
	t.Cleanup(func() { echo.Close() })
	go func() {
		for {
			c, err := echo.Accept()
			if err != nil {
				return
			}
			go func() { defer c.Close(); io.Copy(c, c) }()
		}
	}()
	var dialed, logs []string
	var mu sync.Mutex
	p, err := Listen("127.0.0.1:0", &Proxy{
		Allow: allow,
		From:  from,
		Log:   func(f string, a ...any) { mu.Lock(); logs = append(logs, fmt.Sprintf(f, a...)); mu.Unlock() },
		Resolve: func(_ context.Context, host string) ([]net.IP, error) {
			var ips []net.IP
			for _, s := range dns[host] {
				ips = append(ips, net.ParseIP(s))
			}
			if len(ips) == 0 {
				return nil, fmt.Errorf("no such host")
			}
			return ips, nil
		},
		Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			mu.Lock()
			dialed = append(dialed, addr)
			mu.Unlock()
			return (&net.Dialer{}).DialContext(ctx, network, echo.Addr().String()) // every public address is the echo server
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	return p, &dialed, &logs
}

func connect(t *testing.T, p *Proxy, target string) (int, net.Conn) {
	t.Helper()
	c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", p.Port()))
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target)
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, c
}

func TestProxy(t *testing.T) {
	p, dialed, logs := proxyFor(t, []string{"api.openai.com", "*.example.com"}, map[string][]string{
		"api.openai.com":       {"104.18.6.192"},
		"rebind.example.com":   {"169.254.169.254"},           // an allowed name aimed at the metadata service
		"mixed.example.com":    {"10.0.0.5", "93.184.215.14"}, // private first: the public one is used
		"internal.example.com": {"127.0.0.1", "::1"},
	}, func(ip net.IP) bool { return ip.IsLoopback() })
	code, c := connect(t, p, "api.openai.com:443")
	if code != 200 {
		t.Fatalf("allowed host: %d", code)
	}
	fmt.Fprint(c, "ping")
	buf := make([]byte, 4)
	io.ReadFull(c, buf)
	c.Close()
	if string(buf) != "ping" {
		t.Fatalf("tunnel carried %q", buf)
	}
	for target, want := range map[string]int{
		"evil.com:443":             403,
		"api.openai.com:80":        403,
		"rebind.example.com:443":   403,
		"internal.example.com:443": 403,
		"missing.example.com:443":  403,
		"mixed.example.com:443":    200,
	} {
		if code, c := connect(t, p, target); code != want {
			t.Errorf("%s: %d, want %d", target, code, want)
		} else {
			c.Close()
		}
	}
	p.Close()
	for _, d := range *dialed {
		if host, _, _ := net.SplitHostPort(d); !Public(net.ParseIP(host)) {
			t.Errorf("dialed an internal address %s", d)
		}
	}
	if len(*dialed) != 2 {
		t.Errorf("dialed %v", *dialed)
	}
	joined := strings.Join(*logs, "\n")
	for _, want := range []string{"connected to api.openai.com:443", "refused evil.com:443", "resolves only to private"} {
		if !strings.Contains(joined, want) {
			t.Errorf("log lacks %q:\n%s", want, joined)
		}
	}

	// Plain HTTP is not forwarded.
	p, _, _ = proxyFor(t, []string{"api.openai.com"}, nil, nil)
	c2, _ := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", p.Port()))
	fmt.Fprint(c2, "GET http://api.openai.com/ HTTP/1.1\r\nHost: api.openai.com\r\n\r\n")
	resp, err := http.ReadResponse(bufio.NewReader(c2), nil)
	c2.Close()
	if err != nil || resp.StatusCode != 405 {
		t.Fatalf("plain HTTP: %v %v", resp, err)
	}
}

func TestProxyRefusesStrangers(t *testing.T) {
	p, _, _ := proxyFor(t, []string{"api.openai.com"}, nil, func(net.IP) bool { return false })
	c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", p.Port()))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	fmt.Fprint(c, "CONNECT api.openai.com:443 HTTP/1.1\r\n\r\n")
	if _, err := http.ReadResponse(bufio.NewReader(c), nil); err == nil {
		t.Fatal("a stranger got an answer")
	}
}
