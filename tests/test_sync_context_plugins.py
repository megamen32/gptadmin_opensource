"""The projection CLI must not mutate files for help or invalid arguments."""
from pathlib import Path
import shutil
import subprocess
import sys


def test_help_and_unknown_flags_leave_projection_unchanged(tmp_path):
    root = Path(__file__).resolve().parents[1]
    tool = tmp_path / "tools" / "sync_context_plugins.py"
    tool.parent.mkdir()
    shutil.copyfile(root / "tools/sync_context_plugins.py", tool)
    for name in ("extras/os/macos/approval", "plugins/gptadmin-context/fleet-search"):
        source = tmp_path / name
        (source / "skills/recover-privileges").mkdir(parents=True)
        (source / "plugin.json").write_text("{}")
        (source / "gptadmin-context.json").write_text("{}")
        (source / "skills/recover-privileges/SKILL.md").write_text("canonical skill")
    sentinel = tmp_path / "go-hub/internal/hub/context_plugins/macos/approval/local-work"
    sentinel.parent.mkdir(parents=True)
    sentinel.write_text("must remain")
    for flag, code in (("--help", 0), ("--chek", 2)):
        result = subprocess.run([sys.executable, str(tool), flag], capture_output=True, text=True)
        assert sentinel.is_file() and sentinel.read_text() == "must remain", flag
        assert result.returncode == code, result.stderr
