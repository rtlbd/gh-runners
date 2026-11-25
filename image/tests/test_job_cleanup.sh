#!/bin/bash
# The checks are written as eval '...' on purpose: they are evaluated when check runs.
# shellcheck disable=SC2016,SC2317,SC2329
# Tests for image/job-cleanup.sh and image/job-completed.sh. A fake `docker` on PATH records the
# calls, so no real container is ever touched, wherever this runs (also inside a runner job).
set -u
IMG="$(cd "$(dirname "$0")/.." && pwd)"
T="$(mktemp -d)"
trap 'rm -rf "$T"' EXIT
fail=0
check() { local name="$1"; shift; if "$@"; then echo "ok   - $name"; else echo "FAIL - $name"; fail=1; fi; }

mkdir -p "$T/bin"
cat > "$T/bin/docker" <<'F'
#!/bin/bash
echo "docker $*" >> "$CALLS"
case "$1" in
  info) [ "${FAKE_DOWN:-0}" = 1 ] && exit 1; exit 0 ;;
  ps) printf 'c1\nc2\n' ;;
esac
exit 0
F
chmod +x "$T/bin/docker"
export CALLS="$T/calls"

mkwork() {
  rm -rf "$T/w"; mkdir -p "$T/w/myrepo/myrepo/src" "$T/w/_temp/x" "$T/w/_actions/actions/checkout" "$T/w/_PipelineMapping"
  echo code > "$T/w/myrepo/myrepo/src/a.go"; echo tmp > "$T/w/_temp/x/f"; echo a > "$T/w/_actions/actions/checkout/action.yml"
  : > "$T/w/.hidden"; : > "$T/w/_temp/.h"
  ln -s /etc "$T/w/link-out"   # a symlink must be removed, never followed
}
cleanup() { # cleanup MODE [VAR=VALUE ...]
  local mode="$1"; shift
  : > "$CALLS"
  env PATH="$T/bin:$PATH" RUNNER_WORKDIR="$T/w" DOCKER_HOST=tcp://localhost:2375 "$@" "$IMG/job-cleanup.sh" "$mode" > "$T/out" 2>&1
}
called() { grep -qx -- "$1" "$CALLS"; }

mkwork; cleanup after-job; rc=$?
check "after-job exits 0"                              test "$rc" = 0
check "after-job removes the checkout"                 test ! -e "$T/w/myrepo"
check "after-job empties _temp but keeps it"           test -d "$T/w/_temp" -a -z "$(ls -A "$T/w/_temp")"
check "after-job keeps downloaded actions"             test -f "$T/w/_actions/actions/checkout/action.yml"
check "after-job keeps the runner's own files"         test -d "$T/w/_PipelineMapping"
check "after-job removes hidden files"                 test ! -e "$T/w/.hidden"
check "a symlink is removed, not followed"             test ! -L "$T/w/link-out" -a -d /etc
check "after-job prunes stopped containers"            called "docker container prune -f"
check "after-job prunes networks and volumes"          eval 'called "docker network prune -f" && called "docker volume prune -f"'
check "after-job leaves running containers alone"      eval '! grep -q "^docker rm" "$CALLS"'

mkwork; cleanup start
check "start removes everything but the actions"       test "$(ls -A "$T/w")" = _actions
check "start removes every container, running too"     called "docker rm -f -v c1 c2"

mkwork; cleanup start JOB_CLEANUP=0
check "JOB_CLEANUP=0 changes nothing"                  eval 'test -d "$T/w/myrepo" && test ! -s "$CALLS"'

mkwork; cleanup start DOCKER_HOST=unix:///var/run/docker.sock
check "never a host's Docker socket"                   eval '! grep -q "^docker" "$CALLS" && test ! -e "$T/w/myrepo"'
mkwork; cleanup start DOCKER_HOST=
check "never the default Docker either"                eval '! grep -q "^docker" "$CALLS"'

mkwork; cleanup start FAKE_DOWN=1; rc=$?
check "daemon down: files cleaned, exits 0"            eval 'test "$rc" = 0 && test ! -e "$T/w/myrepo" && ! called "docker rm -f -v c1 c2"'

for bad in "" / /. //etc relative "$T/w/../w" "$T/missing"; do
  mkwork; cleanup start RUNNER_WORKDIR="$bad"; rc=$?
  check "unsafe work dir '${bad}' is refused"          eval 'test "$rc" = 0 && test -d "$T/w/myrepo"'
done
ln -s "$T/w" "$T/wlink"; mkwork; cleanup start RUNNER_WORKDIR="$T/wlink"
check "a symlinked work dir is refused"                test -d "$T/w/myrepo"

mkwork; cleanup bogus; rc=$?
check "unknown mode does nothing and exits 0"          eval 'test "$rc" = 0 && test -d "$T/w/myrepo"'

# The hook: tool cache push only when enabled, cleanup always, exit 0 even if a step fails.
sed -e "s#/opt/ghr/toolcache-sync.sh#$T/bin/sync#" -e "s#/opt/ghr/job-cleanup.sh#$T/bin/clean#" \
  "$IMG/job-completed.sh" > "$T/hook"; chmod +x "$T/hook"
printf '#!/bin/sh\necho "sync $*" >> "$CALLS"; exit 3\n' > "$T/bin/sync"
printf '#!/bin/sh\necho "clean $*" >> "$CALLS"; exit 4\n' > "$T/bin/clean"
chmod +x "$T/bin/sync" "$T/bin/clean"
: > "$CALLS"; TOOLCACHE_SYNC=1 "$T/hook"; rc=$?
check "hook: push then cleanup, exit 0 on failures"    eval 'test "$rc" = 0 && test "$(cat "$CALLS")" = "$(printf "sync push\nclean after-job")"'
: > "$CALLS"; TOOLCACHE_SYNC=0 "$T/hook"
check "hook: no push when the tool cache is off"       test "$(cat "$CALLS")" = "clean after-job"

exit "$fail"
