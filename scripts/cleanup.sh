#!/usr/bin/env bash
# Free disk space used by the DinD sidecars and by old images of this stack. Safe for the host:
# it prunes the private Docker daemons inside the sidecars; on the host's own Docker it only
# removes images labelled io.gh-runners.image that nothing uses, and old build cache
# (CLEANUP_HOST=0 turns that part off). `cleanup.sh --host` does only the host part.
#
# Normal run: remove everything unused that is older than CLEANUP_KEEP (default 24h).
# Disk pressure: when the Docker disk is at or above CLEANUP_DISK_PERCENT (default 70%),
# prune harder - everything unused that is older than CLEANUP_PRESSURE_KEEP (default 2h), and
# unused volumes; still at or above CLEANUP_EMERGENCY_PERCENT (default 95%) afterwards, everything
# unused whatever its age. The age limits keep images that running jobs have just built; the
# emergency pass gives that up, because a full disk fails every job anyway.
#
# Install the daily schedule with:  ./run.sh cron install
# Settings can be put in .env (CLEANUP_KEEP, CLEANUP_DISK_PERCENT, CLEANUP_PRESSURE_KEEP,
# CLEANUP_EMERGENCY_PERCENT).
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
EMERGENCY="${CLEANUP_EMERGENCY_PERCENT:-95}"

log() { printf '[%s] %s\n' "$(date -Is)" "$*"; }

# Percentage of the filesystem that holds Docker's data.
disk_percent() {
  local target=/var/lib/docker
  [[ -d "$target" ]] || target=/
  df -P "$target" | awk 'NR == 2 { gsub("%", "", $5); print $5 }'
}

running() { docker compose ps --services --status running 2>/dev/null | grep "^$1-" || true; }

# "ghcr.io/org/img" -> "ghcr.io/org/img:latest" (how `docker image ls` shows an image without a tag).
with_tag() {
  local ref="$1"
  [[ -z "$ref" || "$ref" == *@* ]] && { echo "$ref"; return; }
  [[ "${ref##*/}" == *:* ]] && echo "$ref" || echo "${ref}:latest"
}

# The host's Docker: only images of this stack (label io.gh-runners.image) that no container uses
# and that are not the ones configured now, plus build cache older than CLEANUP_BUILD_CACHE_KEEP.
# Every rebuild (./run.sh update) and every new release image leaves the previous one behind.
host_cleanup() {
  [[ "${CLEANUP_HOST:-1}" == 1 ]] || { log "host images: skipped (CLEANUP_HOST=0)"; return 0; }
  local ref n=0 keep
  keep=" $(with_tag "${RUNNER_IMAGE:-}") $(with_tag "${DASHBOARD_IMAGE:-}") gh-runners:local gh-runners-dashboard:local "
  while IFS= read -r ref; do
    [[ -z "$ref" || "$ref" == *"<none>"* || "$keep" == *" ${ref} "* ]] && continue
    # Without -f Docker refuses to remove an image a container (running or stopped) still uses.
    if docker image rm "$ref" >/dev/null 2>&1; then log "host: removed old image ${ref}"; n=$((n + 1)); fi
  done < <(docker image ls --filter label=io.gh-runners.image --format '{{.Repository}}:{{.Tag}}' 2>/dev/null)
  # Untagged leftovers of earlier builds of this stack.
  docker image prune -f --filter label=io.gh-runners.image >/dev/null 2>&1 || true
  docker builder prune -f --filter "until=${CLEANUP_BUILD_CACHE_KEEP:-168h}" >/dev/null 2>&1 || true
  log "host: ${n} old image(s) removed, untagged images and build cache older than ${CLEANUP_BUILD_CACHE_KEEP:-168h} pruned"
}

if [[ "${1:-}" == --host ]]; then
  host_cleanup
  exit 0
fi

mapfile -t dinds < <(running dind)
mapfile -t runners < <(running runner)
if (( ${#dinds[@]} == 0 )); then
  log "no running DinD sidecars"
  host_cleanup
  exit 0
fi

# prune_dinds UNTIL [volumes]: everything unused in every sidecar daemon that is older than UNTIL
# ("" = whatever its age). Docker refuses an "until" filter together with --volumes, so unused
# volumes are pruned in a separate step (volumes have no age filter; one in use is never removed).
prune_dinds() {
  local until="$1" volumes="${2:-}" svc filter=()
  [[ -n "$until" ]] && filter=(--filter "until=${until}")
  for svc in "${dinds[@]}"; do
    log "pruning ${svc}"
    docker compose exec -T "$svc" docker system prune -af "${filter[@]+"${filter[@]}"}" >/dev/null \
      || log "warning: pruning ${svc} failed"
    if [[ -n "$volumes" ]]; then
      docker compose exec -T "$svc" docker volume prune -af >/dev/null \
        || log "warning: pruning volumes of ${svc} failed"
    fi
  done
}

before="$(disk_percent)"
if (( before >= PRESSURE )); then
  log "disk is at ${before}% (limit ${PRESSURE}%): pruning harder, keeping only the last ${PRESSURE_KEEP}, and unused volumes"
  prune_dinds "$PRESSURE_KEEP" volumes
  # Still (nearly) full: also what is younger. Images a running job uses are kept by Docker.
  if (( $(disk_percent) >= EMERGENCY )); then
    log "disk is still at $(disk_percent)% (emergency limit ${EMERGENCY}%): pruning everything unused, whatever its age"
    prune_dinds "" volumes
  fi
else
  log "disk is at ${before}%: pruning everything unused older than ${KEEP}"
  prune_dinds "$KEEP"
fi

# Old per-job scratch files in the shared work volume (older than a day).
for svc in "${runners[@]}"; do
  docker compose exec -T "$svc" sh -c \
    'find /runner-work/_temp -mindepth 1 -maxdepth 1 -mmin +1440 -exec rm -rf {} + 2>/dev/null || true' \
    || true
done

host_cleanup

after="$(disk_percent)"
log "done: disk ${before}% -> ${after}%"
