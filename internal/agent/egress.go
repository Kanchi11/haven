package agent

import (
	"fmt"
	"net"

	"github.com/Kanchi11/haven/internal/agentapi"
	"github.com/Kanchi11/haven/internal/egress"
	"github.com/Kanchi11/haven/internal/runtime"
	"github.com/Kanchi11/haven/internal/sandbox"
)

// startEgress gives one copy its egress proxy and the firewall exception
// to reach it, and points the copy's HTTPS_PROXY at it. A copy in the
// host's network (uid > 0) reaches it on 127.0.0.1; a copy with its own
// network (nw) on the host side of its link. It returns what undoes this.
func (a *Agent) startEgress(asg agentapi.Assignment, spec *runtime.Spec, uid int, nw sandbox.Net, system func(string, ...any)) (func(), error) {
	addr, proxyHost := "127.0.0.1:0", "127.0.0.1"
	from := func(ip net.IP) bool { return ip.IsLoopback() }
	if nw.IP != "" {
		// Bound before the link exists, so on every address; only the
		// copy's own address is served.
		copyIP := net.ParseIP(nw.IP)
		addr, proxyHost = "0.0.0.0:0", nw.HostIP
		from = func(ip net.IP) bool { return ip.Equal(copyIP) }
	}
	p, err := egress.Listen(addr, &egress.Proxy{Allow: asg.Egress, From: from, Log: system})
	if err != nil {
		return nil, err
	}
	var undo func()
	if nw.IP != "" {
		undo, err = sandbox.AllowCopyEgress(nw.IP, p.Port())
	} else {
		undo, err = sandbox.AllowEgress(uid, p.Port())
	}
	if err != nil {
		p.Close()
		return nil, err
	}
	url := fmt.Sprintf("http://%s:%d", proxyHost, p.Port())
	spec.Env = append(spec.Env, "HTTPS_PROXY="+url, "https_proxy="+url, "HTTP_PROXY="+url, "http_proxy="+url,
		"NO_PROXY=localhost,127.0.0.1", "no_proxy=localhost,127.0.0.1", "NODE_USE_ENV_PROXY=1")
	system("egress: may connect to %v through %s", asg.Egress, url)
	return func() { undo(); p.Close() }, nil
}
