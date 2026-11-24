#!/usr/bin/env bash
# Single entry point for the runner stack.
#
#   ./run.sh              configure (first run), build and start (RUNNERS pairs, default 2)
#   ./run.sh scale N      run N runners at the same time (1-10) and remember N in .env
#   ./run.sh status       show containers and the configured runner count
#   ./run.sh logs         follow runner logs
#   ./run.sh update       pull latest base images, rebuild, restart
#   ./run.sh down         stop and remove containers (volumes are kept)
#   ./run.sh cleanup      free disk space used by the DinD caches now
#   ./run.sh cron [install|remove|status]   daily automatic cleanup (04:17)
#   ./run.sh usage [--days N] [--repos a,b] [--all]   how long the runners worked, per job
#   ./run.sh dashboard [up|passwd [USER]|2fa-off USER|backup|status|logs|down]   web dashboard (see README)
#   ./run.sh cache [status]   registry mirror, cache server and shared tool cache (see README)
#
# Non-interactive first run:  ORG_NAME=my-org ORG_PAT=... ./run.sh
set -euo pipefail
cd "$(dirname "$0")"

MAX_RUNNERS=10
DEFAULT_RUNNERS=2

die() { echo "error: $*" >&2; exit 1; }

command -v docker >/dev/null 2>&1 || die "docker is not installed"
docker compose version >/dev/null 2>&1 || die "docker compose v2 is required"

configure() {
  [[ -f .env ]] && return 0
  local org="${ORG_NAME:-}" pat="${ORG_PAT:-}"
  [[ -n "$org" ]] || read -r -p "GitHub organization: " org
  [[ -n "$pat" ]] || { read -r -s -p "Access token (input hidden): " pat; echo; }
  [[ -n "$org" && -n "$pat" ]] || die "organization and token are required"
  ( umask 077; printf 'ORG_NAME=%s\nORG_PAT=%s\n' "$org" "$pat" > .env )
  echo "Wrote .env (mode 600)"
}

# Persist KEY=VALUE in .env (replace an existing line, otherwise append).
set_env() {
  local key="$1" val="$2"
  if grep -q "^${key}=" .env; then
    sed -i "s|^${key}=.*|${key}=${val}|" .env
  else
    printf '%s=%s\n' "$key" "$val" >> .env
  fi
}

valid_count() { [[ "${1:-}" =~ ^[1-9][0-9]*$ ]] && (( $1 >= 1 && $1 <= MAX_RUNNERS )); }

load_env() {
  set -a
  # .env is created at runtime and is not in the repository, so shellcheck cannot follow it.
  # shellcheck source=/dev/null
  . ./.env
  set +a
  RUNNERS="${RUNNERS:-$DEFAULT_RUNNERS}"
  valid_count "$RUNNERS" || die "RUNNERS must be a number from 1 to ${MAX_RUNNERS} (got '${RUNNERS}')"
}

# Memory limits per pair. ~85% of the host RAM is split into MEMORY_SLOTS equal shares (default 3)
# and every pair may use one share. With more runners than slots the limits overlap: limits are
# ceilings, not reservations, and most jobs use far less, so idle RAM is not wasted on many small
# shares. If more than MEMORY_SLOTS jobs need their full share at the same time, the kernel
# OOM-kills the largest process (normally the hungriest job). Values in .env
# (RUNNER_MEMORY / DIND_MEMORY) win.
calc_limits() {
  local n="$1" slots="${MEMORY_SLOTS:-3}" total_mb per rmem dmem
  [[ "$slots" =~ ^[1-9][0-9]*$ ]] || die "MEMORY_SLOTS must be a whole number from 1 (got '${slots}')"
  (( slots > n )) && slots="$n"
  total_mb="$(awk '/^MemTotal:/ {print int($2/1024)}' /proc/meminfo 2>/dev/null || echo 0)"
  if (( total_mb > 0 )); then
    per=$(( total_mb * 85 / 100 / slots ))
    # Image builds (cargo, go build, QEMU) run inside the DinD daemon, so it gets the larger share.
    dmem=$(( per * 60 / 100 )); rmem=$(( per - dmem ))
    (( rmem > 4096 )) && rmem=4096
    (( dmem > 6144 )) && dmem=6144
    export RUNNER_MEMORY="${RUNNER_MEMORY:-${rmem}m}"
    export DIND_MEMORY="${DIND_MEMORY:-${dmem}m}"
    echo "Limits per pair: runner ${RUNNER_MEMORY}, DinD ${DIND_MEMORY} (host has ${total_mb}MB, ${n} pair(s), sized for ${slots} at full size)"
    if (( dmem < 1536 )) && [[ -z "${DIND_MEMORY_SET_BY_USER:-}" ]]; then
      echo "warning: only ~${dmem}MB per DinD daemon; image builds (Rust, Go, QEMU) and full compose stacks" >&2
      echo "         may be OOM-killed. Lower MEMORY_SLOTS or set RUNNER_MEMORY/DIND_MEMORY in .env." >&2
    fi
  fi
}

