#!/bin/bash
# Installs one release built by CI: download, verify its checksum, switch the
# "current" link atomically, restart, health-check, and roll back on failure.
# Run by GitHub Actions through SSM: deploy.sh <git-sha>
set -euo pipefail
export PATH=/snap/bin:/usr/local/bin:/usr/bin:/bin
source /etc/haven/haven.env

sha="${1:-}"
[[ "$sha" =~ ^[0-9a-f]{7,40}$ ]] || { echo "usage: deploy.sh <git sha>"; exit 2; }
root=/opt/haven
dir="$root/releases/$sha"

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
aws s3 cp --only-show-errors --region "$REGION" "s3://$BUCKET/releases/$sha.tar.gz" "$tmp/r.tgz"
aws s3 cp --only-show-errors --region "$REGION" "s3://$BUCKET/releases/$sha.sha256" "$tmp/r.sha256"
echo "$(tr -d ' \n' < "$tmp/r.sha256")  $tmp/r.tgz" | sha256sum -c --quiet -

mkdir -p "$dir"
tar -xzf "$tmp/r.tgz" -C "$dir"
prev=$(readlink -f "$root/current" 2>/dev/null || true)

switch() { ln -sfn "$1" "$root/current.new" && mv -T "$root/current.new" "$root/current"; }
healthy() {
  for _ in $(seq 1 30); do
    if systemctl is-active --quiet havend haven-agent haven-router &&
       curl -fsS -o /dev/null http://127.0.0.1:8090/healthz &&
       curl -fsS -o /dev/null http://127.0.0.1:8081/healthz; then
      return 0
    fi
    sleep 1
  done
  return 1
}

switch "$dir"
systemctl restart havend haven-agent haven-router
if healthy; then
  echo "release $sha is live"
else
  echo "release $sha failed its health check" >&2
  journalctl -u havend -u haven-agent -u haven-router -n 40 --no-pager >&2 || true
  if [[ -n "$prev" && "$prev" != "$dir" ]]; then
    switch "$prev"
    systemctl restart havend haven-agent haven-router
    healthy && echo "rolled back to $(basename "$prev")" >&2
  fi
  exit 1
fi

# Keep the five newest releases.
ls -1dt "$root"/releases/*/ | tail -n +6 | xargs -r rm -rf
