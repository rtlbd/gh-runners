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
git clone https://github.com/rtlbd/gh-runners.git && cd gh-runners && ./run.sh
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
| `./run.sh scale N` | Run **N runners at the same time** (1-10); remembered in `.env` |
| `./run.sh status` | Show the configured runner count and container state |
| `./run.sh logs` | Follow logs |
| `./run.sh update` | Pull newer base images, rebuild (or pull the release image, see *Release images*), restart, remove the replaced image |
| `./run.sh down` | Stop and remove containers (volumes are kept) |
| `./run.sh dashboard` | Start the web dashboard (see *Dashboard*); also `passwd`, `status`, `logs`, `down` |
| `./run.sh cache` | Show the Docker Hub mirror, cache server and shared tool cache (see *Caches*) |
| `./run.sh usage` | How long the runners worked, per job, repository and runner (see *Usage report*) |
| `./run.sh cleanup` | Free disk space now: everything unused in the runners' Docker daemons, old images and build cache (same as the dashboard's *Disk cleanup* button) |
| `./run.sh cron install` | Run the cleanup automatically every day at 04:17 (`remove` / `status` also available) |
| `./run.sh limits` | Show the CPU and memory limits the runners get on this host |
| `./run.sh swap 8G` | Add a swap file so a job that overshoots the RAM slows down instead of being killed (needs sudo) |

### Disk cleanup

The DinD daemons keep image and build caches between jobs, which makes builds fast but fills the disk quickly (tens of GB per day on a busy day). Turn on the daily cleanup once:

```bash
./run.sh cron install      # daily at 04:17, log in cleanup.log
./run.sh cron status
```

