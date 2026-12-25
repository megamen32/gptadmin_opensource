"""AGENTS.md is loaded into every agent's context: keep it small, link out for details."""

from pathlib import Path

AGENTS_MD_MAX_BYTES = 16 * 1024


def agents_md_within_budget(size: int, limit: int = AGENTS_MD_MAX_BYTES) -> bool:
    return size < limit


def test_budget_decision_table():
    assert agents_md_within_budget(0)
    assert agents_md_within_budget(AGENTS_MD_MAX_BYTES - 1)
    assert not agents_md_within_budget(AGENTS_MD_MAX_BYTES)


def test_agents_md_stays_under_budget():
    size = (Path(__file__).resolve().parents[1] / "AGENTS.md").stat().st_size
    assert agents_md_within_budget(size), f"AGENTS.md is {size} bytes; limit {AGENTS_MD_MAX_BYTES}. Move details to docs/ and link them."
