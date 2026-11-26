#!/usr/bin/env bash
# Scans a local Docker image for known vulnerabilities with Trivy (run in a container, so nothing
# is installed). Used by CI; also works on a server:  ./scripts/scan-image.sh gh-runners:local
#
# Fails (exit 1) on CRITICAL vulnerabilities that have a fixed version: those are fixed by
# rebuilding or by moving to a newer base image. HIGH ones are listed but do not fail. Accepted
# findings go in .trivyignore (one CVE id per line, with a comment saying why).
# Only vulnerabilities are scanned (not secrets in image files: that reads every file, which is slow
# on a home server's disk, and the repository is scanned for secrets by gitleaks). The default
# 5 minute limit was too short there, so TRIVY_TIMEOUT defaults to 30m.
# In GitHub Actions the result is also written to the job summary. TRIVY_DOCKER_ARGS adds options
# to the Trivy container (for example proxy settings).
set -euo pipefail
cd "$(dirname "$0")/.."

img="${1:?usage: $0 IMAGE}"
TRIVY_IMAGE="${TRIVY_IMAGE:-aquasec/trivy:0.69.3}"
work="$(mktemp -d "${RUNNER_TEMP:-/tmp}/scan.XXXXXX")"
trap 'rm -rf "$work"' EXIT

# Scanning a saved copy works the same with a local daemon and with a runner's DinD sidecar.
docker save "$img" -o "$work/image.tar"
read -r -a extra <<< "${TRIVY_DOCKER_ARGS:-}"
ignore=()
if [[ -f .trivyignore ]]; then cp .trivyignore "$work/.trivyignore"; ignore=(--ignorefile /work/.trivyignore); fi
docker run --rm "${extra[@]}" -v "$work:/work" "$TRIVY_IMAGE" image --quiet --input /work/image.tar \
  --scanners vuln --timeout "${TRIVY_TIMEOUT:-30m}" \
  --severity HIGH,CRITICAL --ignore-unfixed "${ignore[@]}" --format json --output /work/scan.json

python3 - "$img" "$work/scan.json" <<'PY'
import json, os, sys
img, path = sys.argv[1], sys.argv[2]
rows = []
for r in json.load(open(path)).get("Results") or []:
    for v in r.get("Vulnerabilities") or []:
        rows.append((v["Severity"], v["VulnerabilityID"], v["PkgName"], v.get("InstalledVersion", ""),
                     v.get("FixedVersion", ""), r["Target"]))
rows.sort(key=lambda x: (x[0] != "CRITICAL", x[2], x[1]))
crit = sum(1 for x in rows if x[0] == "CRITICAL")
high = len(rows) - crit
lines = [f"### Image scan: `{img}`", "",
         f"**{crit} critical** (fail) and **{high} high** (reported) vulnerabilities with a fix available.", ""]
if rows:
    lines += ["| Severity | ID | Package | Installed | Fixed in | Where |", "|---|---|---|---|---|---|"]
    lines += [f"| {s} | {i} | {p} | {iv} | {fv} | `{t}` |" for s, i, p, iv, fv, t in rows]
text = "\n".join(lines) + "\n"
print(text)
if os.environ.get("GITHUB_STEP_SUMMARY"):
    with open(os.environ["GITHUB_STEP_SUMMARY"], "a") as f:
        f.write(text + "\n")
if crit:
    print(f"::error::{img}: {crit} critical vulnerabilities with a fix. Rebuild, update the base image, "
          "or, if one does not apply, add it to .trivyignore with the reason.")
    sys.exit(1)
PY
