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
        manager.cmd_autoupdate(SimpleNamespace(action="status"), manager.Layout(), SimpleNamespace(run=run))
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
