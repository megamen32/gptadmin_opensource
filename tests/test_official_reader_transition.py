"""The stock upgrade probe must report a lost first attempt at the failing phase."""
from concurrent.futures import Future
from importlib import import_module
from pathlib import Path
from urllib.error import HTTPError

import pytest


@pytest.fixture
def check_receipts(monkeypatch):
    root = Path(__file__).resolve().parents[1]
    monkeypatch.syspath_prepend(str(root / "scripts"))
    monkeypatch.syspath_prepend(str(root / "tests/e2e/node"))
    return import_module("official_combined_bridge_probe").assert_receipts_still_held


def test_receipts_can_still_be_pending_during_reader_exit(check_receipts):
    assert check_receipts([Future(), Future(), Future()], "old reader exited") is None


def test_reader_exit_reports_original_expiry_without_logging_payload(check_receipts):
    first, second, third = Future(), Future(), Future()
    first.set_exception(HTTPError("private-fixture-url", 503, "private-fixture-body", None, None))
    third.set_exception(TimeoutError("private-fixture-timeout"))
    with pytest.raises(AssertionError, match=r"old reader exited: first attempts ended while held") as err:
        check_receipts([first, second, third], "old reader exited")
    message = str(err.value)
    assert "0:HTTP_503" in message and "2:TimeoutError" in message
    assert "private-fixture" not in message


def test_held_probe_rejects_early_success_or_cancellation(check_receipts):
    success, cancelled = Future(), Future()
    success.set_result("private-fixture-result")
    assert cancelled.cancel()
    with pytest.raises(AssertionError, match="0:completed, 1:cancelled") as err:
        check_receipts([success, cancelled], "fresh reads waiting")
    assert "private-fixture" not in str(err.value)
