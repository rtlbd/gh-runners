#!/usr/bin/env bash
# Single entry point for the runner stack.
#
#   ./run.sh              configure (first run), build and start (RUNNERS pairs, default 2)
#   ./run.sh scale N      run N runners at the same time (1-10) and remember N in .env
#   ./run.sh status       show containers and the configured runner count
#   ./run.sh logs         follow runner logs
#   ./run.sh update       pull latest base images, rebuild, restart
#   ./run.sh down         stop and remove containers (volumes are kept)
#   ./run.sh cleanup      free disk space now: everything unused in the DinD daemons and old images
#   ./run.sh cron [install|remove|status]   daily automatic cleanup (04:17)
#   ./run.sh usage [--days N] [--repos a,b] [--all]   how long the runners worked, per job
#   ./run.sh dashboard [up|passwd [USER]|2fa-off USER|backup|status|logs|down]   web dashboard (see README)
#   ./run.sh limits [N]   show the CPU and memory limits the runners get (see README, Scaling)
#   ./run.sh swap SIZE    add a swap file, e.g. 8G (needs sudo)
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

# Compose builds through `docker buildx bake` (parallel builds, better caching) when buildx is
# new enough (0.17+); otherwise it builds the classic way. COMPOSE_BAKE in .env wins.
buildx_bake_ok() {
  local v
  v="$(docker buildx version 2>/dev/null | grep -oE 'v[0-9]+\.[0-9]+' | head -n1)" || return 1
  v="${v#v}"
  [[ -n "$v" ]] && (( ${v%%.*} > 0 || ${v#*.} >= 17 ))
}
if [[ -z "${COMPOSE_BAKE:-}" ]] && buildx_bake_ok; then export COMPOSE_BAKE=true; fi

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

# Memory and CPU limits.
#
# MEMORY_MODE=shared (default): the host's RAM and cores are one pool that the kernel balances
# between the pairs, like a load balancer:
#   * CPU: every container may use all cores. One busy job gets the whole machine; when several
#     are busy the kernel gives each an equal share. Nothing is reserved for idle runners.
#   * RAM, two levels:
#       - a hard limit that lets ONE job use most of the RAM (DinD 75% and runner 35% of the
#         usable 85%), so a heavy build runs when the other runners are idle;
#       - a soft limit (mem_reservation) of a fair share (usable RAM / number of pairs). When RAM
#         runs short the kernel first takes memory back from containers above their fair share.
#   * Runner containers are the first choice of the OOM killer (oom_score_adj), so if RAM is
#     really exhausted a job dies, not the dashboard, frpc or sshd.
# MEMORY_MODE=fixed: the earlier rule. 85% of RAM split into MEMORY_SLOTS (default 3) equal
# shares, every pair gets one share (60% DinD / 40% runner, caps 6 GB / 4 GB).
# RUNNER_MEMORY / DIND_MEMORY / RUNNER_CPUS / DIND_CPUS in .env always win.
# HOST_MEM_MB / HOST_CPUS override what is read from the host (used by the tests).
calc_limits() {
  local n="$1" mode="${MEMORY_MODE:-shared}" total_mb cpus usable fair rmem dmem rres dres
  total_mb="${HOST_MEM_MB:-$(awk '/^MemTotal:/ {print int($2/1024)}' /proc/meminfo 2>/dev/null || echo 0)}"
  cpus="${HOST_CPUS:-$(nproc 2>/dev/null || echo 4)}"
  [[ "$total_mb" =~ ^[0-9]+$ ]] || total_mb=0
  [[ "$cpus" =~ ^[1-9][0-9]*$ ]] || cpus=4
  usable=$(( total_mb * 85 / 100 ))
  case "$mode" in
    shared)
      export RUNNER_CPUS="${RUNNER_CPUS:-$cpus}" DIND_CPUS="${DIND_CPUS:-$cpus}"
      (( total_mb > 0 )) || return 0
      dmem=$(( usable * 75 / 100 )); rmem=$(( usable * 35 / 100 ))
      fair=$(( usable / n )); dres=$(( fair * 60 / 100 )); rres=$(( fair - dres ))
      export DIND_MEMORY="${DIND_MEMORY:-${dmem}m}" RUNNER_MEMORY="${RUNNER_MEMORY:-${rmem}m}"
      # A reservation above the limit is refused by Docker; with limits from .env keep it below.
      (( dres > $(to_mb "$DIND_MEMORY") )) && dres=$(( $(to_mb "$DIND_MEMORY") / 2 ))
      (( rres > $(to_mb "$RUNNER_MEMORY") )) && rres=$(( $(to_mb "$RUNNER_MEMORY") / 2 ))
      export DIND_MEMORY_RESERVE="${dres}m" RUNNER_MEMORY_RESERVE="${rres}m"
      echo "Shared limits: each pair may use up to ${DIND_CPUS} cores and ${RUNNER_MEMORY} runner + ${DIND_MEMORY} Docker memory;"
      echo "               fair share when RAM is short: ${RUNNER_MEMORY_RESERVE} + ${DIND_MEMORY_RESERVE} (host ${total_mb}MB, ${cpus} cores, ${n} pair(s))"
      ;;
    fixed)
      local slots="${MEMORY_SLOTS:-3}" per
      [[ "$slots" =~ ^[1-9][0-9]*$ ]] || die "MEMORY_SLOTS must be a whole number from 1 (got '${slots}')"
      (( slots > n )) && slots="$n"
      export RUNNER_CPUS="${RUNNER_CPUS:-4}" DIND_CPUS="${DIND_CPUS:-4}"
      export DIND_MEMORY_RESERVE=0 RUNNER_MEMORY_RESERVE=0
      (( total_mb > 0 )) || return 0
      per=$(( usable / slots ))
      # Image builds (cargo, go build, QEMU) run inside the DinD daemon, so it gets the larger share.
      dmem=$(( per * 60 / 100 )); rmem=$(( per - dmem ))
      (( rmem > 4096 )) && rmem=4096
      (( dmem > 6144 )) && dmem=6144
      export RUNNER_MEMORY="${RUNNER_MEMORY:-${rmem}m}" DIND_MEMORY="${DIND_MEMORY:-${dmem}m}"
      echo "Fixed limits per pair: runner ${RUNNER_MEMORY}, DinD ${DIND_MEMORY} (host has ${total_mb}MB, ${n} pair(s), sized for ${slots} at full size)"
      if (( dmem < 1536 )) && [[ -z "${DIND_MEMORY_SET_BY_USER:-}" ]]; then
        echo "warning: only ~${dmem}MB per DinD daemon; image builds (Rust, Go, QEMU) and full compose stacks" >&2
        echo "         may be OOM-killed. Use MEMORY_MODE=shared, lower MEMORY_SLOTS or set RUNNER_MEMORY/DIND_MEMORY." >&2
      fi
      ;;
    *) die "MEMORY_MODE must be shared or fixed (got '${mode}')" ;;
  esac
  swap_hint "$total_mb"
}

