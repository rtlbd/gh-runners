#!/bin/bash
# Runner job-completed hook (ACTIONS_RUNNER_HOOK_JOB_COMPLETED): share new tool versions, then free
# the disk the job used. A failing hook would fail the job, so this always exits 0.
if [ "${TOOLCACHE_SYNC:-0}" = 1 ]; then
  /opt/ghr/toolcache-sync.sh push || true
fi
/opt/ghr/job-cleanup.sh after-job || true
exit 0
