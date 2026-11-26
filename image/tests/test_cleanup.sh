#!/bin/bash
# The checks are written as eval '...' on purpose: they are evaluated when check runs.
# shellcheck disable=SC2016,SC2317,SC2329
# Tests for scripts/cleanup.sh. Fake `docker` and `df` on PATH: the fake docker refuses an "until"
# filter together with --volumes, exactly like the real one, and df reports disk levels in turn.
set -u
ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
T="$(mktemp -d)"
trap 'rm -rf "$T"' EXIT
fail=0
check() { local name="$1"; shift; if "$@"; then echo "ok   - $name"; else echo "FAIL - $name"; fail=1; fi; }

mkdir -p "$T/bin" "$T/repo/scripts"
cp "$ROOT/scripts/cleanup.sh" "$T/repo/scripts/"      # no .env next to the copy
cat > "$T/bin/docker" <<'F'
#!/bin/bash
echo "docker $*" >> "$CALLS"
if [[ "$1 $2 $3" == "compose ps --services" ]]; then printf 'dind-1\ndind-2\nrunner-1\nregistry-mirror\n'; exit 0; fi
# Volumes of the stack: pairs 1 and 2 run; 3 and 10 were scaled down; 4 is only stopped (in use).
if [[ "$1 $2" == "volume ls" ]]; then
  [[ "$*" == *"label=com.docker.compose.project=gh-runners"* ]] || exit 0
  printf '%s\n' "gh-runners_dind-1-data dind-1-data" "gh-runners_work-1 work-1" "gh-runners_dind-2-data dind-2-data" \
    "gh-runners_dind-3-data dind-3-data" "gh-runners_work-3 work-3" "gh-runners_dind-10-data dind-10-data" \
    "gh-runners_dind-4-data dind-4-data" "gh-runners_toolcache toolcache" "gh-runners_registry-data registry-data" \
    "gh-runners_cache-data cache-data" "gh-runners_dind-x-data dind-x-data"
  exit 0
fi
if [[ "$1 $2" == "volume rm" && "$3" == *dind-4-data ]]; then echo "volume is in use" >&2; exit 1; fi
if [[ "$*" == *--volumes* && "$*" == *until=* ]]; then
  echo 'ERROR: The "until" filter is not supported with "--volumes"' >&2; exit 1
