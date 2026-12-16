"""Release ledger rows must have a key, an allowed status, evidence and a version: CLI."""
import sys
from pathlib import Path

import pytest

SCRIPT = Path(__file__).resolve().parents[1] / "scripts/check_release_ledger.py"

HEADER = "| Ключ | Статус | Доказательство | Следующий шаг |\n|---|---|---|---|\n"


def run_ledger(tmp_path, text, now="2026-12-16 10:00"):
    ledger = tmp_path / "release-1249.md"
    ledger.write_text(text, encoding="utf-8")
    return run_now(ledger, now)


def run_now(ledger, now="2026-12-16 10:00"):
    return subprocess_run([sys.executable, str(SCRIPT), "--ledger", str(ledger), "--now", now])


def subprocess_run(argv):
    import subprocess
    return subprocess.run(argv, capture_output=True, text=True, timeout=30)


VALID = (
    HEADER
    + "| oauth-owner-role | VERIFIED | run 1234567890 on 1.2.4.8 | → merged |\n"
    + "| pr-entry | PR | PR 321 merged main | см. pr-entry |\n"
    + "| ledger-fresh | RUNNING | run 987654321, 12-16 09:30 UTC | |\n"
)


def test_valid_ledger_passes(tmp_path):
    run = run_ledger(tmp_path, VALID)
    assert run.returncode == 0, run.stderr
    assert run.stderr == ""


@pytest.mark.parametrize("row, fragment", [
    ("| Bad_Key | VERIFIED | run 1234567890 | |", "Bad_Key:"),
    ("| | VERIFIED | run 1234567890 | |", "empty key"),
    ("| same-key | VERIFIED | run 1234567890 | |\n"
     "| same-key | TODO | | |", "duplicate key"),
])
def test_e1_bad_keys_fail(tmp_path, row, fragment):
    run = run_ledger(tmp_path, HEADER + row)
    assert run.returncode == 1
    assert fragment in run.stderr


def test_e2_status_outside_allowed_list(tmp_path):
    run = run_ledger(tmp_path, HEADER + "| status-bad | DONE | run 1234567890 | |")
    assert run.returncode == 1
    assert "status-bad:" in run.stderr


def test_e3_evidence_without_content(tmp_path):
    run = run_ledger(tmp_path, HEADER + "| no-evidence | VERIFIED | — | next |\n")
    assert run.returncode == 1
    assert "no-evidence:" in run.stderr


def test_e4_evidence_without_any_version(tmp_path):
    run = run_ledger(tmp_path, HEADER + "| no-version | VERIFIED | looks done | next |\n")
    assert run.returncode == 1
    assert "no-version:" in run.stderr


def test_e5_reference_to_missing_key(tmp_path):
    ledger = HEADER + "| real-key | VERIFIED | run 1234567890 | |\n" \
        + "| ghost-ref | TODO | | см. ghost-key |\n"
    run = run_ledger(tmp_path, ledger)
    assert run.returncode == 1
    assert "ghost-ref:" in run.stderr
    assert "ghost-key" in run.stderr


def test_wildcard_reference_matching_a_key_passes(tmp_path):
    ledger = HEADER + "| tg-commentator | TODO | run 1234567891 | см. tg-harvest-* |\n" \
        + "| tg-harvest-avatar | VERIFIED | run 1234567890 | |\n"
    run = run_ledger(tmp_path, ledger)
    assert run.returncode == 0, run.stderr
    assert run.stderr == ""


def test_wildcard_reference_matching_nothing_fails(tmp_path):
    ledger = HEADER + "| alone-key | TODO | | см. no-such-* |\n"
    run = run_ledger(tmp_path, ledger)
    assert run.returncode == 1
    assert "alone-key:" in run.stderr


def test_hyphenated_token_in_evidence_without_marks_is_ignored(tmp_path):
    ledger = HEADER + "| ev-token | VERIFIED | fixed in ci-public-main run 1234567890 | |\n"
    run = run_ledger(tmp_path, ledger)
    assert run.returncode == 0, run.stderr
    assert run.stderr == ""
