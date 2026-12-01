#!/bin/bash
# The checks are written as eval '...' on purpose: they are evaluated when check runs.
# shellcheck disable=SC2016,SC2317,SC2329
# Tests for image/job-started.sh: the line it writes for the dashboard, and the tool cache pull.
set -u
IMG="$(cd "$(dirname "$0")/.." && pwd)"
T="$(mktemp -d)"
trap 'rm -rf "$T"' EXIT
fail=0
check() { local name="$1"; shift; if "$@"; then echo "ok   - $name"; else echo "FAIL - $name"; fail=1; fi; }

sed -e "s#/opt/ghr/toolcache-sync.sh#$T/sync#" "$IMG/job-started.sh" > "$T/hook"; chmod +x "$T/hook"
printf '#!/bin/sh\necho "sync $*" >> "%s/calls"; exit 3\n' "$T" > "$T/sync"; chmod +x "$T/sync"
hook() { : > "$T/log"; : > "$T/calls"; env -i PATH="$PATH" GHR_JOB_LOG="$T/log" "$@" "$T/hook"; }

hook GITHUB_REPOSITORY=acme/web-app GITHUB_RUN_ID=4242 GITHUB_RUN_ATTEMPT=2 GITHUB_SERVER_URL=https://github.com GITHUB_WORKFLOW="CI build & test"; rc=$?
check "exits 0"                               test "$rc" = 0
check "writes the line the dashboard reads"   test "$(cat "$T/log")" = "ghr-job repo=acme/web-app run=4242 attempt=2 server=https://github.com workflow=CI build & test"
check "no tool cache pull when it is off"     test ! -s "$T/calls"

hook GITHUB_REPOSITORY=acme/web GITHUB_RUN_ID=1 GITHUB_WORKFLOW="$(printf 'two\nlines\r')"
check "a workflow name stays on one line"     eval 'test "$(wc -l < "$T/log")" = 1 && grep -q "workflow=twolines$" "$T/log"'
check "defaults for missing values"           grep -q "^ghr-job repo=acme/web run=1 attempt=1 server=https://github.com " "$T/log"

hook GITHUB_WORKFLOW=x
check "nothing without a repository"          test ! -s "$T/log"

: > "$T/calls"; env -i PATH="$PATH" GHR_JOB_LOG="$T/missing-dir/log" GITHUB_REPOSITORY=a/b "$T/hook"; rc=$?
check "an unwritable log is skipped, exit 0"  test "$rc" = 0

hook GITHUB_REPOSITORY=a/b TOOLCACHE_SYNC=1; rc=$?
check "pulls shared tools when on"            grep -qx "sync pull" "$T/calls"
check "a failing pull never fails the job"    test "$rc" = 0

exit "$fail"
