#!/usr/bin/env bash
# Weekly cleanup of the DinD sidecars. Safe for the host: it only prunes the
# private Docker daemons inside the sidecars, never the host's Docker.
#
# crontab:  0 3 * * 0  /opt/gh-runners/scripts/cleanup.sh >> /var/log/gh-runners-cleanup.log 2>&1
set -euo pipefail
cd "$(dirname "$0")/.."

for svc in $(docker compose config --services | grep '^dind-'); do
  echo "[$(date -Is)] pruning $svc"
  docker compose exec -T "$svc" docker system prune -af --filter "until=72h" || true
done
