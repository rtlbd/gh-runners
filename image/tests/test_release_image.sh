#!/bin/bash
# The checks are written as eval '...' on purpose: they are evaluated when check runs.
# shellcheck disable=SC2016,SC2317,SC2329
# Tests for release_image / check_runner_image in run.sh (RUNNER_IMAGE, DASHBOARD_IMAGE) and for
# with_tag in scripts/cleanup.sh. A fake `docker` records the calls; nothing is pulled.
set -u
ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
T="$(mktemp -d)"
trap 'rm -rf "$T"' EXIT
fail=0
check() { local name="$1"; shift; if "$@"; then echo "ok   - $name"; else echo "FAIL - $name"; fail=1; fi; }

mkdir -p "$T/bin"
cat > "$T/bin/docker" <<'F'
#!/bin/bash
echo "docker $*" >> "$CALLS"
case "$1 $2" in
  "image inspect") [ "${FAKE_PRESENT:-0}" = 1 ] ;;
  "pull -q") [ "${FAKE_PULL_FAILS:-0}" = 0 ] ;;
  run*) [ "${FAKE_OLD:-0}" = 0 ] ;;
  *) exit 0 ;;
esac
F
chmod +x "$T/bin/docker"
export CALLS="$T/calls"
FUNCS="$(sed -n '/^die()/p;/^release_image()/,/^}/p;/^check_runner_image()/,/^}/p' "$ROOT/run.sh")"
run_fn() { # run_fn 'code' [VAR=VALUE ...]
  local code="$1"; shift
  : > "$CALLS"
  env PATH="$T/bin:$PATH" "$@" bash -c "$FUNCS"$'\n'"$code" > "$T/out" 2>&1
}
pulled() { grep -q '^docker pull' "$CALLS"; }

run_fn 'release_image RUNNER_IMAGE ghcr.io/o/gh-runners:1.2.0 missing' FAKE_PRESENT=1; rc=$?
check "present image is not pulled again"       eval 'test $rc = 0 && ! pulled'
run_fn 'release_image RUNNER_IMAGE ghcr.io/o/gh-runners:1.2.0 missing' FAKE_PRESENT=0; rc=$?
check "missing image is pulled"                 eval 'test $rc = 0 && pulled'
run_fn 'release_image RUNNER_IMAGE ghcr.io/o/gh-runners:1.2 always' FAKE_PRESENT=1; rc=$?
check "update pulls even when present"          eval 'test $rc = 0 && pulled'
run_fn 'release_image RUNNER_IMAGE ghcr.io/o/gh-runners:9.9.9 missing' FAKE_PULL_FAILS=1; rc=$?
check "a failed pull stops with a hint"         eval 'test $rc = 1 && grep -q "docker login ghcr.io" "$T/out"'
for bad in ghcr.io/Owner/gh-runners:1.0.0 ghcr.io/o/gh-runners: " ghcr.io/o/x" "ghcr.io/o/x;rm" ""; do
  run_fn "release_image RUNNER_IMAGE '$bad' missing"; rc=$?
  check "invalid name '${bad}' is refused"      eval 'test $rc = 1 && ! grep -q "^docker" "$CALLS"'
done
for good in ghcr.io/o/gh-runners localhost:5000/o/gh-runners:1.0.0 ghcr.io/o/gh-runners@sha256:0123abcd; do
  run_fn "release_image RUNNER_IMAGE '$good' missing" FAKE_PRESENT=1; rc=$?
  check "valid name '${good}' is accepted"      test "$rc" = 0
done
run_fn 'check_runner_image ghcr.io/o/gh-runners:1.2.0'; rc=$?
check "a matching runner image passes"          test "$rc" = 0
run_fn 'check_runner_image ghcr.io/o/gh-runners:0.1.0' FAKE_OLD=1; rc=$?
check "an older runner image is refused"        eval 'test $rc = 1 && grep -q "older than this checkout" "$T/out"'

WT="$(sed -n '/^with_tag()/,/^}/p' "$ROOT/scripts/cleanup.sh")"
wt() { bash -c "$WT"$'\n''with_tag "$1"' _ "$1"; }
check "with_tag adds :latest"                   test "$(wt ghcr.io/o/x)" = ghcr.io/o/x:latest
check "with_tag keeps a tag"                    test "$(wt ghcr.io/o/x:1.2)" = ghcr.io/o/x:1.2
check "with_tag: registry port is not a tag"    test "$(wt localhost:5000/x)" = localhost:5000/x:latest
check "with_tag keeps digests and empty"        eval 'test "$(wt x@sha256:ab)" = x@sha256:ab && test -z "$(wt "")"'

exit "$fail"