preflight() {
  command -v curl >/dev/null 2>&1 || return 0
  local group="${RUNNER_GROUP:-docker-runners}" body code
  body="$(mktemp)"; trap 'rm -f "$body"' RETURN
  code="$(curl -sS -o "$body" -w '%{http_code}' \
    -H "Authorization: Bearer ${ORG_PAT}" -H "Accept: application/vnd.github+json" \
    "https://api.github.com/orgs/${ORG_NAME}/actions/runner-groups?per_page=100" || true)"
  case "$code" in
    200) grep -q "\"name\": *\"${group}\"" "$body" \
           || die "runner group '${group}' not found in '${ORG_NAME}'. Create it under Organization settings > Actions > Runner groups." ;;
    401|403) die "token rejected (HTTP ${code}). It needs the organization permission 'Self-hosted runners: Read and write'." ;;
    404) die "organization '${ORG_NAME}' not found, or the token cannot see it." ;;
    *) echo "warning: could not verify token (HTTP ${code:-n/a}); continuing" >&2 ;;
  esac

  # Reading groups only needs read access; registering a runner needs write.
  # Request a registration token (valid ~1h, discarded here) to test exactly that.
  code="$(curl -sS -o "$body" -w '%{http_code}' -X POST \
    -H "Authorization: Bearer ${ORG_PAT}" -H "Accept: application/vnd.github+json" \
    "https://api.github.com/orgs/${ORG_NAME}/actions/runners/registration-token" || true)"
  if [[ "$code" != "201" ]]; then
    local msg
    msg="$(sed -n 's/.*"message": *"\([^"]*\)".*/\1/p' "$body" | head -n1)"
    die "token cannot register runners (HTTP ${code:-n/a}${msg:+: $msg}).
  Check that the token:
    - has resource owner '${ORG_NAME}' (not your personal account),
    - has organization permission 'Self-hosted runners: Read and write',
    - was approved by an org owner if the org requires approval for fine-grained tokens,
    - belongs to a user who is an owner of '${ORG_NAME}'.
  Then update ORG_PAT in .env and run ./run.sh again."
  fi
}

# Service names of the first N pairs, and of the pairs above N.
# Services shared by all pairs: the Docker Hub mirror is on unless REGISTRY_MIRROR=0, the cache
# server only with CACHE_SERVER=1. The ones that are off are removed on every start.
shared_on() {
  [[ "${REGISTRY_MIRROR:-1}" != 0 ]] && printf 'registry-mirror '
  [[ "${CACHE_SERVER:-0}" == 1 ]] && printf 'cache-server '
  return 0
}
shared_off() {
  [[ "${REGISTRY_MIRROR:-1}" == 0 ]] && printf 'registry-mirror '
  [[ "${CACHE_SERVER:-0}" != 1 ]] && printf 'cache-server '
  return 0
}
wanted_services() { local i; for (( i = 1; i <= $1; i++ )); do printf 'dind-%d runner-%d ' "$i" "$i"; done; shared_on; }
surplus_services() { local i; for (( i = $1 + 1; i <= MAX_RUNNERS; i++ )); do printf 'dind-%d runner-%d ' "$i" "$i"; done; shared_off; }

CRON_TAG="# gh-runners-cleanup"

cron_manage() {
  command -v crontab >/dev/null 2>&1 || die "crontab not found (install the 'cron' package)"
  local current action="${1:-status}"
  current="$(crontab -l 2>/dev/null || true)"
  case "$action" in
    install)
      { printf '%s\n' "$current" | grep -v "$CRON_TAG" || true
        echo "17 4 * * * cd '$PWD' && ./scripts/cleanup.sh >> '$PWD/cleanup.log' 2>&1 $CRON_TAG"
      } | crontab -
      echo "Installed: daily cleanup at 04:17 (log: $PWD/cleanup.log)" ;;
    remove)
      { printf '%s\n' "$current" | grep -v "$CRON_TAG" || true; } | crontab -
      echo "Removed the daily cleanup job" ;;
    status)
      if printf '%s\n' "$current" | grep -q "$CRON_TAG"; then
        echo "Daily cleanup is installed:"; printf '%s\n' "$current" | grep "$CRON_TAG"
      else
        echo "Daily cleanup is not installed (run: ./run.sh cron install)"
      fi ;;
    *) die "usage: $0 cron [install|remove|status]" ;;
  esac
}

