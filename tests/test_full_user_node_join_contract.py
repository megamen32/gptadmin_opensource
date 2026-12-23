"""The Full CLI must refuse unsupported per-user Node joins at its public boundary."""

import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest


CLI = Path(__file__).resolve().parents[1] / "cli.py"
USER_JOIN_UNAVAILABLE = (
    "Unified user-mode Full join is not supported; no grant was submitted "
    "and no identity or service was changed."
)


class FullUserNodeJoinContract(unittest.TestCase):
    def invoke(self, home, config_dir, args, stdin=""):
        env = {
            "PATH": os.defpath,
            "HOME": str(home),
            "XDG_CONFIG_HOME": str(home / ".config"),
            "GPTADMIN_INSTALL_MODE": "user",
            "GPTADMIN_CONFIG_DIR": str(config_dir),
            "PYTHONDONTWRITEBYTECODE": "1",
        }
        return subprocess.run(
            [sys.executable, str(CLI), "node", *args],
            input=stdin,
            text=True,
            capture_output=True,
            env=env,
            timeout=8,
            check=False,
        )

    def test_installed_user_node_does_not_dispatch_into_system_layout(self):
        with tempfile.TemporaryDirectory() as root:
            home = Path(root)
            config_dir = home / ".config" / "gptadmin"
            config_dir.mkdir(parents=True)
            original = b"GPTADMIN_INSTALL_ROLE=node\nINSTALL_HUB=true\nHUB_PORT=9271\n"
            (config_dir / "gptadmin.env").write_bytes(original)
            grant = "0" * 64
            result = self.invoke(home, config_dir, [
                "join", "--name", "tdd-user-full-source",
                "--url", "https://127.0.0.1:1",
                "--endpoint", "https://127.0.0.1:2",
                "--join-grant-stdin",
            ], grant + "\n")

            self.assertNotEqual(result.returncode, 0)
            self.assertIn(USER_JOIN_UNAVAILABLE, result.stderr)
            self.assertNotIn("/etc/gptadmin-node", result.stderr)
            self.assertNotIn(grant, result.stdout + result.stderr)
            self.assertEqual(list(config_dir.iterdir()), [config_dir / "gptadmin.env"])
            self.assertEqual((config_dir / "gptadmin.env").read_bytes(), original)

    def test_help_still_exposes_native_owner_grant_arguments(self):
        with tempfile.TemporaryDirectory() as root:
            home = Path(root)
            config_dir = home / ".config" / "gptadmin"
            config_dir.mkdir(parents=True)
            (config_dir / "gptadmin.env").write_text("GPTADMIN_INSTALL_ROLE=node\n")
            result = self.invoke(home, config_dir, ["join", "--help"])
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertIn("--join-grant-stdin", result.stdout)


if __name__ == "__main__":
    unittest.main()
