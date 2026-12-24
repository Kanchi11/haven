// Package egress is the allow list for an app's outgoing connections.
//
// Isolated apps can open no connection at all (ADR 0014). An app that
// needs one service (an AI provider's API, a payment processor) gets an
// HTTPS proxy of its own, given to it in HTTPS_PROXY, and the firewall
// lets it reach that proxy and nothing else. The proxy lets a connection
// through only to a host on the app's list, and never to a private,
// loopback, link-local (cloud metadata) or other internal address, even
// when a listed name resolves to one: it dials the address it checked,
// so a DNS answer cannot change between the check and the connection.
//
// Only HTTPS (CONNECT) is proxied: the app's TLS goes end to end, and the
// proxy sees host names, never content.
package egress

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// MaxHosts is the longest allow list.
const MaxHosts = 20

var hostRe = regexp.MustCompile(`^(\*\.)?([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]{2,63}(:[0-9]{1,5})?$`)

// Check accepts host names like api.openai.com, *.example.com (any
// subdomain, not example.com itself) and host:port (default port 443).
// IP addresses are refused: an allow list names services.
func Check(allow []string) error {
	if len(allow) > MaxHosts {
		return fmt.Errorf("egress: at most %d hosts", MaxHosts)
	}
	for _, h := range allow {
		if !hostRe.MatchString(h) {
			return fmt.Errorf("egress: %q is not a host name like api.example.com, *.example.com or api.example.com:8443", h)
		}
		if _, p, ok := strings.Cut(h, ":"); ok {
			if n, _ := strconv.Atoi(p); n < 1 || n > 65535 {
				return fmt.Errorf("egress: %q has a bad port", h)
			}
		}
	}
	return nil
}

// Allowed reports whether host:port is on the list.
func Allowed(allow []string, host string, port int) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	for _, entry := range allow {
		name, ps, hasPort := strings.Cut(entry, ":")
		want := 443
		if hasPort {
			want, _ = strconv.Atoi(ps)
		}
		if port != want {
			continue
		}
		if suffix, ok := strings.CutPrefix(name, "*."); ok {
			if strings.HasSuffix(host, "."+suffix) {
				return true
			}
		} else if host == name {
			return true
		}
	}
	return false
}

// Public reports whether ip is an address on the internet: not loopback,
// private, link-local (169.254.169.254, the cloud metadata service),
// shared (100.64.0.0/10), unspecified or multicast.
func Public(ip net.IP) bool {
	if ip4 := ip.To4(); ip4 != nil {
		ip = ip4
		if ip4[0] == 0 || (ip4[0] == 100 && ip4[1]&0xc0 == 64) || ip4[0] >= 240 {
			return false
		}
	}
	return !(ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified())
}

// Proxy serves one app copy.
type Proxy struct {
	Allow []string
	// From says who may use the proxy (the app copy's address).
	From func(net.IP) bool
	// Log notes each decision in the app's own log.
	Log func(format string, args ...any)
	// Resolve and Dial default to the system's; tests replace them.
	Resolve func(ctx context.Context, host string) ([]net.IP, error)
	Dial    func(ctx context.Context, network, addr string) (net.Conn, error)

	ln   net.Listener
	wg   sync.WaitGroup
	mu   sync.Mutex
	open map[net.Conn]bool
}

// Listen starts p on addr ("127.0.0.1:0" for a port of its own).
func Listen(addr string, p *Proxy) (*Proxy, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	p.ln, p.open = ln, map[net.Conn]bool{}
	if p.Log == nil {
		p.Log = func(string, ...any) {}
	}
	if p.Resolve == nil {
		p.Resolve = func(ctx context.Context, host string) ([]net.IP, error) {
			return net.DefaultResolver.LookupIP(ctx, "ip", host)
		}
	}
	if p.Dial == nil {
		d := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
		p.Dial = d.DialContext
	}
	p.wg.Add(1)
	go p.serve()
	return p, nil
}

// Port is the port p listens on.
func (p *Proxy) Port() int { return p.ln.Addr().(*net.TCPAddr).Port }

// Close stops p and cuts its connections.
func (p *Proxy) Close() {
	p.ln.Close()
	p.mu.Lock()
	for c := range p.open {
		c.Close()
	}
	p.mu.Unlock()
	p.wg.Wait()
}

func (p *Proxy) track(c net.Conn, on bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if on {
		p.open[c] = true
	} else {
		delete(p.open, c)
	}
}

func (p *Proxy) serve() {
	defer p.wg.Done()
	for {
		c, err := p.ln.Accept()
		if err != nil {
			return
		}
		if ip := c.RemoteAddr().(*net.TCPAddr).IP; p.From != nil && !p.From(ip) {
			c.Close()
			continue
		}
		p.wg.Add(1)
		go func() {
			defer p.wg.Done()
			p.track(c, true)
			defer p.track(c, false)
			defer c.Close()
			p.handle(c)
		}()
	}
}

func refuse(c net.Conn, code int, msg string) {
	fmt.Fprintf(c, "HTTP/1.1 %d %s\r\nContent-Type: text/plain\r\nConnection: close\r\nContent-Length: %d\r\n\r\n%s",
		code, http.StatusText(code), len(msg)+1, msg+"\n")
}

func (p *Proxy) handle(c net.Conn) {
	c.SetReadDeadline(time.Now().Add(30 * time.Second))
	br := bufio.NewReader(c)
	req, err := http.ReadRequest(br)
	if err != nil {
		return
	}
	if req.Method != http.MethodConnect {
		refuse(c, http.StatusMethodNotAllowed, "Haven's egress proxy only forwards HTTPS (CONNECT); use an https:// address")
		p.Log("egress: refused a plain HTTP request to %s (only HTTPS goes out)", req.Host)
		return
	}
	host, ps, err := net.SplitHostPort(req.Host)
	port, _ := strconv.Atoi(ps)
	if err != nil || port == 0 {
		refuse(c, http.StatusBadRequest, "CONNECT needs host:port")
		return
	}
	if !Allowed(p.Allow, host, port) {
		refuse(c, http.StatusForbidden, fmt.Sprintf("%s is not on this app's egress allow list (haven egress APP --allow %s)", req.Host, host))
		p.Log("egress: refused %s (not on the allow list)", req.Host)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ips, err := p.Resolve(ctx, host)
	var target net.IP
	for _, ip := range ips {
		if Public(ip) {
			target = ip
			break
		}
	}
	if target == nil {
		why := "does not resolve"
		if err == nil && len(ips) > 0 {
			why = "resolves only to private or internal addresses"
		}
		refuse(c, http.StatusForbidden, req.Host+" "+why)
		p.Log("egress: refused %s (%s)", req.Host, why)
		return
	}
	up, err := p.Dial(ctx, "tcp", net.JoinHostPort(target.String(), ps))
	if err != nil {
		refuse(c, http.StatusBadGateway, "cannot reach "+req.Host)
		p.Log("egress: %s unreachable: %v", req.Host, err)
		return
	}
	p.track(up, true)
	defer p.track(up, false)
	defer up.Close()
	c.SetReadDeadline(time.Time{})
	if _, err := io.WriteString(c, "HTTP/1.1 200 Connection established\r\n\r\n"); err != nil {
		return
	}
	p.Log("egress: connected to %s (%s)", req.Host, target)
	done := make(chan struct{}, 2)
	go func() { io.Copy(up, br); closeWrite(up); done <- struct{}{} }() // br: bytes the client sent early
	go func() { io.Copy(c, up); closeWrite(c); done <- struct{}{} }()
	<-done
	<-done
}

func closeWrite(c net.Conn) {
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		cw.CloseWrite()
	}
}
