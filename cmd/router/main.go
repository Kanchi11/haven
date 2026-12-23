// Command router runs Haven's edge router.
//
// Routes come from the control plane (--control-plane), which the router
// watches, or from --route flags for testing without one.
//
//	router --control-plane http://127.0.0.1:8090
//	router --route notes.localhost=http://127.0.0.1:9001
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"github.com/Kanchi11/haven/internal/endpoints"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Kanchi11/haven/internal/auth"
	"github.com/Kanchi11/haven/internal/ratelimit"
	"github.com/Kanchi11/haven/internal/router"
	"github.com/Kanchi11/haven/internal/version"
)

type routeFlags []string

func (r *routeFlags) String() string     { return strings.Join(*r, ",") }
func (r *routeFlags) Set(v string) error { *r = append(*r, v); return nil }

func main() {
	listen := flag.String("listen", ":8080", "address for app traffic")
	admin := flag.String("admin", ":8081", "address for health checks")
	controlPlane := flag.String("control-plane", "", "control plane URL(s) to take routes from, comma-separated when several share Postgres, e.g. http://127.0.0.1:8090")
	home, _ := os.UserHomeDir()
	data := flag.String("data", filepath.Join(home, ".haven"), "the control plane's data folder (for its shared secrets)")
	domain := flag.String("domain", "localhost", "apps are served at <app>.<domain>; sign-in at login.<domain>")
	cacheMB := flag.Int("cache-mb", 64, "memory for the shared HTTP cache, in MiB (0: no cache)")
	publicPort := flag.Int("public-port", 0, "port in public URLs (default: the --listen port)")
	https := flag.Bool("https", false, "public URLs use https (TLS terminated in front of the router)")
	devLogin := flag.Bool("dev-login", false, "allow password-less sign-in (your own machine only)")
	trustProxy := flag.Bool("trust-proxy", false, "a TLS proxy on this machine forwards requests: take client addresses from X-Forwarded-For")
	issuer := flag.String("oidc-issuer", "", "OpenID Connect provider, e.g. https://accounts.google.com")
	clientID := flag.String("oidc-client-id", "", "OAuth client ID from the provider")
	consoleDir := flag.String("console-dir", "", "the built dashboard (web/dist), served at console.<domain>")
	rate := flag.Float64("rate", 50, "requests per second each user may send to each app (0: no limit)")
	burst := flag.Float64("burst", 100, "short bursts allowed above --rate")
	var routes routeFlags
	flag.Var(&routes, "route", "host=backend[,backend...]; repeatable (testing without a control plane; no login wall)")
	flag.Parse()

	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	opts := options{listen: *listen, admin: *admin, controlPlane: *controlPlane, routes: routes, data: *data,
		domain: *domain, publicPort: *publicPort, https: *https, devLogin: *devLogin, trustProxy: *trustProxy,
		issuer: *issuer, clientID: *clientID, clientSecret: os.Getenv("HAVEN_OIDC_CLIENT_SECRET"), consoleDir: *consoleDir, rate: *rate, burst: *burst, cacheMB: *cacheMB}
	if err := run(opts, log); err != nil {
		log.Error("router stopped", "err", err)
		os.Exit(1)
	}
}

type options struct {
	listen, admin, controlPlane string
	routes                      []string
	data, domain                string
	trustProxy                  bool
	publicPort, cacheMB         int
	https, devLogin             bool
	issuer, clientID            string
	clientSecret                string // from HAVEN_OIDC_CLIENT_SECRET, never a flag (flags show in ps)
	consoleDir                  string
	rate, burst                 float64
}

