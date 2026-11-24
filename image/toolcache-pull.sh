#!/bin/bash
# Runner job-started hook (ACTIONS_RUNNER_HOOK_JOB_STARTED).
exec /opt/ghr/toolcache-sync.sh pull
