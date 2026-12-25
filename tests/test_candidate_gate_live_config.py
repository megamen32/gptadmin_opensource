"""The update gate copies the configuration of a node that is still working."""
import importlib.util
import shutil
from pathlib import Path

import pytest

ROOT = Path(__file__).resolve().parents[1]


@pytest.fixture(scope="module")
def cli():
    spec = importlib.util.spec_from_file_location("gptadmin_cli_live_config", ROOT / "cli.py")
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def _source(tmp_path):
    source = tmp_path / "config"
    (source / "outbox").mkdir(parents=True)
    (source / "gptadmin.env").write_text("A=1\n")
    (source / "outbox" / ".outbox-1").write_text("temporary")
    (source / "outbox" / "kept.json").write_text("{}")

    def node_removes_temporary_file(directory, names):
        # Runs after the listing and before the copy, like a busy node.
        for name in names:
            if name.startswith(".outbox-"):
                (Path(directory) / name).unlink()
        return []

    return source, node_removes_temporary_file


def test_plain_copy_fails_when_a_file_disappears(tmp_path):
    source, busy = _source(tmp_path)
    with pytest.raises(shutil.Error):
        shutil.copytree(source, tmp_path / "copy", ignore=busy)


def test_live_copy_skips_a_file_that_disappeared(cli, tmp_path):
    source, busy = _source(tmp_path)
    cli._copy_live_config(source, tmp_path / "copy", busy)
    copied = {path.relative_to(tmp_path / "copy").as_posix() for path in (tmp_path / "copy").rglob("*") if path.is_file()}
    assert copied == {"gptadmin.env", "outbox/kept.json"}


def test_live_copy_still_reports_a_real_failure(cli, tmp_path):
    source, _ = _source(tmp_path)
    (source / "broken").symlink_to(tmp_path / "absent")
    with pytest.raises(shutil.Error):
        cli._copy_live_config(source, tmp_path / "copy", None)
