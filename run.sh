#!/usr/bin/env bash
# Single entry point for the runner stack.
#
#   ./run.sh            configure (first run), build and start
#   ./run.sh status     show containers and runner state
#   ./run.sh logs       follow runner logs
#   ./run.sh update     pull latest base images, rebuild, restart
#   ./run.sh down       stop and remove containers (volumes are kept)
#
# Non-interactive first run:  ORG_NAME=my-org ORG_PAT=... ./run.sh
set -euo pipefail
cd "$(dirname "$0")"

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

preflight() {
  command -v curl >/dev/null 2>&1 || return 0
  set -a; . ./.env; set +a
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

wait_ready() {
  echo "Waiting for runners to connect..."
  for _ in $(seq 1 45); do
    if [[ "$(docker compose logs runner-1 runner-2 2>&1 | grep -c 'Listening for Jobs')" -ge 2 ]]; then
      echo "All runners are online."; return 0
    fi
    sleep 2
  done
  echo "Runners not online yet; check './run.sh logs'." >&2
}

case "${1:-up}" in
  up)     configure; preflight; docker compose up -d --build --remove-orphans; wait_ready ;;
  update) configure; preflight; docker compose build --pull; docker compose up -d --remove-orphans; wait_ready ;;
  status) docker compose ps ;;
  logs)   docker compose logs -f --tail=100 ;;
  down)   docker compose down ;;
  *)      die "usage: $0 [up|update|status|logs|down]" ;;
esac
