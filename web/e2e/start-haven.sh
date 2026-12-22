#!/bin/sh
# Starts a throwaway Haven for the end-to-end tests: control plane and router
# with dev sign-in and the built console, plus one deployed app ("site").
# Run from web/ after `make build` (repo root) and `npm run build`.
set -eu
BIN="${HAVEN_BIN:-../bin}"
DATA="$(mktemp -d)"
export XDG_CONFIG_HOME="$DATA/cli" HAVEN_SERVER=http://127.0.0.1:8090
"$BIN/havend" --data "$DATA" --dev-login &
"$BIN/haven-agent" --name e2e-node --control-plane-data "$DATA" --data "$DATA/agent" &
"$BIN/router" --data "$DATA" --control-plane http://127.0.0.1:8090 --dev-login --console-dir dist &
trap 'kill 0' INT TERM EXIT
for _ in $(seq 1 50); do
  curl -sf http://127.0.0.1:8081/healthz >/dev/null && break
  sleep 0.2
done
"$BIN/haven" login --dev kay@example.com
"$BIN/haven" deploy e2e/fixture-site --name site
# Tell Playwright everything is ready (Node cannot resolve *.localhost, so it
# cannot poll the app itself).
mkdir -p "$DATA/ready" && python3 -m http.server 8799 --bind 127.0.0.1 --directory "$DATA/ready" >/dev/null 2>&1 &
wait
