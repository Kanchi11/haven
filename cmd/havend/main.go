// Command havend runs Haven's control plane on one machine: the API the CLI
// talks to, the builder, the reconciler that keeps apps running, and the
// permission store. Every API call needs a token (haven login).
//
//	havend --data ~/.haven --listen 127.0.0.1:8090
//
// Run the router next to it with --control-plane http://127.0.0.1:8090.
package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/Kanchi11/haven/internal/controlplane"
	"github.com/Kanchi11/haven/internal/version"
)

func main() {
	home, _ := os.UserHomeDir()
	listen := flag.String("listen", "127.0.0.1:8090", "API address (M1 has no login: keep it on 127.0.0.1)")
	data := flag.String("data", filepath.Join(home, ".haven"), "folder for state and app files")
	domain := flag.String("domain", "localhost", "apps are served at <app>.<domain>")
	publicPort := flag.Int("public-port", 8080, "the router's port, used in app URLs")
	devLogin := flag.Bool("dev-login", false, "allow password-less sign-in from this machine (haven login --dev EMAIL)")
	flag.Parse()

	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if *devLogin {
		log.Warn("dev login is on: anyone on this machine can sign in as anyone")
	}
	if err := run(*listen, controlplane.Config{DataDir: *data, Domain: *domain, PublicPort: *publicPort, DevLogin: *devLogin, Log: log}); err != nil {
		log.Error("havend stopped", "err", err)
		os.Exit(1)
	}
}

func run(listen string, cfg controlplane.Config) error {
	if host, _, err := net.SplitHostPort(listen); err == nil {
		if ip := net.ParseIP(host); host == "" || (ip != nil && !ip.IsLoopback()) {
			cfg.Log.Warn("the API has no login yet; anyone who can reach this address can deploy code", "listen", listen)
		}
	}
	cp, err := controlplane.New(cfg)
	if err != nil {
		return err
	}
	srv := &http.Server{Addr: listen, Handler: cp.Handler(), ReadHeaderTimeout: 10 * time.Second}
	errc := make(chan error, 1)
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errc <- err
		}
	}()
	cfg.Log.Info("havend started", "listen", listen, "data", cfg.DataDir, "version", version.Version)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	select {
	case err = <-errc:
	case <-ctx.Done():
	}
	cfg.Log.Info("shutting down: stopping apps")
	// Close first: it ends the routers' long polls and stops every app;
	// then the HTTP server has no long requests left to wait for.
	cp.Close()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return errors.Join(err, srv.Shutdown(shutdownCtx))
}