@pytest.mark.parametrize("evidence", [
    "run 1234567890 `gptadmin-node` and `wip/primary-leftovers-20261216`",
    "run 1234567890 — node-44",
])
def test_implicit_evidence_is_not_a_reference(tmp_path, evidence):
    run = run_ledger(tmp_path, HEADER + f"| test-key | VERIFIED | {evidence} | |\n")
    assert run.returncode == 0, run.stderr

@pytest.mark.parametrize("step", ["ci-nope: read the run", "см. ci-nope"])
def test_explicit_missing_reference_fails(tmp_path, step):
    run = run_ledger(tmp_path, HEADER + f"| test-key | VERIFIED | run 1234567890 | {step} |\n")
    assert run.returncode == 1
    assert "refers to missing key ci-nope" in run.stderr

def test_explicit_existing_reference_passes(tmp_path):
    run = run_ledger(tmp_path, HEADER + "| ci-public-main | VERIFIED | run 1234567890 | |\n"
                     "| test-key | VERIFIED | run 1234567890 см. ci-public-main | |\n")
    assert run.returncode == 0, run.stderr

def test_first_word_without_colon_is_not_reference(tmp_path):
    run = run_ledger(tmp_path, HEADER + "| test-key | VERIFIED | run 1234567890 | ci-nope read the run |\n")
    assert run.returncode == 0, run.stderr


@pytest.mark.parametrize("evidence, warned", [
    ("run 987654321, 12-15 09:00 UTC", True),
    ("run 987654321, 12-15 11:00 UTC", False),
    ("run 987654321", True),
])
def test_running_row_age_is_only_a_warning(tmp_path, evidence, warned):
    run = run_ledger(tmp_path, HEADER + f"| stale-key | RUNNING | {evidence} | |\n")
    assert run.returncode == 0, run.stderr
    assert ("warning: stale-key:" in run.stderr) is warned
@pytest.mark.parametrize("now, warned", [
    ("2026-12-16 11:00", False),
    ("2026-12-17 12:00", True),
])
def test_running_version_and_timestamp_in_status(tmp_path, now, warned):
    row = "| status-data | RUNNING worker 12-16 10:00 UTC (версия: 1247) | work ongoing | |\n"
    run = run_ledger(tmp_path, HEADER + row, now=now)
    assert run.returncode == 0, run.stderr
    assert ("RUNNING for more than a day" in run.stderr) is warned
    assert ("warning:" in run.stderr) is warned


@pytest.mark.parametrize("row", [
    "| quorum-admission-gate | RUNNING | gate on 1.2.4.8, hosts (node-44) и (failover-null) | |",
    "| ledger-check-ci | RUNNING | см. RED→GREEN) и вызов в pre-push hook для существующих release-веток; run 1234567890 | |",
    "| adr-declaration | VERIFIED | run 1234567891 | `check-decision-records.py` |",
    "| primary-checkout-sync | VERIFIED | run 1234567892 | см. `wip/primary-leftovers-20261216` и журнал: force-push и удалений не было |",
])
def test_words_in_parentheses_and_code_spans_are_not_references(tmp_path, row):
    run = run_ledger(tmp_path, HEADER + row + "\n")
    assert run.returncode == 0, run.stderr
    assert "refers to missing key" not in run.stderr


def test_escaped_pipe_keeps_four_cells(tmp_path):
    ledger = HEADER + "| esc-pipe | VERIFIED | a \\| b run 1234567890 | plain |\n"
    run = run_ledger(tmp_path, ledger)
    assert run.returncode == 0, run.stderr
    assert run.stderr == ""


def test_missing_ledger_file(tmp_path):
    run = run_now(tmp_path / "absent.md")
    assert run.returncode == 2
    assert "absent.md" in run.stderr


def test_arrow_in_prose_is_not_a_reference(tmp_path):
    # "→" is prose ("then …"), not a pointer to a ledger key; only "см. ", "see " and "key:" are.
    ledger = HEADER + "| rollout | RUNNING ses_x 12-16 19:00 UTC — rollout → node-44 | run 1234567890 | затем node-100 |\n"
    run = run_ledger(tmp_path, ledger)
    assert run.returncode == 0, run.stderr
