#!/bin/bash
# Shares the tool cache (/opt/hostedtoolcache: Go, Node, Python, Java ... installed by the setup-*
# actions) between all runners through the "toolcache" volume mounted at /toolcache-shared.
#
# Every runner keeps its own tool cache and the volume is only a store between jobs, so a job never
# sees a directory change under it (the setup-* actions delete and rewrite a version directory
# while installing it, which would break a second runner that shares it live).
#
#   pull   before a job: copy versions the shared volume has and this runner lacks
#   push   after a job: publish versions this runner has and the volume lacks
#
# A version is a directory TOOL/VERSION/ARCH plus the marker file TOOL/VERSION/ARCH.complete that
# the actions write last. Entries are published atomically (copy to a temporary name, rename, then
# the marker) and never modified afterwards. This script never fails the job.
LOCAL="${AGENT_TOOLSDIRECTORY:-/opt/hostedtoolcache}"
SHARED="${TOOLCACHE_SHARED_DIR:-/toolcache-shared}"
mode="${1:-}"

log() { echo "toolcache: $*"; }

# Prints the TOOL/VERSION/ARCH of every complete entry under $1, NUL separated.
entries() {
  local root="$1" m
  [ -d "$root" ] || return 0
  find "$root" -mindepth 3 -maxdepth 3 -type f -name '*.complete' -print0 2>/dev/null |
    while IFS= read -r -d '' m; do
      m="${m#"$root"/}"
      printf '%s\0' "${m%.complete}"
    done
}

pull() {
  local rel n=0
  while IFS= read -r -d '' rel; do
    [ -f "$LOCAL/$rel.complete" ] && continue
    rm -rf "${LOCAL:?}/$rel"                          # a leftover from an interrupted install
    mkdir -p "$(dirname "$LOCAL/$rel")"
    if cp -a "$SHARED/$rel" "$LOCAL/$rel" && cp -a "$SHARED/$rel.complete" "$LOCAL/$rel.complete"; then
      n=$((n + 1))
    else
      rm -rf "${LOCAL:?}/$rel" "$LOCAL/$rel.complete"
      log "could not copy $rel from the shared cache"
    fi
  done < <(entries "$SHARED")
  log "pulled $n version(s) from the shared cache"
}

publish() {   # called with the lock held
  local rel tmp n=0
  while IFS= read -r -d '' rel; do
    [ -f "$SHARED/$rel.complete" ] && continue
    tmp="$SHARED/.tmp.$$"
    rm -rf "$tmp"
    if cp -a "$LOCAL/$rel" "$tmp"; then
      mkdir -p "$(dirname "$SHARED/$rel")"
      rm -rf "${SHARED:?}/$rel"                       # an interrupted publish: it has no marker
      mv "$tmp" "$SHARED/$rel" && cp -a "$LOCAL/$rel.complete" "$SHARED/$rel.complete" && n=$((n + 1))
    else
      log "could not publish $rel"
    fi
    rm -rf "$tmp"
  done < <(entries "$LOCAL")
  find "$SHARED" -maxdepth 1 -name '.tmp.*' -mmin +1440 -exec rm -rf {} + 2>/dev/null
  log "published $n version(s) to the shared cache"
}

push() {
  mkdir -p "$SHARED" 2>/dev/null
  (
    flock -w 300 9 || { log "shared cache is busy, skipping"; exit 0; }
    publish
  ) 9>"$SHARED/.lock"
}

# The work runs in a child process so that a hung copy can be stopped with a timeout.
if [ "$mode" = "--run" ]; then
  [ -d "$SHARED" ] && [ -d "$LOCAL" ] || exit 0
  case "${2:-}" in
    pull) pull ;;
    push) push ;;
  esac
  exit 0
fi
case "$mode" in
  pull|push) timeout 900 "$0" --run "$mode" || log "$mode did not finish (exit $?)" ;;
esac
exit 0
