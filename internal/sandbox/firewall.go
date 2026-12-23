//go:build linux

package sandbox

import (
	"bytes"
	"fmt"
	"os/exec"
	"strings"
)

// User ranges. An app with index k runs as RunUID+k and builds as
// BuildUID+k; both are in group RunUID+k, so the app can read what its
// build wrote. The firewall tells runs and builds apart by user.
const (
	RunUID   = 200000
	BuildUID = 250000
	MaxApps  = 50000
)

// Ruleset is the nftables table the agent installs: outgoing connections
// by user. Replies to connections someone else opened (the router's
// requests) always pass; so a running app still serves, but opens nothing.
func Ruleset() string {
	run := fmt.Sprintf("%d-%d", RunUID, RunUID+MaxApps-1)
	build := fmt.Sprintf("%d-%d", BuildUID, BuildUID+MaxApps-1)
	return `table inet haven {
	set private4 {
		type ipv4_addr; flags interval
		elements = { 0.0.0.0/8, 10.0.0.0/8, 100.64.0.0/10, 127.0.0.0/8, 169.254.0.0/16, 172.16.0.0/12, 192.168.0.0/16 }
	}
	set private6 {
		type ipv6_addr; flags interval
		elements = { ::1, fc00::/7, fe80::/10 }
	}
	chain out {
		type filter hook output priority 0; policy accept;
		meta skuid { ` + run + `, ` + build + ` } ct state established,related accept
		# builds: the local DNS resolver, then the internet, never metadata or private networks
		meta skuid ` + build + ` ip daddr 127.0.0.53 meta l4proto { tcp, udp } th dport 53 accept
		meta skuid ` + build + ` ip daddr @private4 reject with icmpx type admin-prohibited
		meta skuid ` + build + ` ip6 daddr @private6 reject with icmpx type admin-prohibited
		meta skuid ` + build + ` accept
		# running apps: no outgoing connections at all
		meta skuid ` + run + ` meta l4proto tcp reject with tcp reset
		meta skuid ` + run + ` reject with icmpx type admin-prohibited
	}
	# copies with their own network (veth hvN): they may answer, never start
	# a connection to the host, the metadata address or anywhere else
	chain copies_in {
		type filter hook input priority 0; policy accept;
		iifname "hv*" ct state established,related accept
		iifname "hv*" drop
	}
	chain copies_fwd {
		type filter hook forward priority 0; policy accept;
		iifname "hv*" drop
		oifname "hv*" drop
	}
}
`
}

// InstallFirewall replaces Haven's nftables table with Ruleset, atomically
// (nft applies a file as one transaction).
func InstallFirewall() error {
	script := "table inet haven\ndelete table inet haven\n" + Ruleset()
	cmd := exec.Command("nft", "-f", "-")
	cmd.Stdin = strings.NewReader(script)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("nft: %v: %s", err, strings.TrimSpace(out.String()))
	}
	return nil
}
