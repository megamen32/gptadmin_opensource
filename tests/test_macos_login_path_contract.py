"""Contract: a managed user install is discoverable in a login shell."""
import shutil
import stat
import subprocess
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

import cli


@unittest.skipUnless(shutil.which('zsh'), 'requires zsh executable')
class MacosLoginPathContract(unittest.TestCase):
    def install_and_read(self, home, profile):
        commands = home / '.local' / 'bin'
        runtime = home / 'runtime'
        runtime.mkdir()
        source = home / 'payload'
        source.write_text('#!/bin/sh\necho packaged-bezhook\n')
        source.chmod(0o755)
        with patch.multiple(cli, IS_MACOS=True, IS_USER_INSTALL=True, USER_HOME=home,
                            CLI_PATH=commands / 'gptadmin', BIN_DIR=runtime), \
             patch.object(cli, '_binary_looks_native', return_value=True), \
             patch.object(cli, '_macos_unquarantine_and_codesign'), \
             patch.object(cli, 'have', return_value=False):
            cli._install_bezhook(source)
            first = (home / '.zprofile').read_bytes()
            cli._install_bezhook(source)
            self.assertEqual((home / '.zprofile').read_bytes(), first)
        proc = subprocess.run(
            [shutil.which('zsh'), '-lc', 'command -v bezhook && bezhook'],
            env={'HOME': str(home), 'PATH': '/usr/bin:/bin', 'USER': 'tester'},
            capture_output=True, text=True, timeout=10)
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertEqual(proc.stdout.splitlines(), [str(commands / 'bezhook'), 'packaged-bezhook'])
        self.assertTrue(first.startswith(profile))
        self.assertEqual(stat.S_IMODE((home / '.zprofile').stat().st_mode), 0o640)

    def test_existing_comment_is_not_a_path_setting(self):
        with tempfile.TemporaryDirectory() as tmp:
            home = Path(tmp) / "User's Home"
            home.mkdir()
            profile = b'# For tools see $HOME/.local/bin\n'
            (home / '.zprofile').write_bytes(profile)
            (home / '.zprofile').chmod(0o640)
            self.install_and_read(home, profile)

    def test_existing_bin_path_does_not_duplicate_path_at_login(self):
        with tempfile.TemporaryDirectory() as tmp:
            home = Path(tmp)
            commands = home / '.local' / 'bin'
            commands.mkdir(parents=True)
            profile = b'export PATH="$HOME/.local/bin:$PATH"\n'
            (home / '.zprofile').write_bytes(profile)
            (home / '.zprofile').chmod(0o640)
            self.install_and_read(home, profile)
            result = subprocess.run(
                [shutil.which('zsh'), '-lc', 'print -rl -- $path'],
                env={'HOME': str(home), 'PATH': '/usr/bin:/bin', 'USER': 'tester'},
                capture_output=True, text=True, timeout=10, check=True)
            self.assertEqual(result.stdout.splitlines().count(str(commands)), 1)

    def test_symlinked_profile_is_not_modified(self):
        with tempfile.TemporaryDirectory() as tmp:
            home = Path(tmp)
            private = home / 'managed-profile'
            private.write_bytes(b'# managed outside the installer\n')
            (home / '.zprofile').symlink_to(private)
            with patch.multiple(cli, IS_MACOS=True, IS_USER_INSTALL=True, USER_HOME=home):
                cli._ensure_macos_login_path(home / '.local' / 'bin')
            self.assertEqual(private.read_bytes(), b'# managed outside the installer\n')
