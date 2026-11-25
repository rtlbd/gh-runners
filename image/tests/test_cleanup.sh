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

run() { # run "DISK LEVELS" [VAR=VALUE ...]
  local disk="$1"; shift
  : > "$CALLS"; rm -f "$DFN"
  env PATH="$T/bin:$PATH" DISK="$disk" "$@" "$T/repo/scripts/cleanup.sh" > "$T/out" 2>&1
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

run "92 92" CLEANUP_DISK_PERCENT=90 CLEANUP_EMERGENCY_PERCENT=99
check "settings from the environment are used"   eval 'grep -q "limit 90%" "$T/out" && ! grep -q "system prune -af$" "$CALLS"'

exit "$fail"
