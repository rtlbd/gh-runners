#!/bin/bash
# Runs in front of the base image's entrypoint (renamed to /entrypoint.base.sh in the Dockerfile).
#
# CACHE_SERVER_URL set   -> patch the runner so ACTIONS_RESULTS_URL (the cache service) points to
#                           the local cache server, and stop the runner from self-updating: an
#                           update would bring back the stock binary and silently send every
#                           cache back to GitHub.
# CACHE_SERVER_URL empty -> make sure the runner is the stock one (the default).
#
# Patching is done on the runner that is installed right now, not on a stored copy, so it
# also works after the runner has updated itself.
set -u

if [ -n "${CACHE_SERVER_URL:-}" ]; then
  if python3 /opt/ghr/patch-runner.py enable; then
    export ACTIONS_RESULTS_URL="${CACHE_SERVER_URL%/}/"
    export DISABLE_AUTO_UPDATE=1
    echo "Cache server: ${ACTIONS_RESULTS_URL} (runner patched, auto-update disabled)"
  else
    echo "WARNING: could not patch this runner version; caches keep going to GitHub (CACHE_SERVER is ignored)." >&2
  fi
else
  python3 /opt/ghr/patch-runner.py disable 2>/dev/null || true
fi
unset CACHE_SERVER_URL

# Shared tool cache (see toolcache-sync.sh): let the runner user write to the shared volume.
[ -d /toolcache-shared ] && chmod 1777 /toolcache-shared 2>/dev/null

# Remove what a previous job left (also one that was killed) before this runner takes a new one.
/opt/ghr/job-cleanup.sh start || true

exec /entrypoint.base.sh "$@"
