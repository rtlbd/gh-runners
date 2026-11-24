# gh-runners

Ephemeral, containerized **self-hosted GitHub Actions runners** for a GitHub organization.
Each runner is paired with its own isolated Docker-in-Docker (DinD) daemon, so CI jobs can use Docker freely without touching the host's containers.

## Features

- **One command** to configure, build and start.
- **Ephemeral:** every runner executes exactly one job, then is replaced with a fresh registration.
- **Isolated Docker:** jobs use a per-runner DinD daemon, never the host's Docker socket.
- **No host ports:** containers started by a job are reachable as `localhost` from that job only.
- **Instant rollback:** a single repository/organization variable switches workflows between self-hosted and GitHub-hosted runners.

## Architecture

```
┌──────────────── runner-1 ────────────────┐   ┌──────────────── runner-2 ────────────────┐
│ GitHub runner  ──(shared network ns)──►  │   │ GitHub runner  ──(shared network ns)──►  │
│                           dind-1 daemon  │   │                           dind-2 daemon  │
└──────────────────────────────────────────┘   └──────────────────────────────────────────┘
```

## Requirements

- Linux host (x86_64) with Docker Engine and Docker Compose v2
- A GitHub organization where you can manage runners
- A fine-grained personal access token with the organization permission **Self-hosted runners: Read and write**
- A runner group (default name: `docker-runners`) that is restricted to the repositories allowed to use these runners

## Quick start

```bash
git clone https://github.com/<owner>/gh-runners.git && cd gh-runners && ./run.sh
```

On first run `./run.sh` asks for the organization name and the token (input is hidden), writes them to a private `.env` file (mode `600`), validates the token and runner group, builds the image, starts the stack and waits until the runners are online.

Non-interactive:

```bash
ORG_NAME=my-org ORG_PAT=github_pat_... ./run.sh
```

## Using the runners in workflows

Target the runners with the labels `self-hosted` and `docker-runner`:

```yaml
runs-on: [self-hosted, docker-runner]
```

To make the choice switchable without editing workflows, read it from a variable and fall back to a hosted runner:

```yaml
runs-on: ${{ fromJSON(vars.RUNS_ON || '"ubuntu-latest"') }}
```

| Action | How |
|---|---|
| Use self-hosted runners | Set variable `RUNS_ON` to `["self-hosted","docker-runner"]` |
| Roll back to GitHub-hosted | Delete the `RUNS_ON` variable |

## Commands

| Command | Description |
|---|---|
| `./run.sh` | Configure (first run), build and start (`RUNNERS` pairs, default 2) |
| `./run.sh scale N` | Run **N runners at the same time** (1-5); remembered in `.env` |
| `./run.sh status` | Show the configured runner count and container state |
| `./run.sh logs` | Follow logs |
| `./run.sh update` | Pull newer base images, rebuild, restart |
| `./run.sh down` | Stop and remove containers (volumes are kept) |
| `./run.sh dashboard` | Start the web dashboard (see *Dashboard*); also `passwd`, `status`, `logs`, `down` |
| `./run.sh usage` | How long the runners worked, per job, repository and runner (see *Usage report*) |
| `./run.sh cleanup` | Free disk space used by the DinD build caches now |
| `./run.sh cron install` | Run the cleanup automatically every day at 04:17 (`remove` / `status` also available) |

### Disk cleanup

The DinD daemons keep image and build caches between jobs, which makes builds fast but fills the disk quickly (tens of GB per day on a busy day). Turn on the daily cleanup once:

```bash
./run.sh cron install      # daily at 04:17, log in cleanup.log
./run.sh cron status
```

`scripts/cleanup.sh` only prunes the sidecars' private Docker daemons, never the host's. It removes everything unused that is older than 24 hours. When the disk holding Docker's data is at or above 70% it prunes harder (everything unused older than 2 hours, including unused volumes), so it also acts as a safety net before the disk is full. Tune it with `CLEANUP_KEEP`, `CLEANUP_DISK_PERCENT` and `CLEANUP_PRESSURE_KEEP` in `.env`.

