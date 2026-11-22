#!/usr/bin/env bash
# Free disk space used by the DinD sidecars. Safe for the host: it only prunes the private
# Docker daemons inside the sidecars, never the host's own Docker.
#
# Normal run: remove everything unused that is older than CLEANUP_KEEP (default 24h).
# Disk pressure: when the Docker disk is at or above CLEANUP_DISK_PERCENT (default 70%),
# prune harder - everything unused that is older than CLEANUP_PRESSURE_KEEP (default 2h),
# including unused volumes. Anything younger is kept so that jobs that are running right now
# do not lose images they have just built.
#
# Install the daily schedule with:  ./run.sh cron install
# Settings can be put in .env (CLEANUP_KEEP, CLEANUP_DISK_PERCENT, CLEANUP_PRESSURE_KEEP).
set -euo pipefail
cd "$(dirname "$0")/.."

if [[ -f .env ]]; then
  set -a
  # .env is created at runtime and is not in the repository, so shellcheck cannot follow it.
  # shellcheck source=/dev/null
  . ./.env
  set +a
fi

KEEP="${CLEANUP_KEEP:-24h}"
PRESSURE="${CLEANUP_DISK_PERCENT:-70}"
PRESSURE_KEEP="${CLEANUP_PRESSURE_KEEP:-2h}"

log() { printf '[%s] %s\n' "$(date -Is)" "$*"; }

# Percentage of the filesystem that holds Docker's data.
disk_percent() {
  local target=/var/lib/docker
  [[ -d "$target" ]] || target=/
  df -P "$target" | awk 'NR == 2 { gsub("%", "", $5); print $5 }'
}

running() { docker compose ps --services --status running 2>/dev/null | grep "^$1-" || true; }

mapfile -t dinds < <(running dind)
mapfile -t runners < <(running runner)
if (( ${#dinds[@]} == 0 )); then
  log "no running DinD sidecars; nothing to clean"
  exit 0
fi

before="$(disk_percent)"
keep="$KEEP"
extra=()
if (( before >= PRESSURE )); then
  log "disk is at ${before}% (limit ${PRESSURE}%): pruning harder, keeping only the last ${PRESSURE_KEEP}"
  keep="$PRESSURE_KEEP"
  extra=(--volumes)
else
  log "disk is at ${before}%: pruning everything unused older than ${KEEP}"
fi

for svc in "${dinds[@]}"; do
  log "pruning ${svc}"
  docker compose exec -T "$svc" docker system prune -af "${extra[@]+"${extra[@]}"}" --filter "until=${keep}" \
    || log "warning: pruning ${svc} failed"
done

# Old per-job scratch files in the shared work volume (older than a day).
for svc in "${runners[@]}"; do
  docker compose exec -T "$svc" sh -c \
    'find /runner-work/_temp -mindepth 1 -maxdepth 1 -mmin +1440 -exec rm -rf {} + 2>/dev/null || true' \
    || true
done

after="$(disk_percent)"
log "done: disk ${before}% -> ${after}%"
