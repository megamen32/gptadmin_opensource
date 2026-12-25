"""Black box: pushes to a real bare repository through the installed hook."""
import subprocess
import sys
from pathlib import Path

import pytest

ROOT = Path(__file__).resolve().parents[1]
GUARD = ROOT / "scripts" / "public_push_guard.py"
FAKE = "ghp_" + "a1B2" * 9


def git(repo, *args, check=True):
    return subprocess.run(["git", "-C", str(repo), "-c", "user.name=QA", "-c", "user.email=qa@example.invalid",
                           *args], text=True, capture_output=True, check=check)


@pytest.fixture
def repo(tmp_path):
    work, remote, rules = tmp_path / "work", tmp_path / "remote.git", tmp_path / "rules"
    git(tmp_path, "init", "-q", "--bare", str(remote))
    git(tmp_path, "init", "-q", "-b", "main", str(work))
    git(work, "remote", "add", "origin", str(remote))
    rules.write_text("# local rules\ninternal-host-77\nregex:10\\.9\\.8\\.[0-9]+\nignore:tests/fixtures/*\n")
    subprocess.run([sys.executable, str(GUARD), "install", "--repo", str(work), "--rules", str(rules)], check=True)
    return work


def put(repo, name, text):
    path = repo / name
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(text)
    git(repo, "add", "-f", ".")
    git(repo, "commit", "-qm", "change")


def push(repo):
    return git(repo, "push", "origin", "main", check=False)


def test_clean_work_is_pushed(repo):
    put(repo, "a.py", "print('ok')\n")
    assert push(repo).returncode == 0
    put(repo, "tests/fixtures/fake.txt", FAKE)
    assert push(repo).returncode == 0


@pytest.mark.parametrize("name, text", [
    ("a.py", f"TOKEN = '{FAKE}'\n"),
    ("key.txt", "-----BEGIN RSA PRIVATE KEY-----\n"),
    ("docs/a.md", "ssh internal-host-77\n"),
    ("docs/a.md", "10.9.8.44\n"),
    ("app/.env", "A=1\n"),
    ("private/ops/a.py", "x\n"),
    (".agents/tasks/a.md", "x\n"),
])
def test_private_content_is_refused_without_printing_it(repo, name, text):
    put(repo, name, text)
    result = push(repo)
    assert result.returncode and name in result.stderr
    assert text.strip() not in result.stderr


def test_secret_removed_by_a_later_commit_is_still_refused(repo):
    put(repo, "a.py", FAKE)
    put(repo, "a.py", "clean\n")
    assert push(repo).returncode


def test_missing_rules_fail_closed(repo, tmp_path):
    put(repo, "a.py", "ok\n")
    (tmp_path / "rules").unlink()
    result = push(repo)
    assert result.returncode and "rules" in result.stderr
