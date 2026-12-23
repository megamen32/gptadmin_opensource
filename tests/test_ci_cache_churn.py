"""Cache retention policy must never control test or artifact admission."""
from pathlib import Path
import pytest
import yaml

ROOT = Path(__file__).resolve().parents[1]
OVERLAY = ROOT / ".gitpublic/public/.github/workflows"
WORKFLOW = (OVERLAY if OVERLAY.is_dir() else ROOT / ".github/workflows") / "public-ci.yml"
NONMAIN_MANUAL = "!(github.event_name == 'workflow_dispatch' && github.ref != 'refs/heads/main')"

def cache_pair(job, cache_id):
    restore = next(s for s in job["steps"] if s.get("id") == cache_id)
    save = next(s for s in job["steps"] if s.get("uses","").startswith("actions/cache/save@")
                and s["with"]["key"] == "${{ steps." + cache_id + ".outputs.cache-primary-key }}")
    assert restore["uses"].startswith("actions/cache/restore@")
    assert save["uses"].split("@")[1] == restore["uses"].split("@")[1]
    assert save["with"]["path"] == restore["with"]["path"]
    assert save["continue-on-error"] is True
    assert "${{ runner.arch }}" in restore["with"]["key"] and "${{ github.sha }}" in restore["with"]["key"]
    return restore, save

@pytest.mark.parametrize("name",["go-unit-tests","go-unit-tests-linux"])
def test_source_go_cache_saves_only_true_misses_not_prefix_clones(name):
    job=yaml.safe_load(WORKFLOW.read_text())["jobs"][name]
    _, save=cache_pair(job,"go-cache")
    assert save["if"] == "matrix.shard == 0 && steps.go-cache.outputs.cache-matched-key == '' && " + NONMAIN_MANUAL

def test_node_cache_preserves_exact_same_run_linux_acceptance():
    jobs=yaml.safe_load(WORKFLOW.read_text())["jobs"]
    restore,save=cache_pair(jobs["node-artifact"],"node-go-cache")
    assert save["if"] == ("(matrix.platform == 'linux' && matrix.arch == 'amd64' && steps.node-go-cache.outputs.cache-hit != 'true') || ("
                          + NONMAIN_MANUAL + " && steps.node-go-cache.outputs.cache-matched-key == '')")
    assert "node-${{ matrix.platform }}-${{ matrix.arch }}-" in restore["with"]["key"]
    assert jobs["node-runtime-acceptance"]["needs"] == ["node-artifact"]
    assert jobs["node-runtime-acceptance"]["strategy"]["matrix"]["suite"] == ["general","ordered","restart-upgrade"]
    upload=next(s for s in jobs["node-artifact"]["steps"] if s.get("uses","").startswith("actions/upload-artifact@"))
    assert upload["with"]["name"] == "gptadmin-node-${{ matrix.platform }}-${{ matrix.arch }}-${{ github.sha }}-${{ github.run_attempt }}"

def test_python_go_cache_saves_only_true_misses_not_manual_branch():
    jobs=yaml.safe_load(WORKFLOW.read_text())["jobs"]
    job=next(j for j in jobs.values() if j.get("name","").startswith("Public Python and CLI regressions"))
    restore,save=cache_pair(job,"python-go-cache")
    assert save["if"] == "steps.python-go-cache.outputs.cache-matched-key == '' && " + NONMAIN_MANUAL
    assert "python-${{ matrix.shard }}-" in restore["with"]["key"]
    assert job["strategy"]["matrix"]["shard"] == list(range(6))
