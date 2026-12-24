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
	"fmt"
	"github.com/Kanchi11/haven/internal/backup"
	"github.com/Kanchi11/haven/internal/jobs"
	"github.com/Kanchi11/haven/internal/leader"
	"github.com/Kanchi11/haven/internal/oci"
	"github.com/Kanchi11/haven/internal/scan"
	"github.com/Kanchi11/haven/internal/store"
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
	if len(os.Args) > 1 && (os.Args[1] == "backup" || os.Args[1] == "restore") {
		os.Exit(backupCmd(os.Args[1], os.Args[2:], filepath.Join(home, ".haven")))
	}
	listen := flag.String("listen", "127.0.0.1:8090", "API address (M1 has no login: keep it on 127.0.0.1)")
	data := flag.String("data", filepath.Join(home, ".haven"), "folder for state and app files")
	domain := flag.String("domain", "localhost", "apps are served at <app>.<domain>")
	publicPort := flag.Int("public-port", 8080, "the router's port, used in app URLs")
	devLogin := flag.Bool("dev-login", false, "allow password-less sign-in from this machine (haven login --dev EMAIL)")
	sleepAfter := flag.Duration("sleep-after", 15*time.Minute, "put apps to sleep after this long without requests (0: never)")
	plainRegistries := flag.String("plain-http-registries", "", "development: comma-separated registries on this machine to reach over plain HTTP")
	postgres := flag.String("postgres", os.Getenv("HAVEN_POSTGRES"), "keep state in this Postgres database (default $HAVEN_POSTGRES); several havend may share it, one leads")
	leaseTTL := flag.Duration("lease", 5*time.Second, "with --postgres: leadership lease length")
	flag.Parse()
	if *sleepAfter == 0 {
		*sleepAfter = -1
	}

	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if *devLogin {
		log.Warn("dev login is on: anyone on this machine can sign in as anyone")
	}
	cfg := controlplane.Config{DataDir: *data, Domain: *domain, PublicPort: *publicPort, DevLogin: *devLogin, SleepAfter: *sleepAfter, Log: log}
	plain, err := oci.LocalPlainHosts(*plainRegistries)
	if err != nil {
		log.Error("flags", "err", err)
		os.Exit(2)
	}
	cfg.Vulns = &scan.OSV{} // api.osv.dev
	cfg.Registry = &oci.Client{HTTP: &http.Client{Timeout: 30 * time.Second}, PlainHosts: plain}
	if *postgres != "" {
		err = runLeader(*listen, *postgres, *leaseTTL, cfg)
	} else {
		err = run(*listen, cfg, nil)
	}
	if err != nil {
		log.Error("havend stopped", "err", err)
		os.Exit(1)
	}
}

// runLeader keeps state in Postgres: it waits until it holds the leadership
// lease, then runs the control plane. If the lease is lost it stops at once
// (its writes are refused anyway) and exits, so a supervisor restarts it as a
// standby. On a planned shutdown it resigns, so a standby takes over without
// waiting for the lease to expire.
func runLeader(listen, dsn string, ttl time.Duration, cfg controlplane.Config) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	pg, err := store.OpenPostgres(ctx, dsn)
	if err != nil {
		return err
	}
	defer pg.Close()
	el := &leader.Elector{Pool: pg.Pool(), Name: "control-plane", Holder: leader.NewHolderID(), TTL: ttl, Log: cfg.Log}
	term, err := el.Campaign(ctx)
	if err != nil {
		return nil // interrupted while standing by
	}
	pg.SetFence(store.Fence{Name: el.Name, Holder: el.Holder, Term: term})
	if err := pg.Reload(ctx); err != nil {
		return err
	}
	cfg.Log.Info("leading", "term", term, "holder", el.Holder)
	holdCtx, release := context.WithCancel(context.Background())
	defer release()
	lost := el.Hold(holdCtx, term)
	cfg.Store, cfg.Blobs, cfg.Jobs = pg, pg, jobs.NewPostgres(pg.Pool())
	err = run(listen, cfg, lost)
	release()
	rctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	el.Resign(rctx, term)
	return err
}

func run(listen string, cfg controlplane.Config, lost <-chan struct{}) error {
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
	case <-lost: // nil without Postgres: never ready
		err = errors.New("leadership lost")
	}
	cfg.Log.Info("shutting down: stopping apps")
	// Close first: it ends the routers' long polls and stops every app;
	// then the HTTP server has no long requests left to wait for.
	cp.Close()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return errors.Join(err, srv.Shutdown(shutdownCtx))
}

// backupCmd: havend backup [-data DIR] -out FILE (- for stdout), and
// havend restore -in FILE -data NEW_DIR. A backup can be taken while havend
// runs; a restore goes into an empty folder, then havend starts on it.
func backupCmd(cmd string, args []string, defaultData string) int {
	fs := flag.NewFlagSet("havend "+cmd, flag.ContinueOnError)
	data := fs.String("data", defaultData, "the control plane's data folder")
	out := fs.String("out", "", "backup: archive to write (- for standard output)")
	in := fs.String("in", "", "restore: archive to read")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	switch cmd {
	case "backup":
		if *out == "" {
			fmt.Fprintln(os.Stderr, "usage: havend backup [-data DIR] -out FILE")
			return 2
		}
		w := os.Stdout
		if *out != "-" {
			f, err := os.OpenFile(*out+".tmp", os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 1
			}
			defer f.Close()
			w = f
		}
		m, err := backup.Create(*data, w)
		if err == nil && *out != "-" {
			if err = w.Sync(); err == nil {
				err = os.Rename(*out+".tmp", *out)
			}
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "backup failed:", err)
			return 1
		}
		fmt.Fprintf(os.Stderr, "backed up %d files from %s\n", len(m.Files), *data)
	case "restore":
		if *in == "" {
			fmt.Fprintln(os.Stderr, "usage: havend restore -in FILE -data NEW_DIR")
			return 2
		}
		f, err := os.Open(*in)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		defer f.Close()
		m, err := backup.Restore(f, *data)
		if err != nil {
			fmt.Fprintln(os.Stderr, "restore failed:", err)
			return 1
		}
		fmt.Fprintf(os.Stderr, "restored %d files into %s (backup of %s)\n", len(m.Files), *data, m.Created.Format(time.RFC3339))
	}
	return 0
}
