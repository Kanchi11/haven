package egress

import (
	"net"
	"strings"
	"testing"
)

// FuzzAllowed: an allowed host is always on the list, by name or by
// subdomain, and an address literal never is.
func FuzzAllowed(f *testing.F) {
	f.Add("api.openai.com", 443)
	f.Add("x.example.com.", 443)
	f.Add("169.254.169.254", 443)
	f.Add("example.com.evil.net", 443)
	allow := []string{"api.openai.com", "*.example.com", "api.other.com:8443"}
	f.Fuzz(func(t *testing.T, host string, port int) {
		if !Allowed(allow, host, port) {
			return
		}
		h := strings.ToLower(strings.TrimSuffix(host, "."))
		if net.ParseIP(h) != nil {
			t.Fatalf("an address was allowed: %q", host)
		}
		if h != "api.openai.com" && h != "api.other.com" && !strings.HasSuffix(h, ".example.com") {
			t.Fatalf("%q:%d allowed but not listed", host, port)
		}
	})
}