func run(o options, log *slog.Logger) error {
	listen, admin, controlPlane, routes := o.listen, o.admin, o.controlPlane, o.routes
	table := router.NewTable()
	for _, r := range routes {
		host, backends, ok := strings.Cut(r, "=")
		if !ok {
			return fmt.Errorf("bad --route %q, want host=backend[,backend...]", r)
		}
		var us []*url.URL
		for _, b := range strings.Split(backends, ",") {
			u, err := url.Parse(b)
			if err != nil || u.Host == "" {
				return fmt.Errorf("bad backend %q in %q", b, r)
			}
			us = append(us, u)
		}
		if err := table.Set(host, us...); err != nil {
			return fmt.Errorf("route %q: %w", r, err)
		}
	}

	proxyHandler := router.NewHandler(table, log)
	if o.cacheMB > 0 {
		proxyHandler.EnableCache(router.NewCache(int64(o.cacheMB) << 20))
	}
	var handler http.Handler = proxyHandler
	activity := router.NewActivity()
	var gate *router.Gate
	var internalToken string
	var cps *endpoints.List
	if controlPlane != "" {
		var err error
		if cps, err = endpoints.Parse(controlPlane); err != nil {
			return fmt.Errorf("bad --control-plane: %w", err)
		}
	}
	if controlPlane != "" {
		secrets, err := auth.WaitForSecrets(o.data, 15*time.Second)
		if err != nil {
			return fmt.Errorf("reading the control plane's secrets in %s (is havend running with the same --data?): %w", o.data, err)
		}
		internalToken = secrets.InternalToken
		scheme := "http"
		if o.https {
			scheme = "https"
		}
		port := o.publicPort
		if port == 0 {
			_, p, _ := net.SplitHostPort(listen)
			port, _ = strconv.Atoi(p)
		}
		gate = &router.Gate{Key: secrets.SessionKey, Domain: o.domain, Port: port, Scheme: scheme, DevLogin: o.devLogin, TrustProxy: o.trustProxy, Log: log,
			Access: &router.ControlPlane{Endpoints: cps, Token: secrets.InternalToken}}
		if o.issuer != "" {
			redirect := fmt.Sprintf("%s://login.%s:%d/oidc/callback", scheme, o.domain, port)
			if (scheme == "http" && port == 80) || (scheme == "https" && port == 443) {
				redirect = fmt.Sprintf("%s://login.%s/oidc/callback", scheme, o.domain)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			gate.OIDC, err = auth.Discover(ctx, o.issuer, o.clientID, o.clientSecret, redirect)
			cancel()
			if err != nil {
				return err
			}
			log.Info("sign-in provider ready", "issuer", o.issuer, "redirect_uri", redirect)
		}
		cpURL, err := url.Parse(cps.Base())
		if err != nil {
			return fmt.Errorf("bad --control-plane: %w", err)
		}
		if o.rate > 0 {
			gate.AppLimit = ratelimit.New(o.rate, max(o.burst, 1))
		}
		gate.LoginLimit = ratelimit.New(1, 20) // sign-in attempts per client address
		gate.API = &router.API{ControlPlane: cpURL, Endpoints: cps, InternalToken: secrets.InternalToken}
		// Sleeping apps wake on a request, after the gate has checked who is
		// asking: strangers cannot wake (and run up the cost of) an app.
		cp := gate.Access.(*router.ControlPlane)
		proxyHandler.EnableSleep(cp.Wake, 30*time.Second, activity)
		gate.Console = &router.Console{ControlPlane: cpURL, Endpoints: cps, Token: secrets.InternalToken, Dir: o.consoleDir}
		log.Info("console", "url", fmt.Sprintf("%s://console.%s:%d", scheme, o.domain, port), "files", o.consoleDir)
		if gate.OIDC == nil && !o.devLogin {
			log.Warn("no sign-in method: start with --oidc-issuer, or --dev-login on your own machine")
		}
		if o.devLogin {
			log.Warn("dev login is on: anyone who can reach the router can sign in as anyone")
		}
		handler = gate.Wrap(handler)
	}
	appSrv := &http.Server{
		Addr:              listen,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second, // limits slow-header (Slowloris) attacks
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, "ok %s routes=%d\n", version.Version, table.Len())
	})
	mux.HandleFunc("GET /tls-allow", router.TLSAsk(table, o.domain))              // for Caddy's on-demand TLS
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, _ *http.Request) { // Prometheus
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		proxyHandler.Metrics().WritePrometheus(w)
	})
	adminSrv := &http.Server{Addr: admin, Handler: mux, ReadHeaderTimeout: 5 * time.Second}

	errc := make(chan error, 2)
	for _, s := range []*http.Server{appSrv, adminSrv} {
		go func(s *http.Server) {
			if err := s.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errc <- err
			}
		}(s)
	}
	log.Info("router started", "listen", listen, "admin", admin, "routes", table.Len(), "version", version.Version)

	// Stop on Ctrl-C or SIGTERM (what Docker and Kubernetes send), letting
	// in-flight requests finish for up to 10 seconds.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if controlPlane != "" {
		go router.WatchEndpoints(ctx, cps, internalToken, table, log, gate.ForgetAccess)
		go router.ReportActivity(ctx, gate.Access.(*router.ControlPlane), activity, 5*time.Second, log)
	}
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	log.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return errors.Join(appSrv.Shutdown(shutdownCtx), adminSrv.Shutdown(shutdownCtx))
}
