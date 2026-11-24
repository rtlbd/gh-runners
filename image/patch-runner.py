#!/usr/bin/env python3
"""Switch the runner between GitHub's cache service and a local cache server.

The runner overwrites ACTIONS_RESULTS_URL for every job, so a value set in the container is
lost. Renaming that string inside Runner.Worker.dll (same length, UTF-16LE) makes the runner
write a dummy variable instead, and the value from the container's environment survives.

  enable   patch the runner (idempotent)
  disable  restore the stock behaviour (idempotent)
  status   print "patched", "stock" or "unknown"
  check    exit 0 if the patch is applicable to this runner version, 1 if not
"""
import os
import sys
import tempfile

DLL = os.environ.get("RUNNER_WORKER_DLL", "/actions-runner/bin/Runner.Worker.dll")
STOCK = "ACTIONS_RESULTS_URL".encode("utf-16-le")
PATCHED = "ACTIONS_RESULTS_ORL".encode("utf-16-le")
assert len(STOCK) == len(PATCHED)


def state(data):
    if STOCK in data:
        return "stock"
    if PATCHED in data:
        return "patched"
    return "unknown"


def rewrite(path, data):
    """Replace the file atomically, keeping owner and mode (a half-written DLL would break the runner)."""
    st = os.stat(path)
    fd, tmp = tempfile.mkstemp(dir=os.path.dirname(path), prefix=".patch-")
    try:
        with os.fdopen(fd, "wb") as f:
            f.write(data)
            f.flush()
            os.fsync(f.fileno())
        os.chmod(tmp, st.st_mode & 0o7777)
        try:
            os.chown(tmp, st.st_uid, st.st_gid)
        except PermissionError:
            pass
        os.replace(tmp, path)
    except BaseException:
        if os.path.exists(tmp):
            os.unlink(tmp)
        raise


def main(argv):
    if len(argv) != 2 or argv[1] not in ("enable", "disable", "status", "check"):
        print(__doc__, file=sys.stderr)
        return 2
    cmd = argv[1]
    try:
        with open(DLL, "rb") as f:
            data = f.read()
    except OSError as e:
        print(f"patch-runner: cannot read {DLL}: {e}", file=sys.stderr)
        return 1
    cur = state(data)
    if cmd == "status":
        print(cur)
        return 0
    if cmd == "check":
        return 0 if cur != "unknown" else 1
    if cur == "unknown":
        print(f"patch-runner: ACTIONS_RESULTS_URL not found in {DLL}; this runner version is not supported", file=sys.stderr)
        return 1
    want = "patched" if cmd == "enable" else "stock"
    if cur == want and (PATCHED if want == "stock" else STOCK) not in data:
        return 0
    if cmd == "enable":
        data = data.replace(STOCK, PATCHED)
    else:
        data = data.replace(PATCHED, STOCK)
    rewrite(DLL, data)
    print(f"patch-runner: runner is now {want}")
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
