package router

import (
	"github.com/Kanchi11/haven/internal/endpoints"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path"
	"strings"
)

// Console serves the web dashboard at console.<domain>, behind the gate's
// login wall. It is a backend-for-frontend: the browser talks only to this
// host, and calls under /api/ are forwarded to the control plane on behalf
// of the signed-in user. No API token ever reaches the browser, and every
// permission check of the API still applies to that user.
type Console struct {
	ControlPlane *url.URL
	Endpoints    *endpoints.List // several control planes: overrides ControlPlane
	Token        string          // the internal token
	Dir          string          // the built dashboard (web/dist); "" shows a placeholder

	proxy *httputil.ReverseProxy
}

// CSRFHeader must be present on every state-changing API call. Browsers do
// not let another site add custom headers to a cross-site request without a
// CORS preflight, which this host never approves; with SameSite=Lax cookies,
// this closes cross-site request forgery twice over.
const CSRFHeader = "X-Haven-CSRF"

// onBehalfHeader tells the control plane which user the console acts for.
// The control plane believes it only together with the internal token.
const onBehalfHeader = "X-Haven-On-Behalf-Of"

// contentSecurityPolicy allows only the console's own scripts, styles and
// API: no inline scripts, no third-party code, no framing.
const contentSecurityPolicy = "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; " +
	"connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'; object-src 'none'"

func (c *Console) init() {
	if c.proxy != nil {
		return
	}
	c.proxy = &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			user := pr.In.Header.Get(userHeader)
			target := c.ControlPlane
			if c.Endpoints != nil {
				target, _ = url.Parse(c.Endpoints.Base()) // validated by endpoints.Parse
			}
			pr.SetURL(target)
			pr.Out.URL.Path = strings.TrimPrefix(pr.In.URL.Path, "/api")
			pr.Out.URL.RawPath = ""
			pr.Out.Host = target.Host
			pr.Out.Header.Set("Authorization", "Bearer "+c.Token)
			pr.Out.Header.Set(onBehalfHeader, user)
			// The control plane needs neither the browser's cookies nor
			// anything it could mistake for identity.
			pr.Out.Header.Del("Cookie")
			pr.Out.Header.Del(userHeader)
			for name := range pr.Out.Header { // any other spelling of the identity headers
				n := strings.ToLower(strings.ReplaceAll(name, "_", "-"))
				if (n == strings.ToLower(onBehalfHeader) || n == strings.ToLower(userHeader)) && name != onBehalfHeader {
					pr.Out.Header.Del(name)
				}
			}
		},
		FlushInterval: -1, // stream server-sent events (live logs) without buffering
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if c.Endpoints != nil && endpoints.Unreachable(err) {
				// r is the outgoing request: its URL is the base it was sent to.
				c.Endpoints.Failed(r.URL.Scheme + "://" + r.URL.Host)
			}
			http.Error(w, `{"error":"the control plane is not reachable"}`, http.StatusBadGateway)
		},
	}
}

// ServeHTTP handles a request the gate has already authenticated (the user
// is in X-Haven-User).
func (c *Console) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c.init()
	h := w.Header()
	h.Set("Content-Security-Policy", contentSecurityPolicy)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "same-origin")
	h.Set("X-Frame-Options", "DENY")

	if strings.HasPrefix(r.URL.Path, "/api/") {
		h.Set("Cache-Control", "no-store")
		if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Header.Get(CSRFHeader) != "1" {
			http.Error(w, `{"error":"missing `+CSRFHeader+` header"}`, http.StatusForbidden)
			return
		}
		// The internal endpoints are for the router itself, never the browser.
		for _, p := range []string{"/api/v1/routes", "/api/v1/check", "/api/v1/tokens", "/api/v1/dev/"} {
			if strings.HasPrefix(r.URL.Path, p) {
				http.NotFound(w, r)
				return
			}
		}
		c.proxy.ServeHTTP(w, r)
		return
	}
	c.serveFile(w, r)
}

// serveFile serves the built single-page app: real files as they are, and
// index.html for any other path, so client-side routes survive a reload.
func (c *Console) serveFile(w http.ResponseWriter, r *http.Request) {
	if c.Dir == "" {
		page(w, "Haven console", "The dashboard is not built on this machine.", "cd web && npm ci && npm run build", "", "")
		return
	}
	clean := path.Clean("/" + r.URL.Path)
	full := c.Dir + clean
	if st, err := os.Stat(full); err != nil || st.IsDir() || strings.Contains(clean, "/.") {
		full = c.Dir + "/index.html"
	}
	if strings.HasPrefix(clean, "/assets/") && full != c.Dir+"/index.html" {
		// Vite puts a content hash in asset names, so they never change.
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		w.Header().Set("Cache-Control", "no-cache")
	}
	http.ServeFile(w, r, full)
}
