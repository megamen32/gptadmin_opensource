"""Lifecycle cleanup for the updater; all external effects are replaced."""
import importlib.util
from pathlib import Path
import sys
from types import SimpleNamespace

import pytest

ROOT = Path(__file__).resolve().parents[1]
SPEC = importlib.util.spec_from_file_location("cli_update_cleanup_test", ROOT / "cli.py")
CLI = importlib.util.module_from_spec(SPEC)
sys.modules[SPEC.name] = CLI
SPEC.loader.exec_module(CLI)


@pytest.mark.parametrize("primary,release,expected,cleaned", [
    (None, None, None, True),
    (RuntimeError("primary"), None, RuntimeError("primary"), True),
    (RuntimeError("primary"), SystemExit(1), RuntimeError("primary"), False),
    (None, SystemExit(1), SystemExit(1), False),
    (RuntimeError("primary"), RuntimeError("release"), RuntimeError("release"), False),
])
def test_transactional_update_cleanup(monkeypatch, primary, release, expected, cleaned):
    snapshot = SimpleNamespace(server_env=None, replacing=False, runtime_stopped=False,
                               cleaned=False)

    def cleanup():
        snapshot.cleaned = True

    def release_fences():
        if release is not None:
            raise release

    def operation(_):
        if primary is not None:
            raise primary
        return "ok"

    snapshot.cleanup = cleanup
    monkeypatch.setattr(CLI, "need_root", lambda: None)
    monkeypatch.setattr(CLI, "_reject_legacy_update_for_unified_node", lambda: None)
    monkeypatch.setattr(CLI, "_UpdateRuntimeSnapshot", lambda _: snapshot)
    monkeypatch.setattr(CLI, "_update_runtime_paths", lambda: [])
    monkeypatch.setattr(CLI, "release_update_fences", release_fences)
    monkeypatch.setattr(CLI, "_active_update_snapshot", None)

    wrapped = CLI._transactional_update(operation)
    if expected is None:
        assert wrapped(SimpleNamespace()) == "ok"
    else:
        with pytest.raises(type(expected)) as error:
            wrapped(SimpleNamespace())
        assert str(error.value) == str(expected)
    assert CLI._active_update_snapshot is None
    assert snapshot.cleaned is cleaned

