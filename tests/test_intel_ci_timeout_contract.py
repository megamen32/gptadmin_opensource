"""Contract for the bounded Intel runner deadline and complete Go test matrix."""
from pathlib import Path
import yaml


def test_intel_go_shard_keeps_bounded_deadline_and_complete_matrix():
    root = Path(__file__).resolve().parents[1]
    overlay = root / ".gitpublic" / "public" / ".github" / "workflows" / "public-ci.yml"
    published = root / ".github" / "workflows" / "public-ci.yml"
    workflow = yaml.safe_load((overlay if overlay.exists() else published).read_text())
    job = workflow["jobs"]["go-unit-tests"]
    assert job["timeout-minutes"] == 30
    assert job["strategy"]["fail-fast"] is False
    assert job["strategy"]["matrix"]["os"] == ["macos-26-intel"]
    assert job["strategy"]["matrix"]["shard"] == [0, 1, 2, 3]
    assert any("ci_test_shards.py go" in s.get("run", "") for s in job["steps"])


if __name__ == "__main__":
    test_intel_go_shard_keeps_bounded_deadline_and_complete_matrix()
