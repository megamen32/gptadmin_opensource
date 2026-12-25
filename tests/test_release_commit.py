"""Black box: real repositories, the CLI and the rules that installed nodes apply."""
import re
import subprocess
import sys
from pathlib import Path

import pytest

ROOT = Path(__file__).resolve().parents[1]
sys.path[:0] = [str(ROOT / "scripts"), str(ROOT / "tools")]


def git(repo, *args):
    return subprocess.check_output(["git", "-C", str(repo), "-c", "user.name=QA",
                                    "-c", "user.email=qa@example.invalid", *args], text=True).strip()


def commit(repo, text, **files):
    for name, value in files.items():
        (repo / name).write_text(value)
    git(repo, "add", ".")
    git(repo, "commit", "-qm", text)
    return git(repo, "rev-parse", "HEAD")


@pytest.fixture
def repo(tmp_path):
    git(tmp_path, "init", "-q", "-b", "main")
    commit(tmp_path, "Release 1276", VERSION="1276\n")
    git(tmp_path, "checkout", "-qb", "release/1277")
    commit(tmp_path, "feat: new\n\nCo-Authored-By: Someone <a@example.invalid>", VERSION="1277\n", code="x")
    return tmp_path


def run(repo, *args):
    return subprocess.run([sys.executable, str(ROOT / "tools/release_commit.py"), "--repo", str(repo),
                           "--main", "main", "--branch", "release/1277", *args],
                          text=True, capture_output=True, env={"PATH": "/usr/bin:/bin", "GIT_AUTHOR_NAME": "QA",
                          "GIT_AUTHOR_EMAIL": "qa@example.invalid", "GIT_COMMITTER_NAME": "QA",
                          "GIT_COMMITTER_EMAIL": "qa@example.invalid"})


def test_release_commit_is_accepted_by_installed_nodes_and_the_publisher(repo):
    import gptadmin_node_autoupdate as updater
    import publish_node_release as publisher
    main, head = git(repo, "rev-parse", "main"), git(repo, "rev-parse", "release/1277")
    result = run(repo)
    assert result.returncode == 0, result.stderr
    sha = re.search(r"^[0-9a-f]{40}$", result.stdout, re.M)[0]
    assert git(repo, "rev-list", "--parents", "-n1", sha).split() == [sha, main, head]
    assert git(repo, "rev-parse", sha + "^{tree}") == git(repo, "rev-parse", "release/1277^{tree}")
    patch = git(repo, "show", "--format=From %H Mon Sep 17 00:00:00 2001%nSubject: %B", "-s", sha)
    assert updater._validate_public_mirror_message(patch.encode(), sha, sha[:12]) == sha
    assert publisher.verify_public_commit_response(sha, sha, {"sha": sha, "message": git(repo, "show", "-s", "--format=%B", sha)}) == sha
    assert git(repo, "rev-parse", "main") == main, "the tool never moves a branch"


def test_ordinary_merge_is_refused_by_installed_nodes(repo):
    import gptadmin_node_autoupdate as updater
    git(repo, "checkout", "-q", "main")
    git(repo, "merge", "-q", "--no-ff", "-m", "Merge pull request #6", "release/1277")
    sha = git(repo, "rev-parse", "HEAD")
    with pytest.raises(ValueError):
        updater._validate_public_mirror_message(f"From {sha} Mon\nSubject: Merge pull request #6\n".encode(), sha, sha[:12])


def test_branch_that_misses_main_is_refused(repo):
    git(repo, "checkout", "-q", "main")
    commit(repo, "hotfix", hotfix="y")
    result = run(repo)
    assert result.returncode and "merge main into release/1277" in result.stderr


def test_version_must_match_the_branch_and_grow(repo):
    git(repo, "checkout", "-q", "release/1277")
    commit(repo, "wrong", VERSION="1276\n")
    result = run(repo)
    assert result.returncode and "VERSION" in result.stderr
