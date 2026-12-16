"""Black-box contract for the two Public Product CI tiers.

Pushes to a release/<VERSION> integration branch run only the fast tier;
main, tags, pull requests and manual runs always run the full tier.
"""
import json
import os
import subprocess
from pathlib import Path

import yaml

ROOT = Path(__file__).resolve().parents[1]
OVERLAY = ROOT / ".gitpublic/public/.github/workflows"
WORKFLOWS = OVERLAY if OVERLAY.is_dir() else ROOT / ".github/workflows"
PUBLIC_CI = WORKFLOWS / "public-ci.yml"
FAST_EXPR = "(github.event_name == 'push' && startsWith(github.ref, 'refs/heads/release/'))"
FAST_JOBS = {"new-source-size", "go-unit-tests-linux", "public-python"}


def _ci():
    return yaml.safe_load(PUBLIC_CI.read_text())


def _gate(results, full_tier):
    step = next(step for step in _ci()["jobs"]["ci-gate"]["steps"]
                if step.get("name") == "Require every public product gate of the selected tier")
    env = {"PATH": os.environ.get("PATH", "/usr/bin:/bin"), "FULL_TIER": full_tier,
           "RESULTS": json.dumps({name: {"result": result} for name, result in results.items()})}
    return subprocess.run(["bash", "-c", step["run"]], env=env, capture_output=True, timeout=30).returncode == 0


def _all(result):
    return dict.fromkeys(set(_ci()["jobs"]["ci-gate"]["needs"]), result)


def test_release_branches_trigger_ci_and_main_stays_full():
    ci = _ci()
    on = ci.get("on", ci.get(True))
    assert on["push"]["branches"] == ["main", "release/**"]
    assert on["pull_request"]["branches"] == ["main"]


def test_every_release_only_job_is_skipped_on_the_fast_tier():
    jobs = _ci()["jobs"]
    roots = {name for name, job in jobs.items() if not job.get("needs")} - FAST_JOBS
    for name in roots:
        assert jobs[name]["if"] == "${{ !" + FAST_EXPR + " }}", name
    for name in FAST_JOBS:
        assert FAST_EXPR not in str(jobs[name].get("if", "")), name


def test_gate_table():
    fast_ok = {**_all("skipped"), **dict.fromkeys(FAST_JOBS, "success")}
    cases = [
        (_all("success"), "true", True),
        (_all("success"), "false", False),                         # fast tier must not run release jobs
        (fast_ok, "false", True),
        (fast_ok, "true", False),                                  # full tier never accepts skips
        ({**fast_ok, "public-python": "failure"}, "false", False),
        ({**fast_ok, "go-unit-tests-linux": "skipped"}, "false", False),
        ({**fast_ok, "node-artifact": "failure"}, "false", False),
        ({**fast_ok, "node-artifact": "cancelled"}, "false", False),
        (_all("success"), "", False),                              # unknown tier fails closed
    ]
    for results, tier, accepted in cases:
        assert _gate(results, tier) is accepted, (tier, results)