## Configuration

Set in `.env` (see `.env.example`):

| Variable | Default | Description |
|---|---|---|
| `ORG_NAME` | — (required) | GitHub organization |
| `ORG_PAT` | — (required) | Access token used to register runners |
| `RUNNER_GROUP` | `docker-runners` | Runner group to join |
| `RUNNER_LABEL` | `docker-runner` | Additional runner label |
| `RUNNERS` | `2` | Runners working at the same time (1-5), set by `./run.sh scale N` |
| `RUNNER_CPUS` / `RUNNER_MEMORY` | `4` / auto | Limits per runner container |
| `DIND_CPUS` / `DIND_MEMORY` | `4` / auto | Limits per DinD daemon |

## Dashboard

A mobile-friendly web dashboard (Go + SQLite, single container) for the whole stack:

- **Runners at a glance:** how many exist, run, are busy, idle or stopped, which job each one is running and for how long, its GitHub status and labels, CPU and memory of every runner and Docker daemon, uptime and restarts.
- **Control:** start, stop, restart or re-register a runner; **scale** to 1-5 with live output; run disk cleanup or rebuild & update. Every action asks for confirmation (with a warning when it would cancel a running job) and is written to the activity log.
- **Live logs** of any runner or Docker daemon, with filter, pause, timestamps, wrap and download.
- **Minutes:** job time per repository for today, yesterday, this and last month, any range and all time, a daily chart and a monthly chart stacked by repository, the slowest jobs, minutes per runner, recent jobs with links, CSV export. Jobs are copied from GitHub into SQLite, so history outlives GitHub's own retention.
- **Server:** CPU load, memory and disk of the host.
- **Sign in** with username and password (PBKDF2 hashes, HttpOnly SameSite cookies, CSRF protection, lock-out after repeated failures), password change, dark and light theme.

```bash
./run.sh dashboard            # build and start; asks for the first login
./run.sh dashboard passwd     # add a user or change a password
./run.sh dashboard logs | status | down
```

It listens on `http://127.0.0.1:8090` by default. Set `DASHBOARD_BIND=0.0.0.0` (and optionally `DASHBOARD_PORT`) in `.env` to reach it from your LAN, then run `./run.sh dashboard` again.

**HTTPS.** Put your certificate in `dashboard/certs/` as `fullchain.pem` and `privkey.pem` (the folder is git-ignored apart from a `.gitkeep`, so keys are never committed), then run `./run.sh dashboard` again. An nginx container (`nginx:1.31.9-alpine3.24`) now serves `https://127.0.0.1:8443` and forwards to the dashboard. Set `PROXY_BIND=0.0.0.0` and `PROXY_PORT=443` in `.env` to publish it directly, or point a tunnel at the local port. Set `TRUST_PROXY=1` so the sign-in lock-out sees the real client address. Without certificate files the HTTPS container is simply not started. After renewing a certificate, run `docker compose -f dashboard/docker-compose.yml restart proxy`.

**Minutes need a token that can read Actions data.** Either add the repository permission *Actions: Read-only* to `ORG_PAT`, or put a separate fine-grained token in `USAGE_TOKEN`. Days and months are calendar days in `TZ` (for example `TZ=Asia/Dhaka`). Without such a token everything else works and the usage page explains what is missing.

**Security:** the dashboard mounts the Docker socket to manage the runners, so a dashboard login is effectively root on this host. Use a strong password, keep it bound to localhost or a trusted network, and if you publish it (for example through a tunnel) only do so behind HTTPS. When a reverse proxy sets `X-Forwarded-For`, set `TRUST_PROXY=1` so the lock-out counts the real client address.

## Usage report

```bash
./run.sh usage                       # last 24 hours
./run.sh usage --days 7              # last week
./run.sh usage --days 30 --repos app,api
./run.sh usage --all                 # also count GitHub-hosted jobs
```

