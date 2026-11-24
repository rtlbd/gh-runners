#!/usr/bin/env bash
# Checks the CPU and memory limits ./run.sh computes (./run.sh limits), on simulated hosts.
set -euo pipefail
cd "$(dirname "$0")/../.."
fail=0
check() { # name, expected substring, output
  if [[ "$3" == *"$2"* ]]; then echo "ok   $1"; else echo "FAIL $1: wanted '$2' in:"; echo "$3"; fail=1; fi
}
lim() { env -u RUNNER_MEMORY -u DIND_MEMORY -u RUNNER_CPUS -u DIND_CPUS -u MEMORY_MODE -u MEMORY_SLOTS \
  HOST_MEM_MB=11876 HOST_CPUS=16 "$@" ./run.sh limits 10 2>&1; }

out="$(env -u RUNNER_MEMORY -u DIND_MEMORY -u MEMORY_MODE HOST_MEM_MB=11876 HOST_CPUS=16 ./run.sh limits 10 2>&1)"
check "shared is the default"                    "Shared limits" "$out"
check "one job may use every core"               "up to 16 cores" "$out"
check "one job may use most of the RAM"          "3532m runner + 7570m Docker" "$out"
check "fair share of 10 pairs"                   "404m + 605m" "$out"
out="$(env -u RUNNER_MEMORY -u DIND_MEMORY -u MEMORY_MODE HOST_MEM_MB=11876 HOST_CPUS=16 ./run.sh limits 1 2>&1)"
check "one pair: reservation stays below limit"  "1766m + 6056m" "$out"
out="$(lim DIND_MEMORY=1g)"
check ".env limit wins"                          "3532m runner + 1g Docker" "$out"
out="$(env -u RUNNER_MEMORY -u MEMORY_MODE HOST_MEM_MB=11876 HOST_CPUS=16 DIND_MEMORY=1g ./run.sh limits 2 2>&1)"
check "reservation kept under a small limit"     "2019m + 512m" "$out"
out="$(lim DIND_CPUS=6)"
check ".env CPUs win"                            "up to 6 cores" "$out"
out="$(lim MEMORY_MODE=fixed)"
check "fixed mode keeps the old rule"            "Fixed limits per pair: runner 1346m, DinD 2018m" "$out"
out="$(env -u MEMORY_SLOTS HOST_MEM_MB=11876 MEMORY_MODE=bogus ./run.sh limits 2 2>&1 || true)"
check "unknown mode is refused"                  "MEMORY_MODE must be shared or fixed" "$out"
exit "$fail"