cron_hint() {
  command -v crontab >/dev/null 2>&1 || return 0
  crontab -l 2>/dev/null | grep -q "$CRON_TAG" \
    || echo "Tip: run './run.sh cron install' to clean the build caches daily, otherwise the disk fills up."
}

# The dashboard is its own compose project (dashboard/docker-compose.yml).
dash() { docker compose --env-file .env -f dashboard/docker-compose.yml "$@"; }

dashboard_passwd() {
  local user="${1:-}" pw pw2
  if [[ -z "$user" ]]; then read -r -p "Username [admin]: " user; fi
  user="${user:-admin}"
  read -r -s -p "Password for ${user} (min 8 characters): " pw; echo
  read -r -s -p "Repeat password: " pw2; echo
  [[ "$pw" == "$pw2" ]] || die "passwords do not match"
  printf '%s\n' "$pw" | dash exec -T dashboard /app/dashboard user set "$user"
}

dashboard_cmd() {
  configure; load_env
  # Project name docker compose gives the runners (derived from this directory's name).
  RUNNERS_PROJECT="${COMPOSE_PROJECT_NAME:-$(basename "$PWD" | tr '[:upper:]' '[:lower:]' | tr -cd 'a-z0-9_-')}"
  export RUNNERS_PROJECT
  # HTTPS front end (nginx) starts only when a certificate is in dashboard/certs/.
  local https=0
  [[ -s dashboard/certs/fullchain.pem && -s dashboard/certs/privkey.pem ]] && https=1
  if [[ "${1:-up}" != "up" || "$https" == 1 ]]; then export COMPOSE_PROFILES=https; fi
  case "${1:-up}" in
    up)
      dash up -d --build --remove-orphans
      echo "Waiting for the dashboard..."
      for _ in $(seq 1 30); do
        dash exec -T dashboard /app/dashboard version >/dev/null 2>&1 && break
        sleep 1
      done
      if [[ "$(dash exec -T dashboard /app/dashboard user count 2>/dev/null | tr -d '\r')" == "0" ]]; then
        echo "Create the dashboard login:"
        dashboard_passwd
      fi
      echo "Dashboard: http://${DASHBOARD_BIND:-127.0.0.1}:${DASHBOARD_PORT:-8090}"
      if [[ "$https" == 1 ]]; then
        echo "HTTPS:     https://${PROXY_BIND:-127.0.0.1}:${PROXY_PORT:-8443}  (certificate from dashboard/certs/)"
      else
        echo "HTTPS:     off (put fullchain.pem and privkey.pem in dashboard/certs/ and run this again)"
      fi ;;
    passwd) dashboard_passwd "${2:-}" ;;
    2fa-off) [[ -n "${2:-}" ]] || die "usage: $0 dashboard 2fa-off USER"; dash exec -T dashboard /app/dashboard user 2fa-off "$2" ;;
    backup) dash exec -T dashboard /app/dashboard backup ;;
    status) dash ps ;;
    logs)   dash logs -f --tail=100 ;;
    down)   dash down ;;
    *)      die "usage: $0 dashboard [up|passwd [USER]|2fa-off USER|backup|status|logs|down]" ;;
  esac
}

wait_ready() {
  local n="$1" runners="" i
  for (( i = 1; i <= n; i++ )); do runners+="runner-$i "; done
  echo "Waiting for ${n} runner(s) to connect..."
  for _ in $(seq 1 60); do
    # shellcheck disable=SC2086
    if [[ "$(docker compose logs $runners 2>&1 | grep -c 'Listening for Jobs')" -ge "$n" ]]; then
      echo "All ${n} runner(s) are online."; return 0
    fi
    sleep 2
  done
  echo "Runners not all online yet; check './run.sh logs'." >&2
}

# Pass /dev/kvm to the runners (Android emulator, QEMU/KVM jobs) when the host has it.
# KVM=auto (default) turns it on if /dev/kvm exists and remembers that in .env: the dashboard
# container also runs this script and cannot see the host's /dev/kvm. KVM=0 turns it off.
kvm_setup() {
  local want="${KVM:-auto}" in_container=0
  [[ -f /.dockerenv ]] && in_container=1
  case "$want" in
    0) return 0 ;;
    1) if (( ! in_container )) && [[ ! -c /dev/kvm ]]; then
         echo "warning: KVM=1 but /dev/kvm is missing on this host; starting the runners without it." >&2
         echo "         Enable VT-x/AMD-V in the BIOS, or nested virtualization if this machine is a VM." >&2
         return 0
       fi ;;
    auto) if (( ! in_container )) && [[ -c /dev/kvm ]]; then set_env KVM 1; else return 0; fi ;;
    *) die "KVM must be auto, 1 or 0 (got '${want}')" ;;
  esac
  export COMPOSE_FILE="docker-compose.yml:docker-compose.kvm.yml"
  echo "KVM: /dev/kvm is passed to the runners"
}

