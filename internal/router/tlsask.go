package router

import (
	"net/http"
	"strings"
)

// TLSAsk answers the question a TLS terminator (Caddy's on-demand TLS) asks
// before it obtains a certificate for a name: "is this name yours?". Only the
// sign-in, console and API hosts and hosts of existing apps (awake or asleep) get a
// yes. Without this check, anyone pointing many names at the server could make
// it request certificates for them, exhausting the certificate authority's
// rate limits for the real names.
func TLSAsk(table *Table, domain string) http.HandlerFunc {
	domain = strings.ToLower(strings.TrimSuffix(domain, "."))
	return func(w http.ResponseWriter, r *http.Request) {
		name := strings.ToLower(strings.TrimSuffix(r.URL.Query().Get("domain"), "."))
		switch {
		case name == "":
			http.Error(w, "missing domain", http.StatusBadRequest)
		case name == "login."+domain || name == "console."+domain || name == "api."+domain:
			w.WriteHeader(http.StatusOK)
		case !strings.HasSuffix(name, "."+domain) || strings.Count(strings.TrimSuffix(name, "."+domain), ".") > 0:
			http.Error(w, "not a name under "+domain, http.StatusForbidden)
		default:
			if _, err := table.Lookup(name); err != nil {
				http.Error(w, "no such app", http.StatusForbidden)
				return
			}
			w.WriteHeader(http.StatusOK)
		}
	}
}
