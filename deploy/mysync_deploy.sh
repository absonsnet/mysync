#!/bin/bash
# MySync server deploy: checks out an explicit server-vX.Y.Z tag, builds to
# a temporary binary, swaps it in, restarts, verifies healthz, and rolls
# back to the previous binary on failure. Never deploys main, so untested
# work there cannot reach production. See docs/RELEASING.md.
#
# Usage: mysync_deploy.sh refs/tags/server-v1.3.0
#        mysync_deploy.sh server-v1.3.0
set -euo pipefail

APP="/home/absons/apps/mysync"
ENV_FILE="/etc/secrets/mysync.env"
SERVICE="mysync"
HEALTHZ="http://127.0.0.1:8787/healthz"

ref="${1:-}"
tag="${ref#refs/tags/}"
if ! [[ "$tag" =~ ^server-v[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
  echo "Refusing to deploy: '$ref' is not a server-vX.Y.Z tag"
  exit 1
fi
version="${tag#server-}"   # plain vX.Y.Z, no routing prefix

LOG="/home/absons/logs/mysync_deploy.log"
exec >> "$LOG" 2>&1


# One deploy at a time.
exec 9>"/tmp/mysync-deploy.lock"
if ! flock -n 9; then
  echo "Another deploy is already running; refusing to start"
  exit 1
fi

echo "=============================="
echo "MYSYNC SERVER DEPLOY START $(date) tag=$tag"
echo "=============================="

set -a
# shellcheck disable=SC1090
source "$ENV_FILE"
set +a

cd "$APP"
echo "Fetching tags..."
git fetch --force --tags --prune origin
if [ -f "$(git rev-parse --git-dir)/shallow" ]; then
  git fetch --unshallow --tags origin || true
fi
echo "Checking out $tag (detached)..."
git checkout --force "$tag"
commit="$(git rev-parse --short HEAD)"
echo "Deploying server $version ($commit)"

echo "Building to temporary binary..."
(
  cd server
  CGO_ENABLED=0 go build -trimpath \
    -ldflags "-s -w -X mysync-server/internal/api.Version=${version} -X mysync-server/internal/api.Commit=${commit}" \
    -o mysync-server.new ./cmd
)

# Back up the live binary, then swap atomically (same filesystem rename).
if [ -f server/mysync-server ]; then
  cp -a server/mysync-server server/mysync-server.prev
fi
mv server/mysync-server.new server/mysync-server

echo "Restarting $SERVICE..."
sudo systemctl restart "$SERVICE"

echo "Verifying healthz reports $version ($commit)..."
for _ in $(seq 1 30); do
  if curl -sf --max-time 5 "$HEALTHZ" | grep -q "\"version\":\"${version} (${commit})\""; then
    echo "MYSYNC SERVER DEPLOY COMPLETE $(date) $version ($commit)"
    exit 0
  fi
  sleep 2
done

echo "Healthz did not confirm $version ($commit); rolling back"
if [ -f server/mysync-server.prev ]; then
  mv server/mysync-server.prev server/mysync-server
  sudo systemctl restart "$SERVICE"
  echo "Rolled back to previous binary"
fi
exit 1
