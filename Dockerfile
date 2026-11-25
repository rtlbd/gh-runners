# Self-hosted GitHub Actions runner image on a Linux host.
#
# Base: myoung34/github-runner (registers itself, supports EPHEMERAL mode).
# On top we add the tools that GitHub-hosted ubuntu images ship but the
# base image does not (mysql client, dig/kdig, build tools, docker plugins ...).
ARG BASE_TAG=ubuntu-noble
FROM myoung34/github-runner:${BASE_TAG}

# Marks the images of this stack: ./run.sh cleanup removes old ones and never touches others.
LABEL io.gh-runners.image=runner

USER root

# The base image is not rebuilt for every Ubuntu security update: install them here (the image
# scan in CI fails on fixable critical vulnerabilities).
RUN apt-get update \
 && DEBIAN_FRONTEND=noninteractive apt-get upgrade -y \
 && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
      build-essential pkg-config libssl-dev \
      ca-certificates curl git jq unzip zip openssl sudo procps iproute2 \
      mariadb-client \
      dnsutils knot-dnsutils \
      python3 python3-pip yamllint golang-go shellcheck \
 && rm -rf /var/lib/apt/lists/*

# Docker CLI + compose + buildx. The daemon is NOT here: jobs talk to the
# per-runner DinD sidecar via DOCKER_HOST (see docker-compose.yml).
# Docker 29 clients work with the Docker 27 DinD daemons (they negotiate the API version).
COPY --from=docker:29-cli /usr/local/bin/docker /usr/local/bin/docker
COPY --from=docker:29-cli /usr/local/libexec/docker/cli-plugins/ /usr/local/libexec/docker/cli-plugins/

RUN docker --version && docker compose version && docker buildx version

# Helpers from image/. The wrapper entrypoint switches the runner between GitHub's cache service
# and a local cache server (CACHE_SERVER=1) and then runs the base image's entrypoint, which is
# renamed here; the hooks share installed tool versions between runners (see README, "Caches").
COPY image/ /opt/ghr/
RUN chmod +x /opt/ghr/*.sh /opt/ghr/patch-runner.py \
 && mv /entrypoint.sh /entrypoint.base.sh \
 && mv /opt/ghr/entrypoint.sh /entrypoint.sh \
 && mkdir -p /toolcache-shared
# Not fatal: without the patch the runner simply keeps using GitHub's cache (CACHE_SERVER=1 then warns at start).
RUN python3 /opt/ghr/patch-runner.py check || echo "warning: this runner version cannot be patched for a local cache server"