# "4g", "512m", "2048" (MB) -> MB.
to_mb() {
  local v="${1,,}"
  case "$v" in
    *g|*gb) v="${v%b}"; echo $(( ${v%g} * 1024 )) ;;
    *m|*mb) v="${v%b}"; echo "${v%m}" ;;
    *k|*kb) v="${v%b}"; echo $(( ${v%k} / 1024 )) ;;
    *[0-9]) echo $(( v / 1024 / 1024 )) ;;  # plain bytes, as Docker reads them
    *) echo 0 ;;
  esac
}

# A host without swap OOM-kills a job the moment RAM is full; a little swap makes it slower instead.
swap_hint() {
  local swap_mb
  swap_mb="$(awk '/^SwapTotal:/ {print int($2/1024)}' /proc/meminfo 2>/dev/null || echo 0)"
  if [[ -z "${HOST_MEM_MB:-}" ]] && (( ${swap_mb:-0} < 1024 )) && (( $1 > 0 && $1 < 32768 )); then
    echo "hint: this host has no swap. A heavy job that fills the RAM is killed instead of slowed down;" >&2
    echo "      add some with: ./run.sh swap 8G" >&2
  fi
}

# ./run.sh swap SIZE: create /swapfile (needs sudo), enable it and keep it across reboots.
swap_cmd() {
  local size="${1:-}" cur
  [[ "$size" =~ ^[1-9][0-9]*[GgMm]$ ]] || die "usage: $0 swap SIZE   (for example 8G)"
  cur="$(awk '/^SwapTotal:/ {print int($2/1024)}' /proc/meminfo)"
  if (( cur > 0 )); then echo "Swap is already on (${cur}MB):"; swapon --show; return 0; fi
  [[ -e /swapfile ]] && die "/swapfile already exists but is not in use; check it with: sudo swapon --show"
  local sudo=""; (( EUID == 0 )) || sudo="sudo"
  echo "Creating /swapfile (${size})..."
  $sudo fallocate -l "$size" /swapfile || $sudo dd if=/dev/zero of=/swapfile bs=1M count="$(to_mb "$size")" status=progress
  $sudo chmod 600 /swapfile
  $sudo mkswap /swapfile >/dev/null
  $sudo swapon /swapfile
  grep -q '^/swapfile ' /etc/fstab || echo '/swapfile none swap sw 0 0' | $sudo tee -a /etc/fstab >/dev/null
  # Use swap only under real memory pressure, not to page out idle runners.
  echo 'vm.swappiness=10' | $sudo tee /etc/sysctl.d/90-gh-runners-swap.conf >/dev/null
  $sudo sysctl -q -p /etc/sysctl.d/90-gh-runners-swap.conf
  swapon --show
  echo "Done. Restart the runners when they are idle (./run.sh up) so the new limits apply."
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

# RUNNER_IMAGE / DASHBOARD_IMAGE: use an image published by a release (GitHub Container Registry)
# instead of building it here. Pulls it when it is missing, or always with "always".
release_image() { # release_image VAR IMAGE missing|always
  local var="$1" img="$2" when="$3"
  [[ "$img" =~ ^[a-z0-9][a-z0-9._/:@-]*$ && "$img" != *: ]] \
    || die "${var} must be a lowercase image name such as ghcr.io/rtlbd/gh-runners:1.2.0 (got '${img}')"
  if [[ "$when" == always ]] || ! docker image inspect "$img" >/dev/null 2>&1; then
    echo "Pulling ${img} ..."
    docker pull -q "$img" >/dev/null || die "could not pull ${img}. Check the name and tag; a private package needs: docker login ghcr.io"
  fi
}

# A released runner image must have the job hooks this checkout uses (older releases do not).
check_runner_image() {
  local img="$1"
  docker run --rm --entrypoint sh "$img" -c \
    'test -x /opt/ghr/job-started.sh && test -x /opt/ghr/job-completed.sh && test -x /opt/ghr/job-cleanup.sh && test -x /opt/ghr/toolcache-sync.sh' \
    || die "${img} is older than this checkout (job hooks missing). Use the release that matches it: git describe --tags"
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
      if [[ -n "${DASHBOARD_IMAGE:-}" ]]; then
        release_image DASHBOARD_IMAGE "$DASHBOARD_IMAGE" always
        dash up -d --no-build --remove-orphans
      else
        dash up -d --build --remove-orphans
      fi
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
  [[ "${JOB_CLEANUP:-1}" =~ ^[01]$ ]] || die "JOB_CLEANUP must be 0 or 1 (got '${JOB_CLEANUP}')"
  if [[ "${SHARED_TOOLCACHE:-1}" != 0 ]]; then export TOOLCACHE_SYNC=1; else export TOOLCACHE_SYNC=0; fi
  # Before every job: tell the dashboard the job's repository and run, and pull shared tools.
  export HOOK_JOB_STARTED=/opt/ghr/job-started.sh
  # After every job: publish new tool versions (above) and free the disk the job used.
  if [[ "$TOOLCACHE_SYNC" == 1 || "${JOB_CLEANUP:-1}" == 1 ]]; then
    export HOOK_JOB_COMPLETED=/opt/ghr/job-completed.sh
  else
    unset HOOK_JOB_COMPLETED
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
  local build=--build
  if [[ -n "${RUNNER_IMAGE:-}" ]]; then
    # A released image: pulled (always on update), never built here.
    release_image RUNNER_IMAGE "$RUNNER_IMAGE" "$([[ "$mode" == update ]] && echo always || echo missing)"
    check_runner_image "$RUNNER_IMAGE"
    build=--no-build
  elif [[ "$mode" == "update" ]]; then
    docker compose build --pull
  fi
  # shellcheck disable=SC2046
  docker compose up -d "$build" --remove-orphans $(wanted_services "$n")
  if [[ -n "${surplus// /}" ]]; then
    # shellcheck disable=SC2086
    docker compose rm -sf $surplus >/dev/null 2>&1 || true
  fi
  wait_ready "$n"
  # An update leaves the previous image behind; remove it (only unused images of this stack).
  if [[ "$mode" == "update" ]]; then ./scripts/cleanup.sh --host || true; fi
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
  cleanup) exec ./scripts/cleanup.sh --all ;;
  dashboard) shift; dashboard_cmd "$@" ;;
  cache)  shift; cache_cmd "$@" ;;
  cron)   cron_manage "${2:-status}" ;;
  swap)   swap_cmd "${2:-}" ;;
  limits)
    [[ -f .env ]] && load_env || RUNNERS="${RUNNERS:-$DEFAULT_RUNNERS}"
    calc_limits "${2:-$RUNNERS}" ;;
  usage)
    [[ -f .env ]] || die "no .env yet; run ./run.sh first"
    command -v python3 >/dev/null 2>&1 || die "python3 is required for the usage report"
    load_env; shift
    exec python3 scripts/usage.py "$@" ;;
  *)      die "usage: $0 [up|scale N|update|status|logs|down|cleanup|cron|usage|dashboard|cache|limits|swap]" ;;
esac