**Disk cleanup now** (the dashboard's *Disk cleanup* button, or `./run.sh cleanup`) removes everything unused, whatever its age: images, build cache, stopped containers, networks and volumes in every runner's Docker daemon; the Docker data and work volumes of runner pairs that are not running (after scaling down they keep their whole cache); and on the host the old images of this stack, untagged images and the build cache. Whatever a running job uses stays. Nothing has to be configured.

**A full disk does not lock you out.** The dashboard keeps 64 MB in reserve in its data volume and gives it back when the disk is (nearly) full, so it still starts, accepts your sign-in and runs *Disk cleanup* at 100%; it takes the reserve again once there is room. It also sends a *Server disk is full* alert.

**The daily cleanup** (`./run.sh cron install`) keeps the caches warm: it only removes what is older than 24 hours. When the disk holding Docker's data is at or above 70% it prunes harder (everything unused older than 2 hours, and unused volumes), and if the disk is still at 95% or more after that, everything unused. So it also acts as a safety net before the disk is full.

On the host's own Docker it only removes **images of this stack** (label `io.gh-runners.image`) that no container uses and that are not the configured ones, for example the image an update replaced, plus build cache older than 7 days (`CLEANUP_BUILD_CACHE_KEEP`). Other images on the host are never touched; `CLEANUP_HOST=0` turns this part off. `./run.sh update` runs it after every update.

**After every job** (on by default, `JOB_CLEANUP=0` turns it off) the runner removes the job's checkout and temporary files, and the stopped containers, unused networks and anonymous volumes in its Docker daemon. When a runner starts it also removes everything a previous job left behind, including containers that were still running (a job that was cancelled or killed). Downloaded actions, images and the build cache are kept, so the next build stays fast; the daily cleanup takes care of those. This only ever talks to the runner's own sidecar daemon, never the host's.

**Container logs** are rotated: at most 3 files of 10 MB per container (`LOG_MAX_FILES`, `LOG_MAX_SIZE`). New settings apply when the containers are recreated (`./run.sh up`, `./run.sh dashboard`).

## Configuration

Set in `.env` (see `.env.example`):

| Variable | Default | Description |
|---|---|---|
| `ORG_NAME` | — (required) | GitHub organization |
| `ORG_PAT` | — (required) | Access token used to register runners |
| `RUNNER_GROUP` | `docker-runners` | Runner group to join |
| `RUNNER_LABEL` | `docker-runner` | Additional runner label |
| `RUNNERS` | `2` | Runners working at the same time (1-10), set by `./run.sh scale N` |
| `MEMORY_MODE` | `shared` | `shared`: all pairs share the host's cores and RAM, balanced by the kernel; `fixed`: equal shares (see *Scaling*) |
| `RUNNER_CPUS` / `RUNNER_MEMORY` | auto | Limits per runner container |
| `DIND_CPUS` / `DIND_MEMORY` | auto | Limits per DinD daemon |
| `MEMORY_SLOTS` | `3` | `fixed` mode only: memory limits are sized for this many jobs at full size |
| `REGISTRY_MIRROR` | `1` | Docker Hub pull-through cache; `0` turns it off (see *Caches*) |
| `CACHE_SERVER` | `0` | `1` starts a local GitHub Actions cache and patches the runner (see *Caches*) |
| `SHARED_TOOLCACHE` | `1` | Share Go/Node/Python/... installs between runners; `0` turns it off |

## Dashboard

A mobile-friendly web dashboard (Go + SQLite, single container) for the whole stack:

- **Runners at a glance:** how many exist, run, are busy, idle or stopped, which job each one is running, in which repository (with a link to the run on GitHub) and for how long, its GitHub status and labels, CPU and memory of every runner and Docker daemon, uptime and restarts.
- **Control:** start, stop, restart or re-register a runner; **scale** to 1-10 with live output; run disk cleanup or rebuild & update; **cancel the GitHub Actions run** a runner is working on. Every action asks for confirmation (with a warning when it would cancel a running job) and is written to the activity log.
- **Alerts** to Telegram, Discord or a webhook: a runner down, a job stuck, the disk filling up, the same job failing again and again, out-of-memory kills.
- **Backups** of the dashboard database every day, the last seven kept, a copy sent to Telegram.
- **Savings:** what the minutes would have cost on GitHub-hosted runners, per repository and month.
- **Live logs** of any runner or Docker daemon, with filter, pause, timestamps, wrap and download.
- **Minutes:** job time per repository for today, yesterday, this and last month, any range and all time, a daily chart and a monthly chart stacked by repository, the slowest jobs, minutes per runner, recent jobs with links, CSV export. Jobs are copied from GitHub into SQLite, so history outlives GitHub's own retention.
- **Server:** CPU load, memory and disk of the host.
- **Sign in** with username and password (PBKDF2 hashes, HttpOnly SameSite cookies, CSRF protection, lock-out after repeated failures), optional **two-factor codes** (TOTP) and optional **Cloudflare Access** in front, password change, dark and light theme.

```bash
./run.sh dashboard            # build and start; asks for the first login
./run.sh dashboard passwd     # add a user or change a password
./run.sh dashboard backup     # back up the database now
./run.sh dashboard logs | status | down
```

It listens on `http://127.0.0.1:8090` by default. Set `DASHBOARD_BIND=0.0.0.0` (and optionally `DASHBOARD_PORT`) in `.env` to reach it from your LAN, then run `./run.sh dashboard` again.

**HTTPS.** Put your certificate in `dashboard/certs/` as `fullchain.pem` and `privkey.pem` (the folder is git-ignored apart from a `.gitkeep`, so keys are never committed), then run `./run.sh dashboard` again. An nginx container (`nginx:1.31.9-alpine3.24`) now serves `https://127.0.0.1:8443` and forwards to the dashboard. Set `PROXY_BIND=0.0.0.0` and `PROXY_PORT=443` in `.env` to publish it directly, or point a tunnel at the local port. Set `TRUST_PROXY=1` so the sign-in lock-out sees the real client address. Without certificate files the HTTPS container is simply not started. After renewing a certificate, run `docker compose -f dashboard/docker-compose.yml restart proxy`.

**Minutes need a token that can read Actions data.** Either add the repository permission *Actions: Read-only* to `ORG_PAT`, or put a separate fine-grained token in `USAGE_TOKEN`. Days and months are calendar days in `TZ` (for example `TZ=Asia/Dhaka`). Without such a token everything else works and the usage page explains what is missing.

**Security:** the dashboard mounts the Docker socket to manage the runners, so a dashboard login is effectively root on this host. Use a strong password, keep it bound to localhost or a trusted network, and if you publish it (for example through a tunnel) only do so behind HTTPS. When a reverse proxy sets `X-Forwarded-For`, set `TRUST_PROXY=1` so the lock-out counts the real client address.

### Sign-in protection

The dashboard can start and stop your runners, so a stolen password should not be enough. Two layers can be added, alone or together; both are off until you turn them on.

**Two-factor codes (TOTP).** *Settings → Two-factor sign-in → Set up*: enter your password, scan the QR code with an authenticator app (Google Authenticator, Microsoft Authenticator, Authy, 1Password ...; on a phone, tap the link instead), and type the 6-digit code it shows. You then get 10 recovery codes, shown once: keep them somewhere safe. From then on, signing in asks for the password and then a code, or a recovery code (each works once).

- A code works once: a code that was already used is refused for its 30 seconds, and the previous and next 30-second code are accepted, so a phone clock that is a little off still works.
- Wrong codes count towards the sign-in lock-out (5 failures, then 1 to 16 minutes), also across new sign-ins with a right password, and one sign-in attempt ends after 5 wrong codes.
- `REQUIRE_2FA=1` in `.env` makes it mandatory: until a user has set it up, only Settings works, and it cannot be turned off.
- **Lost phone and recovery codes?** On the server: `./run.sh dashboard 2fa-off USER` turns it off for that user; then sign in with the password and set it up again.
- The secret is stored in the dashboard's database (it has to be readable to check codes). It is in the backups kept on the server but never in the copy sent to Telegram.

**Cloudflare Access.** Access signs people in at Cloudflare's edge (an emailed code, Google, GitHub ...) before a request reaches your server. The dashboard can also *verify* Cloudflare's signed token on every request, so a request that goes around Cloudflare (straight to your server's address) is refused, and so the real visitor address is known for the lock-out and the activity log.

1. In Cloudflare, *Zero Trust → Access → Applications → Add an application → Self-hosted*: the application domain is the dashboard's hostname (for example `runner.example.com`, which must be proxied, the orange cloud), and a policy that allows only you (for example *Emails*: your address).
2. Open the application and copy its **Application Audience (AUD) Tag**. Your **team name** is the part before `.cloudflareaccess.com` (*Zero Trust → Settings*).
3. Put both in `.env` and run `./run.sh dashboard` again:

   ```
   CF_ACCESS_TEAM_DOMAIN=acme
   CF_ACCESS_AUD=<the AUD tag>
   ```
4. Check: the page now asks for the Cloudflare sign-in first, then the dashboard's own; `curl -I` straight to your server answers `403`. *Settings → System* shows who Cloudflare let in.

The check covers everything (page, API, live logs) except `/healthz`, which Docker's health check calls from inside. If only one of the two settings is set, the dashboard refuses to start rather than run unprotected. Cloudflare's signing keys are fetched from `https://<team>.cloudflareaccess.com/cdn-cgi/access/certs` (so the dashboard needs outbound HTTPS) and kept for up to a day if Cloudflare cannot be reached. Browsers only: API clients without a Cloudflare sign-in are refused.

### Alerts

Set at least one channel in `.env` and run `./run.sh dashboard` again; **Settings → Send test alert** checks it. Without a channel the problems still show at the top of the Overview.

| Channel | Settings |
|---|---|
| Telegram | `TELEGRAM_BOT_TOKEN` (create a bot with @BotFather) and `TELEGRAM_CHAT_ID` (send the bot a message, then open `https://api.telegram.org/bot<token>/getUpdates` in your own browser: the id is `chat.id`; groups have a negative id) |
| Discord | `DISCORD_WEBHOOK_URL` (channel settings → Integrations → Webhooks) |
| Webhook | `ALERT_WEBHOOK_URL`: receives `{"kind","key","title","text","name","time"}` as JSON; `kind` is `alert`, `resolved`, `event` or `test` |

What is checked, every minute (all thresholds are in `.env.example`):

- a runner that should be running is stopped, or its container runs but GitHub does not see it online, for 5 minutes (a runner is briefly offline between ephemeral jobs; nothing is reported while a scale or update is running);
- a job has been running longer than `ALERT_STUCK_HOURS` (6): use **Cancel run** on the runner card;
- the Docker disk is at `ALERT_DISK_PERCENT` (80%) or more: run **Disk cleanup**;
- the server's RAM is `ALERT_MEMORY_PERCENT` (90%) or more used for `ALERT_MEMORY_MINUTES` (5) minutes;
- the same job failed `ALERT_FAIL_STREAK` (3) runs in a row, the last one within a day (cancelled runs are ignored; needs the usage token);
- a container's memory limit killed a process (out of memory), also inside a Docker-in-Docker daemon;
- Docker itself cannot be reached.

A problem is reported once, repeated every `ALERT_REPEAT_HOURS` (6) while it lasts, and reported again when it is over. Every message is kept in **Activity**, with the channels that received it. Bot tokens and webhook URLs are never shown in the dashboard or in error messages.

### Backups

The dashboard keeps job history (minutes can only be read from GitHub for a limited time), users and the activity log in one SQLite file. Every day at `BACKUP_AT` (03:30 in `TZ`) a consistent copy is made while the dashboard runs, gzipped into the data volume (`/data/backups`), and the last `BACKUP_KEEP` (7) are kept. **Settings → Back up now** or `./run.sh dashboard backup` makes one on demand.

With Telegram set up, each backup is also sent to the chat as a file, **without password hashes, two-factor secrets and login sessions** (those stay on the server only). To restore, stop the dashboard, unpack the file over the database and start it again; users that are missing from a Telegram copy are created again with `./run.sh dashboard passwd` (and set up two-factor again):

```bash
./run.sh dashboard down
docker run --rm -v gh-runners-dashboard_dashboard-data:/data alpine sh -c \
  'cd /data && rm -f dashboard.db-wal dashboard.db-shm && gunzip -c backups/dashboard-YYYYMMDD-HHMMSS.db.gz > dashboard.db'
./run.sh dashboard           # for a Telegram copy: asks for the first user
```

### Cancel run

A busy runner card has **Cancel run**: it finds the workflow run behind the job (GitHub shows which runner works on which job) and cancels it, so the whole run stops, including its jobs on other runners. Once a job has run longer than the stuck limit the button becomes **Force cancel**, which skips `always()` steps and is for runs that ignore a normal cancel. Cancelling needs a token with the repository permission *Actions: Read and write*: put it in `CANCEL_TOKEN` (the read-only `USAGE_TOKEN` is not enough, and is the default if `CANCEL_TOKEN` is unset).

### Savings

**Usage** shows what the self-hosted minutes would have cost on GitHub-hosted runners: every job rounded up to whole minutes (as GitHub bills) times `HOSTED_RATE_USD` (default 0.008, the Linux 2-core price; check GitHub's current price list), per repository and month, in dollars and, with `USD_TO_BDT` (default 122; set the current rate, or 0 for dollars only), in taka. It is an estimate: public repositories are free on GitHub-hosted runners, so they save nothing, and the free minutes included in a GitHub plan are not subtracted.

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
./run.sh scale 10     # up to 10
```

Each runner takes one job at a time, so `N` runners = `N` concurrent jobs; the rest queue. `scale` starts the missing pairs, removes the surplus ones (their caches stay in Docker volumes) and waits until all runners are online.

**KVM (Android emulator, QEMU/KVM jobs).** If the host has `/dev/kvm`, `./run.sh` passes it into every runner container (via `docker-compose.kvm.yml`) and remembers that as `KVM=1` in `.env`; `KVM=0` turns it off. Check the host with `ls -l /dev/kvm` and `sudo apt install cpu-checker && kvm-ok`. If it is missing, enable VT-x/AMD-V in the BIOS (`sudo modprobe kvm_intel` or `kvm_amd`), or, when this machine is itself a VM, enable nested virtualization on the hypervisor (host CPU passthrough). Run `./run.sh up` once on the host after pulling: that creates the runners with the device (running jobs are interrupted) and stores the setting, so scaling from the dashboard keeps it.

**CPU and memory are shared.** By default (`MEMORY_MODE=shared`) the host's cores and RAM are one pool that the Linux kernel balances between the runners, like a load balancer; nothing is set aside for idle runners. Run `./run.sh limits` to see the numbers for your host.

- **CPU:** every runner and DinD daemon may use all cores. A single busy job gets the whole machine; when several are busy the kernel gives each an equal share.
- **Memory, two levels:** a *hard limit* lets one job use most of the RAM (of 85% of the host RAM: 75% for the DinD daemon, where image builds run, and 35% for the runner), so a heavy build runs while the others are idle. A *fair share* (85% of RAM divided by the number of runners, as `mem_reservation`) decides who gives memory back first when RAM runs short: containers above their share are reclaimed first. On a 16-core, 12 GB host with 10 runners, one job may use 16 cores and about 3.5 GB + 7.4 GB, and each keeps about 1 GB when all are busy.
- **When RAM is really exhausted** a job is killed, not the host: runner and DinD containers have `oom_score_adj 500`, so the kernel's OOM killer picks them before the dashboard, sshd or a tunnel client. Two heavy builds at once on a small host can still be more than the RAM; the dashboard reports server memory at `ALERT_MEMORY_PERCENT` (90%) and every OOM kill. `./run.sh swap 8G` adds a swap file (needs sudo, `vm.swappiness=10`), so a job that overshoots gets slower instead of being killed. If two heavy jobs collide often, give their workflows a dedicated runner label.
- `RUNNER_MEMORY`, `DIND_MEMORY`, `RUNNER_CPUS` and `DIND_CPUS` in `.env` always win. `MEMORY_MODE=fixed` restores equal shares instead: 85% of the RAM split into `MEMORY_SLOTS` (default 3) shares, one per pair (60% DinD / 40% runner, caps 6 GB / 4 GB), 4 cores each.

New limits apply when the containers are recreated: `./run.sh up` while the runners are idle.

**Disk.** Every pair keeps its own Docker cache, so 10 runners can use up to twice the disk of 5. The daily cleanup (`./run.sh cron install`) and the Docker Hub mirror keep that in check.

## Caches

Ephemeral runners start every job with an empty disk; three optional caches fix that. They are shared by all runner pairs, but the pairs still cannot reach each other: each pair only sees the shared services on its own network.

### Docker Hub mirror (on by default)

A `registry:3.0.0` container (`registry-mirror`) caches Docker Hub images. Every DinD daemon pulls through it first and falls back to Docker Hub if the mirror is down, so a failure never blocks a job. Layers are dropped seven days after they were stored (`REGISTRY_MIRROR_TTL`). The daily cleanup empties the DinD caches, and the mirror makes pulling the same images again fast.

- Set `DOCKERHUB_USER` and `DOCKERHUB_TOKEN` (an access token) in `.env` to pull with your own, higher rate limit.
- It covers `docker pull`, `docker run`, `docker build` with the default builder and Compose, for images from Docker Hub. It does not cover other registries (ghcr.io, quay.io, ...), and not BuildKit's `docker-container` driver, which `docker/setup-buildx-action` uses: BuildKit resolves base images itself.
- `REGISTRY_MIRROR=0` stops the container; the daemons then fall back to Docker Hub with a warning in their logs.

### Local GitHub Actions cache (opt-in)

With `CACHE_SERVER=1` a [github-actions-cache-server](https://github.com/falcondev-oss/github-actions-cache-server) (pinned version) stores `actions/cache`, `setup-*` caches and BuildKit `type=gha` caches on this machine instead of GitHub's cloud, at LAN speed. Workflows do not change. Every cache is scoped to its repository by the job's verified token. Entries unused for `CACHE_SERVER_DAYS` (14) are deleted, and the least recently used ones go first when the total passes `CACHE_SERVER_MAX_GB` (20).

```bash
echo 'CACHE_SERVER=1' >> .env
./run.sh up          # recreates the runners: do it when no job is running
./run.sh cache       # "runner binary: patched", both services reachable
```

Read this before turning it on, because it is not a supported GitHub feature:

- The runner overwrites the cache URL for every job. The image therefore renames that string inside `Runner.Worker.dll` at container start (`image/patch-runner.py`, same length, reversible, checked in CI) and sets `ACTIONS_RESULTS_URL` itself. It works on whatever runner version the image contains, also after an update. If a future runner can no longer be patched, the start log says so and caches keep going to GitHub.
- **Auto-update is switched off** for the runner (an update would restore the stock binary and silently send caches back to GitHub). GitHub stops sending jobs to a runner that is more than about 30 days behind, so run `./run.sh update` at least monthly, at a quiet time.
- Artifacts (`upload-artifact`) and the other results APIs go through the cache server, which forwards them to GitHub. While the server is down those steps fail; it restarts automatically.
- Jobs that run inside `container:` or Docker container actions may not see the cache URL (the patched runner exports it only to its own environment) and the cache server is not resolvable from such containers. Try your workflows first. `CACHE_SERVER=0` plus `./run.sh up` returns to GitHub's cache.
- A cache hit proves it works: `./run.sh cache` shows `cache_requests_total` growing after a job that uses a cache step. A misconfigured runner falls back to GitHub's cache without an error.
- Only run mutually trusted workflows on these runners (never fork pull requests), as with any self-hosted runner.

### Shared tool cache (on by default)

`setup-go`, `setup-node`, `setup-python` and friends install tool versions into `/opt/hostedtoolcache` on every runner. Without sharing, every runner downloads a new version itself. A runner hook now publishes the versions a job installed to a shared volume (`toolcache`) and the next job on any runner copies the ones it lacks before it starts (`image/toolcache-sync.sh`).

- Every runner keeps its own copy and the volume is only a store between jobs, so nothing changes under a running job. (Sharing the directory live would let one runner delete a version another is using, because the actions rewrite a version directory while installing.) Entries are published atomically and never modified.
- It uses disk once in the volume plus once per runner, and never fails a job. Reset it with `docker volume rm <project>_toolcache` while the stack is down; `SHARED_TOOLCACHE=0` turns it off.
- A job can add a tool directory that later jobs on any runner then use, the same trust boundary as a runner's own cache that already persists between jobs.

## Continuous integration

Every push and pull request runs `.github/workflows/validate.yml` (and every Monday, so newly published vulnerabilities show up). A release runs the same checks before it publishes images.

| Job | Checks |
|---|---|
| `lint` | shellcheck (all scripts), actionlint (workflows), hadolint (both Dockerfiles, exceptions in `.hadolint.yaml`), gitleaks (secrets in the whole git history) |
| `compose` | compose files, runner image build, image helpers, shell tests, Trivy scan of the runner image |
| `dashboard` | gofmt, `go mod tidy`/`verify`, `go vet`, staticcheck, build, tests with the race detector and a 70% coverage floor (coverage in the job summary), govulncheck, web assets, image build, smoke test (`/healthz`), Trivy scan |

The image scan (`scripts/scan-image.sh`, also usable on a server) fails on **critical** vulnerabilities that have a fix and lists **high** ones in the job summary. Fix a failure by rebuilding or updating the base image; a finding that does not apply goes in `.trivyignore` with a comment saying why. Tool versions are pinned at the top of the workflow.

## Release images

Building the runner image takes several minutes on every server. Instead, a release publishes both images to the GitHub Container Registry and the server only pulls them.

**Publish (maintainers).** Create a GitHub release with a tag such as `v1.2.0`. The *Release images* workflow runs the same checks as every push, then builds and pushes:

| Image | Tags |
|---|---|
| `ghcr.io/rtlbd/gh-runners` | `1.2.0`, `1.2`, `1`, `latest` |
| `ghcr.io/rtlbd/gh-runners-dashboard` | `1.2.0`, `1.2`, `1`, `latest` |

The images are published under the repository owner, `rtlbd` (registry names are lowercase). A pre-release (`v1.3.0-rc.1`) only gets its own tag; `v0.x` releases get no major tag. Only `linux/amd64` is built. A new package is private until you change it: *Packages* > the package > *Package settings* > *Change visibility*, or log the server in instead (`docker login ghcr.io` with a token that has `read:packages`).

**Use on a server.** Check out the matching release and set the images in `.env`:

```bash
git fetch --tags && git checkout v1.2.0
# .env
RUNNER_IMAGE=ghcr.io/rtlbd/gh-runners:1.2.0
DASHBOARD_IMAGE=ghcr.io/rtlbd/gh-runners-dashboard:1.2.0
```

`./run.sh` and `./run.sh dashboard` then pull these images instead of building (`./run.sh update` always pulls again, so a moving tag such as `1.2` picks up patch releases). Keep the checkout and the image on the same release: `run.sh` refuses a runner image that lacks the hooks the checkout uses. Remove the two lines to build locally again.

## Security considerations

- **Never use these runners for public repositories.** Pull requests from forks would execute untrusted code on your host. Keep the runner group restricted to private repositories and leave *Allow public repositories* disabled.
- DinD containers run with `privileged: true`. They are isolated from the host's Docker daemon, but this is not a hard security boundary; run the stack on a dedicated host or VM if the machine holds sensitive data.
- The token only registers runners. Keep `.env` private and rotate the token if it is ever exposed.
- This repository is public, so its own workflow runs on the self-hosted runners **only for pushes to `main`, the weekly run and pull requests from a branch of this repository** (made by people with write access), and only when `RUNS_ON` is shared with it. Pull requests from forks and from Dependabot always run on GitHub-hosted runners. Because the runner group must allow public repositories for this, also set *Require approval for all outside collaborators* under Actions settings, and never point other workflows triggered by pull requests at these runners.

## Troubleshooting

| Symptom | Likely cause |
|---|---|
| `./run.sh` reports token rejected | Token lacks *Self-hosted runners: Read and write* or has a different resource owner |
| `runner group '...' not found` | Create the group under *Organization settings → Actions → Runner groups* |
| Jobs stay *Queued* | Repository not allowed in the runner group, or `RUNS_ON` / label mismatch |
| `Cannot connect to the Docker daemon` in a job | The DinD sidecar is unhealthy; check `./run.sh status` |
| arm64, macOS or Windows jobs never start | These runners are Linux x86_64 only; keep such jobs on hosted runners |
