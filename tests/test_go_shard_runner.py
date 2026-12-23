"""Black-box checks with a deterministic fake Go executable; no live Go build."""
import os
from pathlib import Path
import signal
import subprocess
import sys
import tempfile
import time
import unittest

SCRIPT = Path(os.environ.get("SHARD_SCRIPT", str(Path(__file__).resolve().parents[1] / "tools/ci_test_shards.py"))).resolve()
FAKE_GO = r'''#!__PYTHON__
import json, os, sys, time
args = sys.argv[1:]
def event(action, package, name="", **fields):
    value = {"Action": action, "Package": package, **fields}
    if name:
        value["Test"] = name
    print(json.dumps(value), flush=True)
if "-list" in args:
    if os.environ["FAKE_MODE"] == "inventoryhang":
        time.sleep(20)
    print("TestVisible")
    sys.exit(0)
mode = os.environ["FAKE_MODE"]
with open(os.environ["ATTEMPTS"], "a") as out:
    out.write("attempt\n")
attempt = sum(1 for _ in open(os.environ["ATTEMPTS"]))
event("run", "fixture/ok", "TestVisible")
if mode.startswith("zero_") or (attempt > 1 and mode.startswith("retry_zero_")):
    kind = mode.rsplit("_", 1)[-1]
    if kind == "active":
        sys.exit(0)
    if kind == "test":
        event("fail", "fixture/ok", "TestVisible", Elapsed=0.1)
        event("fail", "fixture/ok")
    else:
        event("pass", "fixture/ok", "TestVisible", Elapsed=0.1)
        if kind == "package":
            event("fail", "fixture/ok")
        elif kind == "build":
            event("build-fail", "fixture/broken")
    sys.exit(0)
if mode == "signal":
    with open(os.environ["ATTEMPTS"] + ".pid", "w") as out:
        out.write(str(os.getpid()))
    time.sleep(20)
if mode == "hang":
    event("output", "fixture/ok", "TestVisible", Output="pending fixture diagnostics\n")
    time.sleep(20)
if attempt == 1:
    event("output", "fixture/ok", "TestVisible", Output="flaky fixture detail\n")
    event("fail", "fixture/ok", "TestVisible", Elapsed=0.1)
    if mode != "nopackage":
        event("fail", "fixture/ok")
    if mode == "partial":
        print('{"Action":', end="", flush=True)
    if mode == "unfinished":
        event("run", "fixture/incomplete", "TestVisible")
    if mode == "buildfail":
        event("build-fail", "fixture/broken")
    if mode == "mixed":
        event("output", "fixture/broken", Output="package failed independently\n")
        event("fail", "fixture/broken")
    sys.exit(1)
event("pass", "fixture/ok", "TestVisible", Elapsed=0.1)
event("pass", "fixture/ok")
'''

