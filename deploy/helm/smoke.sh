#!/bin/sh
# Smoke test for the Helm chart on a throwaway cluster (CI uses kind):
# deploys an app through the leader, checks the router serves it, then
# kills the leader and checks a standby takes over with the app still live.
# Needs: kubectl, the haven CLI on PATH, a release installed with devLogin=true.
set -eu
NS="${NS:-default}"
REL="${REL:-haven}"
CP="app.kubernetes.io/instance=$REL,app.kubernetes.io/component=control-plane"
XDG_CONFIG_HOME="$(mktemp -d)"
export XDG_CONFIG_HOME HAVEN_SERVER=http://127.0.0.1:8090
PF=""
trap 'kill $PF 2>/dev/null || true' EXIT

leader() {
  for _ in $(seq 1 90); do
    pod=$(kubectl -n "$NS" get pods -l "$CP" -o jsonpath='{range .items[*]}{.metadata.name} {.status.conditions[?(@.type=="Ready")].status}{"\n"}{end}' | awk '$2=="True"{print $1; exit}')
    [ -n "$pod" ] && { echo "$pod"; return; }
    sleep 2
  done
  echo "no control plane became the leader" >&2
  kubectl -n "$NS" get pods -o wide >&2
  return 1
}

forward() {
  kill $PF 2>/dev/null || true
  kubectl -n "$NS" port-forward "pod/$1" 8090:8090 >/dev/null 2>&1 &
  PF="$PF $!"
  for _ in $(seq 1 30); do curl -sf http://127.0.0.1:8090/healthz >/dev/null && return; sleep 1; done
  echo "cannot reach $1" >&2; return 1
}

first=$(leader); echo "leader: $first"
forward "$first"
haven login --dev ci@example.com
haven deploy examples/notes --name notes
kubectl -n "$NS" port-forward "svc/$REL-router" 8080:80 >/dev/null 2>&1 &
PF="$PF $!"
sleep 3
# The app is private, so the router answers every name with a sign-in
# redirect (it never tells a stranger which apps exist). Its admin port says
# which names it knows, from the routing table it took from the control plane.
code=$(curl -s -o /dev/null -w '%{http_code}' -H 'Host: notes.haven.localtest.me' http://127.0.0.1:8080/)
case "$code" in 302|303|401) echo "router asks strangers to sign in ($code)";; *) echo "notes: unexpected $code" >&2; exit 1;; esac
kubectl -n "$NS" port-forward "deploy/$REL-router" 8081:8081 >/dev/null 2>&1 &
PF="$PF $!"
sleep 3
known() { curl -s -o /dev/null -w '%{http_code}' "http://127.0.0.1:8081/tls-allow?domain=$1.haven.localtest.me"; }
[ "$(known notes)" = 200 ] || { echo "the router does not know notes: $(known notes)" >&2; exit 1; }
[ "$(known nothing)" = 403 ] || { echo "the router knows a made-up app: $(known nothing)" >&2; exit 1; }
echo "router's table: notes known, made-up app unknown"

echo "killing the leader $first"
kubectl -n "$NS" delete pod "$first" --wait=false
sleep 3
second=$(leader)
[ "$second" != "$first" ] || { echo "the deleted pod is still the leader" >&2; exit 1; }
echo "new leader: $second"
forward "$second"
haven apps | tee /tmp/apps.txt
grep "^notes " /tmp/apps.txt | grep -q running || { echo "notes is not running after the failover" >&2; exit 1; }
haven deploy examples/notes --name notes   # and the new leader can deploy
echo "smoke test passed"
