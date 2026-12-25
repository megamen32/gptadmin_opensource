"""Public status output with captured native quorum service receipts."""
from contextlib import redirect_stdout
import io
import json
from pathlib import Path
import sys
from types import SimpleNamespace
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "scripts"))
import gptadmin_node_manage as manager


def observed_status(tmp_path, service_line, *, journal_rc=0):
    config = tmp_path / "autoupdate.json"
    config.write_text(json.dumps({"enabled": True, "names": ["node-test"]}))
    expected_query = [
        "journalctl", "--boot", "--no-pager", "--lines=1", "--output=json",
        "--output-fields=MESSAGE,_SYSTEMD_UNIT,_SYSTEMD_INVOCATION_ID",
        "_SYSTEMD_UNIT=" + manager.AUTOUPDATE_SERVICE,
    ]
    calls = []

    def run(argv, timeout):
        calls.append(argv)
        if argv in (["systemctl", "is-active", manager.AUTOUPDATE_TIMER],
                    ["systemctl", "is-enabled", manager.AUTOUPDATE_TIMER]):
            return SimpleNamespace(returncode=0, stdout="")
        assert argv == expected_query and timeout == 5
        return SimpleNamespace(returncode=journal_rc, stdout=service_line)

    out = io.StringIO()
    with patch.object(manager, "require_root"), patch.object(manager, "AUTOUPDATE_CONFIG", config), redirect_stdout(out):
        manager.cmd_autoupdate(SimpleNamespace(action="status"), manager.Layout(state_root=tmp_path/'state'), SimpleNamespace(run=run))
    return json.loads(out.getvalue()), calls


def entry(message, **change):
    return json.dumps({
        "_SYSTEMD_UNIT": manager.AUTOUPDATE_SERVICE,
        "_SYSTEMD_INVOCATION_ID": "94" * 16,
        "MESSAGE": json.dumps(message),
        **change,
    }) + "\n"


def test_unit_exit_zero_can_still_mean_admission_deferred(tmp_path):
    report, calls = observed_status(tmp_path, entry({"admitted": False, "deferred": "protected_recovery_hold"}))
    assert report["enabled"] and report["timer_active"] and report["timer_enabled"]
    assert report["last_observed_admission"] == {"admitted": False, "deferred": "protected_recovery_hold"}
    assert len(calls) == 3 and not {"installed", "updated"} & report.keys()


def test_retry_disposition_reports_durable_attempt_and_time(tmp_path):
    state = tmp_path / "state" / "autoupdate"
    state.mkdir(parents=True, mode=0o700)
    receipt = {'schema':1,'source':'a'*40,'reason':'verified_deadline_rollback',
               'attempt':2,'last_attempt_at':1000,'next_retry_at':2200}
    p=state/'retry.json'
    p.write_text(json.dumps(receipt))
    p.chmod(0o600)
    report, _ = observed_status(tmp_path, "")
    assert report['retry_status'] == {'source':'a'*40,'reason':'verified_deadline_rollback',
                                      'attempt':2,'last_attempt_at':1000,'next_retry_at':2200}
    assert not {'installed','updated'} & report.keys()


def test_status_preserves_protected_hold_without_exposing_raw_record(tmp_path):
    state = tmp_path / "state" / "autoupdate"
    state.mkdir(parents=True, mode=0o700)
    path=state/'hold.json'
    path.write_text(json.dumps({'reason':'manager_update_failed_review_required',
                                 'source':'a'*40, 'private_field':'synthetic-secret'}))
    path.chmod(0o600)
    original=path.read_bytes()
    report, _ = observed_status(tmp_path, "")
    assert report['protected_hold'] == {'reason':'manager_update_failed_review_required','protected':True}
    assert 'synthetic-secret' not in json.dumps(report)
    assert path.read_bytes()==original

def test_admission_reports_exact_blocking_voter(tmp_path):
    report, _ = observed_status(tmp_path, entry({"admitted": False, "deferred": "protected_recovery_hold",
        "blocking_voters": [{"node":"100","manager_hold":True,"legacy_hold":False}]}))
    assert report["last_observed_admission"]["blocking_voters"] == [
        {"node":"100","manager_hold":True,"legacy_hold":False}]
    assert not {"installed","updated"} & report.keys()

def test_no_admission_receipt_is_not_installation_evidence(tmp_path):
    cases = (
        (entry({"verified": True, "native_rc": 0, "builds": {"44": 1250, "100": 1250}}), 0),
        (entry({"admitted": False, "deferred": "unrecognized"}), 0),
        (entry({"admitted": False, "deferred": "protected_recovery_hold"}, _SYSTEMD_UNIT="somewhere.service"), 0),
        (entry({"admitted": False, "deferred": "protected_recovery_hold"}, _SYSTEMD_INVOCATION_ID=""), 0),
        ("", 1),
    )
    for output, rc in cases:
        report, _ = observed_status(tmp_path, output, journal_rc=rc)
        assert report["last_observed_admission"] is None
