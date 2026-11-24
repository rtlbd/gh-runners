import os
import stat
import subprocess
import sys
import tempfile
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
SCRIPT = os.path.join(os.path.dirname(HERE), "patch-runner.py")
STOCK = "ACTIONS_RESULTS_URL".encode("utf-16-le")
PATCHED = "ACTIONS_RESULTS_ORL".encode("utf-16-le")
FILLER = b"MZ\x90\x00" + os.urandom(64)


class PatchRunnerTest(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.TemporaryDirectory()
        self.dll = os.path.join(self.dir.name, "Runner.Worker.dll")

    def tearDown(self):
        self.dir.cleanup()

    def write(self, data, mode=0o644):
        with open(self.dll, "wb") as f:
            f.write(data)
        os.chmod(self.dll, mode)

    def read(self):
        with open(self.dll, "rb") as f:
            return f.read()

    def run_cmd(self, cmd):
        env = dict(os.environ, RUNNER_WORKER_DLL=self.dll)
        return subprocess.run([sys.executable, SCRIPT, cmd], env=env, capture_output=True, text=True)

    def test_enable_and_disable_roundtrip(self):
        original = FILLER + STOCK + FILLER + STOCK + FILLER
        self.write(original)
        self.assertEqual(self.run_cmd("status").stdout.strip(), "stock")
        self.assertEqual(self.run_cmd("enable").returncode, 0)
        patched = self.read()
        self.assertEqual(len(patched), len(original))
        self.assertNotIn(STOCK, patched)
        self.assertEqual(patched.count(PATCHED), 2)
        self.assertEqual(self.run_cmd("status").stdout.strip(), "patched")
        self.assertEqual(self.run_cmd("disable").returncode, 0)
        self.assertEqual(self.read(), original)

    def test_idempotent(self):
        self.write(FILLER + STOCK + FILLER)
        self.run_cmd("enable")
        once = self.read()
        r = self.run_cmd("enable")
        self.assertEqual(r.returncode, 0)
        self.assertEqual(r.stdout, "")
        self.assertEqual(self.read(), once)
        self.run_cmd("disable")
        r = self.run_cmd("disable")
        self.assertEqual((r.returncode, r.stdout), (0, ""))

    def test_mixed_state_is_normalised(self):
        self.write(FILLER + STOCK + FILLER + PATCHED)
        self.assertEqual(self.run_cmd("enable").returncode, 0)
        self.assertNotIn(STOCK, self.read())

    def test_unknown_runner_version(self):
        self.write(FILLER)
        self.assertEqual(self.run_cmd("status").stdout.strip(), "unknown")
        self.assertEqual(self.run_cmd("check").returncode, 1)
        r = self.run_cmd("enable")
        self.assertEqual(r.returncode, 1)
        self.assertEqual(self.read(), FILLER)

    def test_check_ok_for_both_states(self):
        self.write(FILLER + STOCK)
        self.assertEqual(self.run_cmd("check").returncode, 0)
        self.write(FILLER + PATCHED)
        self.assertEqual(self.run_cmd("check").returncode, 0)

    def test_keeps_mode_and_leaves_no_temp_files(self):
        self.write(FILLER + STOCK, mode=0o755)
        self.run_cmd("enable")
        self.assertEqual(stat.S_IMODE(os.stat(self.dll).st_mode), 0o755)
        self.assertEqual(os.listdir(self.dir.name), ["Runner.Worker.dll"])

    def test_missing_file(self):
        os.unlink(self.dll) if os.path.exists(self.dll) else None
        self.assertEqual(self.run_cmd("enable").returncode, 1)

    def test_bad_usage(self):
        self.assertEqual(self.run_cmd("bogus").returncode, 2)


if __name__ == "__main__":
    unittest.main()
