// Command haven-mcp-gateway puts a policy between AI agents and MCP servers.
//
//	haven-mcp-gateway -policy gateway.policy -listen :8070
//	haven-mcp-gateway -policy gateway.policy -check
//	haven-mcp-gateway -pins pins.json -approve files/search
//
// Agents connect to http://HOST:8070/mcp/<server> instead of the server
// itself. Set HAVEN_MCP_GATEWAY_TOKEN to make agents send it in the
// X-Gateway-Token header.
package main

import (
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"time"

	"github.com/Kanchi11/haven/internal/mcpgw"
)

func main() {
	policyFile := flag.String("policy", "gateway.policy", "the policy file")
	listen := flag.String("listen", "127.0.0.1:8070", "address to serve agents on")
	pins := flag.String("pins", "mcp-pins.json", "where approved tool definitions are kept")
	check := flag.Bool("check", false, "only check the policy file, then exit")
	approve := flag.String("approve", "", "SERVER/TOOL: accept a changed tool definition, then exit")
	flag.Parse()

	if *approve != "" {
		if err := mcpgw.Approve(*pins, *approve); err != nil {
			fmt.Fprintln(os.Stderr, "approve:", err)
			os.Exit(1)
		}
		fmt.Printf("%s will be pinned again, as it is, the next time it is listed\n", *approve)
		return
	}
	f, err := os.Open(*policyFile)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	p, err := mcpgw.Parse(f)
	f.Close()
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", *policyFile, err)
		os.Exit(2)
	}
	if *check {
		fmt.Printf("%s: %d servers, %d rules; pin %v, screen %s\n", *policyFile, len(p.Servers), len(p.Rules), p.Pin, p.Screen)
		return
	}
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	g := &mcpgw.Gateway{Policy: p, PinsFile: *pins, Token: os.Getenv("HAVEN_MCP_GATEWAY_TOKEN"), Log: log}
	mux := http.NewServeMux()
	mux.Handle("/mcp/", g)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok\n")) })
	srv := &http.Server{Addr: *listen, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	log.Info("MCP gateway listening", "addr", *listen, "servers", len(p.Servers), "rules", len(p.Rules))
	if err := srv.ListenAndServe(); err != nil {
		log.Error("serve", "err", err)
		os.Exit(1)
	}
}
