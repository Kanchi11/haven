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
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/Kanchi11/haven/internal/router"
	"github.com/Kanchi11/haven/internal/version"
)

type routeFlags []string

func (r *routeFlags) String() string     { return strings.Join(*r, ",") }
func (r *routeFlags) Set(v string) error { *r = append(*r, v); return nil }

func main() {
	listen := flag.String("listen", ":8080", "address for app traffic")
	admin := flag.String("admin", ":8081", "address for health checks")
	controlPlane := flag.String("control-plane", "", "control plane URL to take routes from, e.g. http://127.0.0.1:8090")
	var routes routeFlags
	flag.Var(&routes, "route", "host=backend URL; repeatable (ignored with --control-plane)")
	flag.Parse()

	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := run(*listen, *admin, *controlPlane, routes, log); err != nil {
		log.Error("router stopped", "err", err)
		os.Exit(1)
	}
}

func run(listen, admin, controlPlane string, routes []string, log *slog.Logger) error {
	table := router.NewTable()
	for _, r := range routes {
		host, backend, ok := strings.Cut(r, "=")
		if !ok {
			return fmt.Errorf("bad --route %q, want host=backend", r)
		}
		u, err := url.Parse(backend)
		if err != nil {
			return fmt.Errorf("bad backend in %q: %w", r, err)
		}
		if err := table.Set(host, u); err != nil {
			return fmt.Errorf("route %q: %w", r, err)
		}
	}

	appSrv := &http.Server{
		Addr:              listen,
		Handler:           router.NewHandler(table, log),
		ReadHeaderTimeout: 10 * time.Second, // limits slow-header (Slowloris) attacks
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, "ok %s routes=%d\n", version.Version, table.Len())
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
		go router.Watch(ctx, strings.TrimRight(controlPlane, "/"), table, log)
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
