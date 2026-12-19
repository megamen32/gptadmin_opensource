"""Runtime acceptance must not treat a skipped Go fixture as a pass."""
from tools import check_worker_native_results as worker

PACKAGE = worker.PACKAGE
CASE = "TestNativePackagedShellMCPWorker"


def event(action, test=None):
    item = {"Action": action, "Package": PACKAGE}
    if test is not None:
        item["Test"] = test
    return item


def collected(*actions):
    return [event("start"), event("run", CASE), *actions, event("pass")]


def test_requires_a_real_pass_for_each_requested_case():
    assert worker.check_events(collected(event("pass", CASE)), (CASE,)) == []
    assert worker.check_events(collected(event("skip", CASE)), (CASE,))
    assert worker.check_events(collected(), (CASE,))
    assert worker.check_events([event("start"), event("pass")], (CASE,))


def test_child_skip_and_duplicate_attempt_cannot_be_hidden_by_parent_pass():
    assert worker.check_events(collected(event("skip", CASE + "/rollback"), event("pass", CASE)), (CASE,))
    assert worker.check_events(collected(event("run", CASE), event("pass", CASE)), (CASE,))


def test_failed_or_absent_package_cannot_pass():
    assert worker.check_events([event("run", CASE), event("pass", CASE)], (CASE,))
    assert worker.check_events(collected(event("pass", CASE)) + [event("fail")], (CASE,))
