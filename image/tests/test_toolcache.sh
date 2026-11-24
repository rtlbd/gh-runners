#!/bin/bash
# Tests for image/toolcache-sync.sh using temporary directories (no Docker needed).
set -u
SYNC="$(cd "$(dirname "$0")/.." && pwd)/toolcache-sync.sh"
T="$(mktemp -d)"
trap 'rm -rf "$T"' EXIT
fail=0
ok()  { echo "ok   - $1"; }
bad() { echo "FAIL - $1"; fail=1; }
check() { local name="$1"; shift; if "$@"; then ok "$name"; else bad "$name"; fi; }

sync() { # sync LOCAL SHARED MODE
  AGENT_TOOLSDIRECTORY="$1" TOOLCACHE_SHARED_DIR="$2" "$SYNC" "$3" >/dev/null 2>&1
}
mkentry() { # mkentry ROOT TOOL VERSION ARCH
  local d="$1/$2/$3/$4"
  mkdir -p "$d/bin" "$d/lib"
  printf '#!/bin/sh\necho %s\n' "$2-$3" > "$d/bin/tool"; chmod +x "$d/bin/tool"
  echo data > "$d/lib/file with space.txt"
  ln -s ../bin/tool "$d/lib/link"
  : > "$1/$2/$3/$4.complete"
}

A="$T/a"; B="$T/b"; S="$T/shared"
mkdir -p "$A" "$B" "$S"
mkentry "$A" go 1.22.0 x64
mkentry "$A" "tool with space" 1.0.0 x64
mkdir -p "$A/go/1.23.0/x64/partial"                       # no marker: an interrupted install

check "push exits 0"                     sync "$A" "$S" push
check "push publishes the entry"         test -f "$S/go/1.22.0/x64.complete" -a -x "$S/go/1.22.0/x64/bin/tool"
check "push keeps symlinks"              test -L "$S/go/1.22.0/x64/lib/link"
check "push handles spaces in names"     test -f "$S/tool with space/1.0.0/x64.complete"
check "push skips entries without marker" test ! -e "$S/go/1.23.0"
check "push leaves no temp dirs"         test -z "$(find "$S" -maxdepth 1 -name '.tmp.*')"

check "pull exits 0"                     sync "$B" "$S" pull
check "pull copies the entry"            diff -r "$A/go/1.22.0/x64" "$B/go/1.22.0/x64"
check "pull copies the marker"           test -f "$B/go/1.22.0/x64.complete"
check "pull keeps symlinks"              test -L "$B/go/1.22.0/x64/lib/link"

before="$(stat -c %Y "$S/go/1.22.0/x64.complete")"; sleep 1
sync "$A" "$S" push; sync "$B" "$S" pull
check "second push does not rewrite"     test "$(stat -c %Y "$S/go/1.22.0/x64.complete")" = "$before"

# a leftover from an interrupted install on the runner is replaced by the complete shared copy
C="$T/c"; mkdir -p "$C/go/1.22.0/x64"; echo junk > "$C/go/1.22.0/x64/junk"
sync "$C" "$S" pull
check "pull replaces a partial local entry" diff -r "$A/go/1.22.0/x64" "$C/go/1.22.0/x64"

# an interrupted publish (directory without marker) is replaced on the next publish
mkdir -p "$S/node/20.0.0/x64"; echo half > "$S/node/20.0.0/x64/half"
mkentry "$A" node 20.0.0 x64
sync "$A" "$S" push
check "push repairs an unmarked shared entry" test -f "$S/node/20.0.0/x64.complete" -a ! -e "$S/node/20.0.0/x64/half"

# two runners publishing the same new version at the same moment
D="$T/d"; E="$T/e"; S2="$T/shared2"; mkdir -p "$D" "$E" "$S2"
mkentry "$D" python 3.12.1 x64; mkentry "$E" python 3.12.1 x64
sync "$D" "$S2" push & p1=$!; sync "$E" "$S2" push & p2=$!
wait $p1; r1=$?; wait $p2; r2=$?
check "concurrent pushes both exit 0"    test "$r1" = 0 -a "$r2" = 0
check "concurrent pushes leave one complete entry" diff -r "$D/python/3.12.1/x64" "$S2/python/3.12.1/x64"
check "concurrent pushes leave no temp dirs" test -z "$(find "$S2" -maxdepth 1 -name '.tmp.*')"

# it never fails a job
check "missing shared dir is fine (pull)" sync "$A" "$T/does-not-exist" pull
check "missing shared dir is fine (push)" sync "$A" "$T/does-not-exist" push
: > "$T/afile"
check "shared path that is a file is fine" sync "$A" "$T/afile" push
check "unknown mode is fine"             sync "$A" "$S" nonsense
AGENT_TOOLSDIRECTORY="$T/none" TOOLCACHE_SHARED_DIR="$S" "$SYNC" pull >/dev/null 2>&1
check "missing local dir is fine"        test $? = 0

exit "$fail"
