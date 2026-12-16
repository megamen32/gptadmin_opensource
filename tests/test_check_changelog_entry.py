"""Release-branch PRs must add a CHANGELOG.md entry: table and real git."""
import subprocess
import sys
from pathlib import Path

import pytest

SCRIPT = Path(__file__).resolve().parents[1] / "scripts/check_changelog_entry.py"


@pytest.mark.parametrize("before, after, accepted", [
    ("# Changelog\n## [1.2.4.9] — не выпущен\n## [1024] - 2026-10-17\n- shipped\n", "# Changelog\n## [1.2.4.9] — не выпущен\n- OAuth: owner role shown.\n## [1024] - 2026-10-17\n- shipped\n", True),
    ("# Changelog\n## [1.2.4.9] — не выпущен\n## [1024] - 2026-10-17\n- shipped\n", "# Changelog\n## [Unreleased]\n- Later.\n## [1.2.4.9] — не выпущен\n## [1024] - 2026-10-17\n- shipped\n", True),
    ("# Changelog\n## [1.2.4.9] — не выпущен\n## [1024] - 2026-10-17\n- shipped\n", "# Changelog\n## [1.2.4.9] — не выпущен\n### Исправлено\n## [1024] - 2026-10-17\n- shipped\n", False),
    ("# Changelog\n## [1.2.4.9] — не выпущен\n- old\n## [1024] - 2026-10-17\n- shipped\n", "# Changelog\n## [1.2.4.9] — не выпущен\n- old\n\n---\n## [1024] - 2026-10-17\n- shipped\n", False),
    ("# Changelog\n## [1.2.4.9] — не выпущен\n- old\n## [1024] - 2026-10-17\n- shipped\n", "# Changelog\n## [1.2.4.9] — не выпущен\n## [1024] - 2026-10-17\n- shipped\n", False),
    ("# Changelog\n## [1.2.4.9] — не выпущен\n- old\n## [1024] - 2026-10-17\n- shipped\n", "# Changelog\n## [1.2.4.9] — не выпущен\n- old, clarified\n## [1024] - 2026-10-17\n- shipped\n", True),
    ("# Changelog\n## [1.2.4.9] — не выпущен\n## [1024] - 2026-10-17\n- shipped\n", "# Changelog\n## [1.2.4.9] — не выпущен\n## [1024] - 2026-10-17\n- shipped\n- added to a shipped release\n", False),
    ("# Changelog\n", "# Changelog\n- no section at all\n", False),
    ("# Changelog\n## [1024] - 2026-10-17\n- shipped", "# Changelog\n## [1024] - 2026-10-17\n- shipped, clarified\n## [Unreleased]\n", False),
    (None, None, False),
])
def test_real_git_diff_against_release_base(tmp_path, before, after, accepted):
    def git(*args):
        return subprocess.check_output(["git", "-C", tmp_path, *args], text=True).strip()
    git("init", "-q", "-b", "release/1249")
    git("config", "color.diff", "always")  # user colour settings must not hide entries
    ident = ["-c", "user.name=QA", "-c", "user.email=qa@example.invalid"]
    (tmp_path / "README").write_text("x\n")
    if before is not None:
        (tmp_path / "CHANGELOG.md").write_text(before)
    git("add", ".")
    git(*ident, "commit", "-qm", "base")
    base = git("rev-parse", "HEAD")
    git("checkout", "-q", "-b", "topic")
    (tmp_path / "README").write_text("y\n")
    if after is not None:
        (tmp_path / "CHANGELOG.md").write_text(after)
    git("add", ".")
    git(*ident, "commit", "-qm", "topic")
    head = git("rev-parse", "HEAD")
    run = subprocess.run([sys.executable, SCRIPT, "--base", base, "--head", head],
                         cwd=tmp_path, capture_output=True, text=True, timeout=30)
    assert (run.returncode == 0) is accepted, run.stderr


def test_refuses_non_sha_revisions(tmp_path):
    run = subprocess.run([sys.executable, SCRIPT, "--base", "HEAD~1", "--head", "a" * 40],
                         cwd=tmp_path, capture_output=True, text=True, timeout=30)
    assert run.returncode != 0
