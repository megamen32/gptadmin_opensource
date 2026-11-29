import importlib.util
import io
import os
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import patch
from contextlib import redirect_stdout

ROOT = Path(__file__).resolve().parents[1]
spec = importlib.util.spec_from_file_location("macos_signing_ci", ROOT / "tools/macos_signing_ci.py")
signing = importlib.util.module_from_spec(spec)
spec.loader.exec_module(signing)

class MacSigningCIBoundaries(unittest.TestCase):
    def test_absent_credentials_marks_candidate_without_running_security(self):
        with tempfile.TemporaryDirectory() as directory:
            output = Path(directory) / "output"
            with patch.dict(os.environ, {"GITHUB_OUTPUT": str(output), "RUNNER_TEMP": directory}, clear=True):
                with patch.object(signing, "run", side_effect=AssertionError("No keychain command expected")):
                    with redirect_stdout(io.StringIO()):
                        signing.prepare()
            self.assertEqual(output.read_text(), "ready=false\n")
            self.assertEqual({p.name for p in Path(directory).iterdir()}, {"output"})

    def test_partial_credentials_fail_before_files_or_keychain_commands(self):
        marker = "private-value-must-not-be-logged"
        with tempfile.TemporaryDirectory() as directory:
            with patch.dict(os.environ, {"RUNNER_TEMP": directory, "MACOS_CERTIFICATE_P12_BASE64": marker}, clear=True):
                with patch.object(signing, "run", side_effect=AssertionError("No keychain command expected")):
                    with self.assertRaises(ValueError) as error:
                        signing.prepare()
            self.assertIn("Incomplete Apple signing configuration", str(error.exception))
            self.assertNotIn(marker, str(error.exception))
            self.assertEqual(list(Path(directory).iterdir()), [])

    def test_cleanup_rejects_a_directory_outside_this_job(self):
        with tempfile.TemporaryDirectory() as root, tempfile.TemporaryDirectory() as outside:
            marker = Path(outside) / "keep"
            marker.write_text("unchanged")
            with patch.dict(os.environ, {"RUNNER_TEMP": root}, clear=True):
                with self.assertRaises(ValueError):
                    signing.cleanup(Path(outside))
            self.assertEqual(marker.read_text(), "unchanged")

    def test_failed_command_does_not_expose_credential_arguments(self):
        secret = "private-argument-never-logged"
        result = subprocess.CompletedProcess(["tool"], 1, b"", secret.encode())
        with patch.object(subprocess, "run", return_value=result):
            with self.assertRaises(RuntimeError) as error:
                signing.run("Credential preparation", ["tool", "--password", secret])
        self.assertNotIn(secret, str(error.exception))
        self.assertIn("Credential preparation failed", str(error.exception))

if __name__ == "__main__":
    unittest.main()
