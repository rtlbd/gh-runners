#!/bin/bash
# Runner job-started hook (ACTIONS_RUNNER_HOOK_JOB_STARTED).
#
# 1. Tells the dashboard which repository and run this job belongs to. The runner's own log only
#    says "Running job: <name>", and a hook's output goes to the job log on GitHub, not to the
#    container log the dashboard reads. So one line is written to the container's stdout
#    (the runner process, PID 1):
#      ghr-job repo=OWNER/REPO run=123 attempt=1 server=https://github.com workflow=CI
# 2. Copies tool versions other runners installed (shared tool cache), when it is on.
#
# A failing hook would fail the job, so this always exits 0.
out="${GHR_JOB_LOG:-/proc/1/fd/1}"
if [ -n "${GITHUB_REPOSITORY:-}" ] && [ -w "$out" ]; then
  wf="$(printf '%s' "${GITHUB_WORKFLOW:-}" | tr -d '\r\n' | cut -c1-200)"
  printf 'ghr-job repo=%s run=%s attempt=%s server=%s workflow=%s\n' \
    "$GITHUB_REPOSITORY" "${GITHUB_RUN_ID:-0}" "${GITHUB_RUN_ATTEMPT:-1}" \
    "${GITHUB_SERVER_URL:-https://github.com}" "$wf" >> "$out" 2>/dev/null || true
fi
if [ "${TOOLCACHE_SYNC:-0}" = 1 ]; then
  /opt/ghr/toolcache-sync.sh pull || true
fi
exit 0