Prints the time jobs occupied the self-hosted runners, as three tables: per job (`repo / workflow / job`), per repository and per runner, with the number of jobs, the average duration, and the total in minutes (also rounded up per job the way GitHub bills hosted minutes). Several runners work in parallel, so the total can exceed the elapsed time.

It reads job timings from the GitHub API, so it needs `USAGE_TOKEN` in `.env`: a fine-grained token whose resource owner is your organization, with the repository permission *Actions: Read-only* on the repositories you want to measure. This is separate from `ORG_PAT`, which can only register runners. GitHub also shows organization-wide numbers in the web UI (*Insights → Actions usage metrics*, where available on your plan).

## Scaling

```bash
./run.sh scale 3      # 3 jobs at the same time
./run.sh scale 5      # up to 5
```

Each runner takes one job at a time, so `N` runners = `N` concurrent jobs; the rest queue. `scale` starts the missing pairs, removes the surplus ones (their caches stay in Docker volumes) and waits until all runners are online.

**KVM (Android emulator, QEMU/KVM jobs).** If the host has `/dev/kvm`, `./run.sh` passes it into every runner container (via `docker-compose.kvm.yml`) and remembers that as `KVM=1` in `.env`; `KVM=0` turns it off. Check the host with `ls -l /dev/kvm` and `sudo apt install cpu-checker && kvm-ok`. If it is missing, enable VT-x/AMD-V in the BIOS (`sudo modprobe kvm_intel` or `kvm_amd`), or, when this machine is itself a VM, enable nested virtualization on the hypervisor (host CPU passthrough). Run `./run.sh up` once on the host after pulling: that creates the runners with the device (running jobs are interrupted) and stores the setting, so scaling from the dashboard keeps it.

**Memory is shared.** Unless `RUNNER_MEMORY` / `DIND_MEMORY` are set in `.env`, `./run.sh` gives the pairs 85% of the host RAM, split between them (60% DinD, 40% runner, because image builds run inside the DinD daemon; caps 6 GB and 4 GB), so a busy stack cannot starve other workloads on the machine. More runners therefore means less memory per job: on an 11 GB host, 3 runners get about 1.3 GB (runner) + 2 GB (DinD) each, 5 runners only about 0.8 GB + 1.2 GB, which is enough for linting and small test suites but not for Rust or QEMU image builds or `go test -race`; those get OOM-killed (`dmesg -T | grep -i oom`). Limits are ceilings, not reservations: for build-heavy repositories set for example `DIND_MEMORY=6g` and `RUNNER_MEMORY=2g` in `.env` and keep the runner count at 3 or fewer. The script warns when a DinD daemon would get less than 2 GB.

## Security considerations

- **Never use these runners for public repositories.** Pull requests from forks would execute untrusted code on your host. Keep the runner group restricted to private repositories and leave *Allow public repositories* disabled.
- DinD containers run with `privileged: true`. They are isolated from the host's Docker daemon, but this is not a hard security boundary; run the stack on a dedicated host or VM if the machine holds sensitive data.
- The token only registers runners. Keep `.env` private and rotate the token if it is ever exposed.
- This repository is public, so its own workflow runs on the self-hosted runners **only for pushes** (made by people with write access), and only when `RUNS_ON` is shared with it. Pull requests always run on GitHub-hosted runners. Because the runner group must allow public repositories for this, also set *Require approval for all outside collaborators* under Actions settings, and never point other workflows triggered by pull requests at these runners.

## Troubleshooting

| Symptom | Likely cause |
|---|---|
| `./run.sh` reports token rejected | Token lacks *Self-hosted runners: Read and write* or has a different resource owner |
| `runner group '...' not found` | Create the group under *Organization settings → Actions → Runner groups* |
| Jobs stay *Queued* | Repository not allowed in the runner group, or `RUNS_ON` / label mismatch |
| `Cannot connect to the Docker daemon` in a job | The DinD sidecar is unhealthy; check `./run.sh status` |
| arm64, macOS or Windows jobs never start | These runners are Linux x86_64 only; keep such jobs on hosted runners |
