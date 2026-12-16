// Command haven-agent runs on every machine that runs apps. It keeps the
// copies the control plane assigns to this machine running, and reports on
// them.
//
//	haven-agent --name node-1 --control-plane http://10.0.0.5:8090 --token-file /etc/haven/node-token
//
// On the control plane's own machine, --data reads the token from its folder.
package main

import (
	"context"
	"flag"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/Kanchi11/haven/internal/agent"
	"github.com/Kanchi11/haven/internal/auth"
)

func main() {
	home, _ := os.UserHomeDir()
	host, _ := os.Hostname()
	name := flag.String("name", strings.ToLower(strings.Split(host, ".")[0]), "this node's unique name")
	cp := flag.String("control-plane", "http://127.0.0.1:8090", "control plane URL")
	cpData := flag.String("control-plane-data", filepath.Join(home, ".haven"), "the control plane's data folder, to read the node token on the same machine")
	tokenFile := flag.String("token-file", "", "file holding the node token (on other machines)")
	data := flag.String("data", filepath.Join(home, ".haven-agent"), "this agent's folder: builds and app data")
	addr := flag.String("addr", "127.0.0.1", "address routers use to reach this machine's apps")
	capacity := flag.Int("capacity-mb", 2048, "memory the scheduler may place on this machine")
	flag.Parse()

	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	token := os.Getenv("HAVEN_NODE_TOKEN")
	if *tokenFile != "" {
		b, err := os.ReadFile(*tokenFile)
		if err != nil {
			log.Error("reading the token file", "err", err)
			os.Exit(1)
		}
		token = strings.TrimSpace(string(b))
	}
	if token == "" {
		s, err := auth.WaitForSecrets(*cpData, 15*time.Second) // started together with the control plane
		if err != nil {
			log.Error("no node token: pass --token-file, set HAVEN_NODE_TOKEN, or run next to the control plane", "err", err)
			os.Exit(1)
		}
		token = s.NodeToken
	}
	a, err := agent.New(agent.Config{Name: *name, ControlPlane: strings.TrimRight(*cp, "/"), Token: token,
		DataDir: *data, Addr: *addr, CapacityMB: *capacity, Log: log})
	if err != nil {
		log.Error("agent", "err", err)
		os.Exit(1)
	}
	// Ctrl-C or SIGTERM stops this machine's apps gracefully and exits.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	a.Run(ctx)
	log.Info("agent stopped")
}