@unittest.skipUnless(os.name == "posix", "Go shard process groups require POSIX")
class GoShardRunnerTests(unittest.TestCase):
    def run_fixture(self, mode, *extra):
        with tempfile.TemporaryDirectory() as d:
            root = Path(d)
            go = root / "go"
            go.write_text(FAKE_GO.replace("__PYTHON__", sys.executable))
            go.chmod(0o700)
            attempts = root / "attempts"
            env = dict(os.environ, PATH=str(root)+os.pathsep+os.environ["PATH"],
                       ATTEMPTS=str(attempts), FAKE_MODE=mode)
            r = subprocess.run([sys.executable, str(SCRIPT), "go", "--module", d,
                                "--index", "0", "--count", "1", *extra], env=env,
                               capture_output=True, text=True, timeout=7)
            count = attempts.read_text().count("attempt") if attempts.exists() else 0
            return r, count
    def test_unrelated_package_failure_cannot_be_masked_by_test_retry(self):
        r, count = self.run_fixture("mixed")
        self.assertNotEqual(r.returncode, 0, r.stdout + r.stderr)
        self.assertEqual(count, 1)
        self.assertIn("package failed independently", r.stdout)
    def test_test_only_flake_retains_exact_retry(self):
        r, count = self.run_fixture("flake")
        self.assertEqual(r.returncode, 0, r.stdout+r.stderr)
        self.assertEqual(count, 2)
        self.assertIn("flaky_rerun_passed", r.stdout)
    def test_incomplete_and_build_failures_cannot_be_retried_green(self):
        for mode in ("unfinished", "buildfail", "nopackage", "partial"):
            with self.subTest(mode=mode):
                r, count = self.run_fixture(mode)
                self.assertNotEqual(r.returncode, 0, r.stdout+r.stderr)
                self.assertEqual(count, 1)
                if mode == "partial":
                    self.assertIn("invalid or partial Go JSON event", r.stdout+r.stderr)
    def test_exit_zero_cannot_mask_failed_or_unfinished_events(self):
        for kind in ("active", "test", "package", "build"):
            for prefix, expected_attempts in (("zero_", 1), ("retry_zero_", 2)):
                with self.subTest(kind=kind, prefix=prefix):
                    r, count = self.run_fixture(prefix+kind)
                    self.assertNotEqual(r.returncode, 0, r.stdout+r.stderr)
                    self.assertEqual(count, expected_attempts)
                    self.assertNotIn("flaky_rerun_passed", r.stdout)
    def test_inventory_uses_same_deadline(self):
        r, count = self.run_fixture("inventoryhang", "--deadline-seconds", "1")
        self.assertNotEqual(r.returncode, 0)
        self.assertEqual(count, 0)
        self.assertIn("Go inventory", r.stdout)
        self.assertIn("deadline exceeded", r.stdout)
    def test_retry_decision_table_without_io(self):
        sys.path.insert(0, str(SCRIPT.parents[1]))
        from tools.ci_test_shards import retryable_test_failures
        failed = {("p", "TestB"), ("p", "TestA"), ("q", "TestA")}
        for packages, unfinished, build, expected in (
            ({"p", "q"}, set(), False, ["TestA", "TestB"]),
            ({"p", "q", "r"}, set(), False, []),
            ({"p"}, set(), False, []),
            ({"p", "q"}, {("p", "TestOther")}, False, []),
            ({"p", "q"}, set(), True, []),
        ):
            with self.subTest(packages=packages, unfinished=unfinished, build=build):
                self.assertEqual(retryable_test_failures(failed, packages, unfinished, build), expected)
    def test_sigterm_cleans_up_owned_process_group(self):
        with tempfile.TemporaryDirectory() as d:
            root = Path(d)
            go = root / "go"
            go.write_text(FAKE_GO.replace("__PYTHON__", sys.executable))
            go.chmod(0o700)
            attempts = root / "attempts"
            pidfile = root / "attempts.pid"
            env = dict(os.environ, PATH=str(root)+os.pathsep+os.environ["PATH"],
                       ATTEMPTS=str(attempts), FAKE_MODE="signal")
            proc = subprocess.Popen([sys.executable, str(SCRIPT), "go", "--module", d,
                                     "--index", "0", "--count", "1"], env=env,
                                    stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
            pid = None
            try:
                limit = time.monotonic() + 4
                while not pidfile.exists() and time.monotonic() < limit and proc.poll() is None:
                    time.sleep(0.02)
                self.assertTrue(pidfile.exists(), "fixture did not start")
                pid = int(pidfile.read_text())
                proc.terminate()
                proc.communicate(timeout=2)
                self.assertNotEqual(proc.returncode, 0)
            finally:
                if pid is not None:
                    try:
                        os.killpg(pid, signal.SIGKILL)
                    except ProcessLookupError:
                        pass
                if proc.poll() is None:
                    proc.kill()
                proc.communicate(timeout=2)
    def test_deadline_prints_active_name_and_pending_diagnostics(self):
        r, count = self.run_fixture("hang", "--deadline-seconds", "1")
        self.assertNotEqual(r.returncode, 0)
        self.assertEqual(count, 1, r.stdout+r.stderr)
        self.assertIn("deadline", (r.stdout+r.stderr).lower())
        self.assertIn("fixture/ok TestVisible", r.stdout)
        self.assertIn("pending fixture diagnostics", r.stdout)

if __name__ == "__main__":
    unittest.main()
