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
| `./run.sh` | Configure (first run), build and start |
| `./run.sh status` | Show container state |
| `./run.sh logs` | Follow logs |
| `./run.sh update` | Pull newer base images, rebuild, restart |
| `./run.sh down` | Stop and remove containers (volumes are kept) |

Optional maintenance — weekly pruning of the DinD caches (affects only the sidecars):

```cron
0 3 * * 0  /path/to/gh-runners/scripts/cleanup.sh >> /var/log/gh-runners-cleanup.log 2>&1
```

## Configuration

Set in `.env` (see `.env.example`):

| Variable | Default | Description |
|---|---|---|
| `ORG_NAME` | — (required) | GitHub organization |
| `ORG_PAT` | — (required) | Access token used to register runners |
| `RUNNER_GROUP` | `docker-runners` | Runner group to join |
| `RUNNER_LABEL` | `docker-runner` | Additional runner label |
| `RUNNER_CPUS` / `RUNNER_MEMORY` | `4` / `4g` | Limits per runner container |
| `DIND_CPUS` / `DIND_MEMORY` | `4` / `2g` | Limits per DinD daemon |

To change the number of runners, add or remove a `dind-N` / `runner-N` pair (plus its volumes and network) in `docker-compose.yml`.

## Security considerations

- **Never use these runners for public repositories.** Pull requests from forks would execute untrusted code on your host. Keep the runner group restricted to private repositories and leave *Allow public repositories* disabled.
- DinD containers run with `privileged: true`. They are isolated from the host's Docker daemon, but this is not a hard security boundary; run the stack on a dedicated host or VM if the machine holds sensitive data.
- The token only registers runners. Keep `.env` private and rotate the token if it is ever exposed.
- Workflows in this repository run on GitHub-hosted runners only.

## Troubleshooting

| Symptom | Likely cause |
|---|---|
| `./run.sh` reports token rejected | Token lacks *Self-hosted runners: Read and write* or has a different resource owner |
| `runner group '...' not found` | Create the group under *Organization settings → Actions → Runner groups* |
| Jobs stay *Queued* | Repository not allowed in the runner group, or `RUNS_ON` / label mismatch |
| `Cannot connect to the Docker daemon` in a job | The DinD sidecar is unhealthy; check `./run.sh status` |
| arm64, macOS or Windows jobs never start | These runners are Linux x86_64 only; keep such jobs on hosted runners |
