#!/bin/bash
# Frees the disk a job used, so it does not wait for the daily cleanup. Never fails the job.
#
#   after-job  (job-completed hook) the job's checkout and temporary files, and the stopped
#              containers, unused networks and anonymous volumes in this runner's Docker daemon.
#              Containers that are still running are left alone here: the runner stops its own
#              service containers after the hook.
#   start      (container start, before the runner registers) everything a previous job left:
#              all of the work directory except the downloaded actions, and every container in
#              this runner's Docker daemon, running or not. Covers jobs that were killed.
#
# Images and the build cache are kept on purpose: they make the next build fast. The daily
# cleanup (./run.sh cleanup) removes the old ones. JOB_CLEANUP=0 turns this off.
set -u
mode="${1:-}"
WORK="${RUNNER_WORKDIR:-}"
log() { echo "job-cleanup: $*"; }

[ "${JOB_CLEANUP:-1}" = 0 ] && exit 0
case "$mode" in after-job|start) ;; *) log "usage: $0 after-job|start"; exit 0 ;; esac

# The work directory must be a real absolute directory and never the filesystem root.
work_ok() {
  case "$WORK" in /|/.|//*|"") return 1 ;; /*) ;; *) return 1 ;; esac
  case "$WORK" in *..*) return 1 ;; esac
  [ -d "$WORK" ] && [ ! -L "$WORK" ]
}

clean_work() {
  local e name n=0
  work_ok || { log "skipping files: RUNNER_WORKDIR '${WORK}' is not a usable directory"; return 0; }
  for e in "$WORK"/* "$WORK"/.[!.]* "$WORK"/..?*; do
    [ -e "$e" ] || [ -L "$e" ] || continue
    name="${e##*/}"
    case "$mode:$name" in
      *:_actions) continue ;;                          # downloaded actions: reused by the next job
      after-job:_*) [ "$name" = _temp ] || continue ;; # the runner still uses its own files now
    esac
    if [ "$mode:$name" = after-job:_temp ]; then   # the runner expects _temp to exist
      find "$e" -mindepth 1 -maxdepth 1 -exec rm -rf {} + 2>/dev/null
    else
      rm -rf "$e" 2>/dev/null
    fi
    n=$((n + 1))
  done
  log "removed ${n} item(s) from ${WORK}"
}

clean_docker() {
  local d="timeout 60 docker" ids
  command -v docker >/dev/null 2>&1 || return 0
  # Only the runner's own sidecar daemon (docker-compose.yml: DOCKER_HOST=tcp://localhost:2375),
  # never a host's Docker socket: there "every container" would mean everything on the machine.
  case "${DOCKER_HOST:-}" in
    tcp://localhost:*|tcp://127.0.0.1:*) ;;
    *) log "DOCKER_HOST is not this runner's sidecar daemon; skipping containers"; return 0 ;;
  esac
  if ! $d info >/dev/null 2>&1; then
    log "Docker daemon not reachable; skipping containers"
    return 0
  fi
  if [ "$mode" = start ]; then
    ids="$($d ps -aq 2>/dev/null)"
    # shellcheck disable=SC2086
    [ -n "$ids" ] && $d rm -f -v $ids >/dev/null 2>&1
  fi
  $d container prune -f >/dev/null 2>&1
  $d network prune -f >/dev/null 2>&1
  $d volume prune -f >/dev/null 2>&1   # anonymous volumes only (Docker 23+)
  log "Docker: containers, networks and anonymous volumes cleaned"
}

clean_work
clean_docker
exit 0