fi
exit 0
F
# df: one value per call from $DISK (space separated); the last one repeats.
cat > "$T/bin/df" <<'F'
#!/bin/bash
read -r -a v <<< "$DISK"; n=$(cat "$DFN" 2>/dev/null || echo 0)
i=$(( n < ${#v[@]} ? n : ${#v[@]} - 1 )); echo $((n + 1)) > "$DFN"
printf 'Filesystem 1024-blocks Used Available Capacity Mounted\n/dev/x 100 50 50 %s%% /\n' "${v[$i]}"
F
chmod +x "$T/bin/docker" "$T/bin/df"
export CALLS="$T/calls" DFN="$T/dfn"

run() { # run "DISK LEVELS" [VAR=VALUE ...] [-- SCRIPT ARGS]
  local disk="$1" vars=() args=(); shift
  while (( $# )) && [[ "$1" != -- ]]; do vars+=("$1"); shift; done
  [[ "${1:-}" == -- ]] && { shift; args=("$@"); }
  : > "$CALLS"; rm -f "$DFN"
  env PATH="$T/bin:$PATH" DISK="$disk" COMPOSE_PROJECT_NAME=gh-runners "${vars[@]}" "$T/repo/scripts/cleanup.sh" "${args[@]}" > "$T/out" 2>&1
}
calls() { grep -c -- "$1" "$CALLS"; }

run "50"; rc=$?
check "normal: exits 0"                          test "$rc" = 0
check "normal: prunes both sidecars with 24h"    test "$(calls 'exec -T dind-[12] docker system prune -af --filter until=24h')" = 2
check "normal: no volume prune"                  test "$(calls 'volume prune')" = 0
check "normal: no warnings"                      eval '! grep -q warning "$T/out"'
check "only dind services are pruned"            eval '! grep -q "exec -T registry-mirror docker" "$CALLS"'

run "100 80"; rc=$?
check "pressure: exits 0"                        test "$rc" = 0
check "pressure: never --volumes with until"     eval '! grep -- "--volumes" "$CALLS" | grep -q until='
check "pressure: prunes with 2h"                 test "$(calls 'system prune -af --filter until=2h')" = 2
check "pressure: unused volumes pruned apart"    test "$(calls 'exec -T dind-[12] docker volume prune -af')" = 2
check "pressure: no warnings (the reported bug)" eval '! grep -q warning "$T/out"'
check "pressure below 95%: no emergency pass"    eval '! grep -q "system prune -af$" "$CALLS"'

run "100 99 60"; rc=$?
check "emergency: exits 0"                       test "$rc" = 0
check "emergency: prunes without an age limit"   test "$(calls 'exec -T dind-[12] docker system prune -af$')" = 2
check "emergency: logged"                        grep -q "emergency limit 95%" "$T/out"

run "92 92" CLEANUP_DISK_PERCENT=90
check "an existing .env setting is still used"   eval 'grep -q "limit 90%" "$T/out" && ! grep -q "system prune -af$" "$CALLS"'

# --all: ./run.sh cleanup and the dashboard's Disk cleanup button. Everything, even at 50%.
run "50" -- --all; rc=$?
check "all: exits 0"                             test "$rc" = 0
check "all: every sidecar, no age limit"         test "$(calls 'exec -T dind-[12] docker system prune -af$')" = 2
check "all: unused volumes in every sidecar"     test "$(calls 'exec -T dind-[12] docker volume prune -af')" = 2
check "all: no age filter anywhere"              eval '! grep -q "until=" "$CALLS"'
check "all: all host build cache"                test "$(calls '^docker builder prune -af$')" = 1
check "all: only unused host images, never -a"  eval 'grep -q "image prune -f --filter label=io.gh-runners.image" "$CALLS" && grep -qx "docker image prune -f" "$CALLS" && ! grep -q "^docker image prune -af" "$CALLS" && ! grep -q "^docker system prune" "$CALLS"'
check "all: no warnings"                         eval '! grep -q warning "$T/out"'
check "./run.sh cleanup runs --all"              grep -q 'cleanup) exec ./scripts/cleanup.sh --all ;;' "$ROOT/run.sh"
check "cron keeps the age-based cleanup"         grep -q "&& ./scripts/cleanup.sh >> " "$ROOT/run.sh"

removed() { grep '^docker volume rm ' "$CALLS" | awk '{print $4}' | sort | tr '\n' ' '; }
run "50" -- --all
check "all: idle pairs' volumes are removed"     test "$(removed)" = "gh-runners_dind-10-data gh-runners_dind-3-data gh-runners_dind-4-data gh-runners_work-3 "
check "all: running pairs' volumes are kept"     eval '! grep -qE "volume rm gh-runners_(dind-[12]-data|work-1)$" "$CALLS"'
check "all: shared volumes are never removed"    eval '! grep -qE "volume rm .*(toolcache|registry-data|cache-data)" "$CALLS"'
check "all: a volume in use is kept and quiet"   eval '! grep -q "removed gh-runners_dind-4-data" "$T/out" && grep -q "3 data volume(s) removed" "$T/out"'
check "all: only this project's volumes"         grep -q "label=com.docker.compose.project=gh-runners" "$CALLS"
run "50"
check "daily: idle pairs are left alone"         test -z "$(removed)"
check "daily: no host-wide image prune"          eval '! grep -qx "docker image prune -f" "$CALLS"'
run "100 80"
check "pressure: idle pairs' volumes go too"     test -n "$(removed)"

run "50" -- --bogus; rc=$?
check "unknown option is refused"                eval 'test "$rc" = 2 && ! grep -q prune "$CALLS"'

exit "$fail"
