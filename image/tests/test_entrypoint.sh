#!/bin/bash
# Tests for image/entrypoint.sh: the container paths are swapped for temporary ones with sed.
set -u
IMG="$(cd "$(dirname "$0")/.." && pwd)"
T="$(mktemp -d)"
trap 'rm -rf "$T"' EXIT
fail=0
expect() { # expect NAME ACTUAL-DESCRIPTION CONDITION-RESULT(0/1)
  if [ "$3" = 0 ]; then echo "ok   - $1"; else echo "FAIL - $1 ($2)"; fail=1; fi
}

cat > "$T/base.sh" <<'B'
#!/bin/bash
echo "BASE args=$* URL=${ACTIONS_RESULTS_URL:-} UPDATE=${DISABLE_AUTO_UPDATE:-} CACHE=${CACHE_SERVER_URL:-}"
B
chmod +x "$T/base.sh"
sed -e "s#/opt/ghr/patch-runner.py#$IMG/patch-runner.py#" \
    -e "s#/entrypoint.base.sh#$T/base.sh#" \
    -e "s#/opt/ghr/job-cleanup.sh#$IMG/job-cleanup.sh#" \
    -e "s#/toolcache-shared#$T/shared#" "$IMG/entrypoint.sh" > "$T/entry.sh"
chmod +x "$T/entry.sh"

mkdll() { python3 -c "import sys; sys.stdout.buffer.write(b'MZxx' + 'ACTIONS_RESULTS_URL'.encode('utf-16-le') + b'yy')" > "$T/dll"; }
# The tests must not depend on where they run: a runner that uses the cache server gives its steps
# ACTIONS_RESULTS_URL and DISABLE_AUTO_UPDATE, which the wrapper under test also sets.
# JOB_CLEANUP=0: the start-up cleanup has its own tests (test_job_cleanup.sh).
run() { env -u ACTIONS_RESULTS_URL -u DISABLE_AUTO_UPDATE -u CACHE_SERVER_URL JOB_CLEANUP=0 RUNNER_WORKER_DLL="$T/dll" "$@"; }
state() { RUNNER_WORKER_DLL="$T/dll" python3 "$IMG/patch-runner.py" status; }

mkdll
out="$(run env -u CACHE_SERVER_URL "$T/entry.sh" ./bin/Runner.Listener run)"
[[ "$out" == "BASE args=./bin/Runner.Listener run URL= UPDATE= CACHE=" ]] && r=0 || r=1; expect "cache off: arguments pass through, nothing is set" "cache off: $out" "$r"
[[ "$(state)" == stock ]] && r=0 || r=1; expect "cache off: runner stays stock" "cache off: state $(state)" "$r"

out="$(run env CACHE_SERVER_URL=http://cache-server:3000 "$T/entry.sh" ./bin/Runner.Listener run)"
[[ "$out" == *"URL=http://cache-server:3000/ UPDATE=1 CACHE="* ]] && r=0 || r=1; expect "cache on: URL gets a trailing slash, auto-update off, config var removed" "cache on: $out" "$r"
[[ "$(state)" == patched ]] && r=0 || r=1; expect "cache on: runner is patched" "cache on: state $(state)" "$r"

out="$(run env CACHE_SERVER_URL=http://cache-server:3000/ "$T/entry.sh" x)"
[[ "$out" == *"URL=http://cache-server:3000/ UPDATE=1"* ]] && r=0 || r=1; expect "cache on: an existing trailing slash is kept (idempotent)" "cache on again: $out" "$r"

out="$(run env -u CACHE_SERVER_URL "$T/entry.sh" x)"
[[ "$(state)" == stock && "$out" == *"BASE args=x URL= UPDATE= CACHE=" ]] && r=0 || r=1; expect "switching the cache off restores the stock runner" "switch off: $out / $(state)" "$r"

printf 'MZ-nothing-to-patch' > "$T/dll"
out="$(run env CACHE_SERVER_URL=http://cache-server:3000 "$T/entry.sh" x 2>&1)"
[[ "$out" == *"WARNING: could not patch"* && "$out" == *"URL= UPDATE= CACHE="* ]] && r=0 || r=1; expect "unsupported runner: warns and does not set the URL" "unsupported: $out" "$r"

exit "$fail"