# Turn the caches described in the README on or off: values for docker-compose.yml.
cache_setup() {
  local gb="${CACHE_SERVER_MAX_GB:-20}"
  [[ "${CACHE_SERVER:-0}" =~ ^[01]$ ]] || die "CACHE_SERVER must be 0 or 1 (got '${CACHE_SERVER}')"
  [[ "${REGISTRY_MIRROR:-1}" =~ ^[01]$ ]] || die "REGISTRY_MIRROR must be 0 or 1 (got '${REGISTRY_MIRROR}')"
  [[ "$gb" =~ ^[1-9][0-9]*$ ]] || die "CACHE_SERVER_MAX_GB must be a whole number of GB (got '${gb}')"
  if [[ "${CACHE_SERVER:-0}" == 1 ]]; then
    export CACHE_SERVER_URL="http://cache-server:3000/"
    export CACHE_MAX_BYTES=$(( gb * 1073741824 ))
  else
    unset CACHE_SERVER_URL
  fi
  if [[ "${SHARED_TOOLCACHE:-1}" != 0 ]]; then
    export HOOK_JOB_STARTED=/opt/ghr/toolcache-pull.sh HOOK_JOB_COMPLETED=/opt/ghr/toolcache-push.sh
  else
    unset HOOK_JOB_STARTED HOOK_JOB_COMPLETED
  fi
}

cache_cmd() {
  configure; load_env
  case "${1:-status}" in
    status)
      echo "Docker Hub mirror: ${REGISTRY_MIRROR:-1}   cache server: ${CACHE_SERVER:-0}   shared tool cache: ${SHARED_TOOLCACHE:-1}   (1 = on)"
      docker compose ps registry-mirror cache-server || true
      if docker compose exec -T runner-1 true >/dev/null 2>&1; then
        echo "--- as seen from runner-1"
        docker compose exec -T runner-1 sh -c '
          echo "runner binary: $(python3 /opt/ghr/patch-runner.py status)   (patched = the cache server is used)"
          curl -fsS -m 5 http://registry-mirror:5000/v2/ >/dev/null && echo "registry-mirror: reachable" || echo "registry-mirror: not reachable"
          curl -fsS -m 5 http://cache-server:3000/health >/dev/null && echo "cache-server: reachable" || echo "cache-server: not reachable"
          curl -fsS -m 5 http://cache-server:3000/metrics 2>/dev/null | grep "^cache_requests_total" | head -5
          du -sh /toolcache-shared /opt/hostedtoolcache 2>/dev/null' || true
      else
        echo "runner-1 is not running; start the stack first (./run.sh)"
      fi ;;
    *) die "usage: $0 cache [status]" ;;
  esac
}

start() {
  local mode="$1" n="$RUNNERS"
  kvm_setup
  cache_setup
  [[ -n "${DIND_MEMORY:-}" ]] && export DIND_MEMORY_SET_BY_USER=1
  calc_limits "$n"
  local surplus
  surplus="$(surplus_services "$n")"
  if [[ "$mode" == "update" ]]; then docker compose build --pull; fi
  # shellcheck disable=SC2046
  docker compose up -d --build --remove-orphans $(wanted_services "$n")
  if [[ -n "${surplus// /}" ]]; then
    # shellcheck disable=SC2086
    docker compose rm -sf $surplus >/dev/null 2>&1 || true
  fi
  wait_ready "$n"
  cron_hint
}

case "${1:-up}" in
  up)     configure; load_env; preflight; start up ;;
  update) configure; load_env; preflight; start update ;;
  scale)
    valid_count "${2:-}" || die "usage: $0 scale N   (N = 1-${MAX_RUNNERS})"
    configure; set_env RUNNERS "$2"; load_env; preflight; start up ;;
  status)
    [[ -f .env ]] && load_env || RUNNERS="$DEFAULT_RUNNERS"
    echo "Configured runners: ${RUNNERS} (max ${MAX_RUNNERS})"
    docker compose ps ;;
  logs)   docker compose logs -f --tail=100 ;;
  down)   docker compose down ;;
  cleanup) exec ./scripts/cleanup.sh ;;
  dashboard) shift; dashboard_cmd "$@" ;;
  cache)  shift; cache_cmd "$@" ;;
  cron)   cron_manage "${2:-status}" ;;
  usage)
    [[ -f .env ]] || die "no .env yet; run ./run.sh first"
    command -v python3 >/dev/null 2>&1 || die "python3 is required for the usage report"
    load_env; shift
    exec python3 scripts/usage.py "$@" ;;
  *)      die "usage: $0 [up|scale N|update|status|logs|down|cleanup|cron|usage|dashboard|cache]" ;;
esac
