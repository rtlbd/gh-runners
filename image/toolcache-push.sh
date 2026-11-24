#!/bin/bash
# Runner job-completed hook (ACTIONS_RUNNER_HOOK_JOB_COMPLETED).
exec /opt/ghr/toolcache-sync.sh push
