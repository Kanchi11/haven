package router

import (
	"crypto/subtle"
	"net/http"
	"net/http/httputil"
	"net/url"
	"path"
	"strings"

	"github.com/Kanchi11/haven/internal/endpoints"
)

// API is the public address of Haven's API, api.<domain>, for the haven
// CLI and other programs. A request must carry the caller's own API token
// (from haven login), which the control plane checks as it checks every
// token; the router adds no identity of its own.
//
// Only the API's user routes pass. The control plane also serves internal
// routes (for routers and node agents) and a development login; none of
// them is reachable here, so this address exposes exactly what a user
// token may already do. The internal token is refused outright, so even a
// leaked copy is useless from the internet.
type API struct {
	ControlPlane  *url.URL
	Endpoints     *endpoints.List // several control planes: overrides ControlPlane
	InternalToken string

	proxy *httputil.ReverseProxy
}

// publicRoute reports whether method and p (a cleaned path) are a user
// route of the API.
func publicRoute(method, p string) bool {
	switch {
	case p == "/v1/whoami" || p == "/v1/nodes":
		return method == http.MethodGet
	case p == "/v1/logout":
		return method == http.MethodPost
	case p == "/v1/apps" || strings.HasPrefix(p, "/v1/apps/"):
		return method == http.MethodGet || method == http.MethodPost || method == http.MethodDelete
	}
	return false
}

func (a *API) init() {
	if a.proxy != nil {
		return
	}
	a.proxy = &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			target := a.ControlPlane
			if a.Endpoints != nil {
				target, _ = url.Parse(a.Endpoints.Base()) // validated by endpoints.Parse
			}
			pr.SetURL(target)
			pr.Out.Host = target.Host
			// Only the caller's token goes on; nothing that could be taken
			// for another identity.
			pr.Out.Header.Del("Cookie")
			for name := range pr.Out.Header {
				n := strings.ToLower(strings.ReplaceAll(name, "_", "-"))
				if n == strings.ToLower(onBehalfHeader) || n == strings.ToLower(userHeader) {
					pr.Out.Header.Del(name)
				}
			}
		},
		FlushInterval: -1, // follow logs and deploys as they stream
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if a.Endpoints != nil && endpoints.Unreachable(err) {
				a.Endpoints.Failed(r.URL.Scheme + "://" + r.URL.Host)
			}
			jsonError(w, http.StatusBadGateway, "the control plane is not reachable")
		},
	}
}

func jsonError(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	w.Write([]byte(`{"error":"` + msg + `"}` + "\n"))
}

func (a *API) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.init()
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	// Paths are compared as the control plane will route them: anything
	// with dot segments, doubled slashes or encoded slashes is refused
	// rather than interpreted.
	p := r.URL.Path
	if r.URL.RawPath != "" || p != path.Clean(p) || strings.Contains(p, "//") || !publicRoute(r.Method, p) {
		jsonError(w, http.StatusNotFound, "no such API route")
		return
	}
	authz := r.Header.Get("Authorization")
	tok, ok := strings.CutPrefix(authz, "Bearer ")
	if !ok || tok == "" {
		h.Set("WWW-Authenticate", `Bearer realm="haven"`)
		jsonError(w, http.StatusUnauthorized, "an API token is required; run: haven login")
		return
	}
	if a.InternalToken != "" && subtle.ConstantTimeCompare([]byte(tok), []byte(a.InternalToken)) == 1 {
		jsonError(w, http.StatusForbidden, "this token is not accepted here")
		return
	}
	a.proxy.ServeHTTP(w, r)
}
