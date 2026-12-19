"""Disposable user-systemd test adapter; uses the packaged Node lifecycle primitives."""
from pathlib import Path

from gptadmin_node_manage import ManagedPreparedProcess


class SupervisedFixtureNode(ManagedPreparedProcess):
    @classmethod
    def launch(cls, binary, env, *, timeout=10):
        path = Path(env["HOME"]) / "supervised-fixture.env"
        # Test-only fixed values: production consumes its existing private files.
        assert all("\n" not in v and '"' not in v for v in env.values())
        path.write_text("".join(f'{name}="{value}"\n' for name, value in env.items()))
        path.chmod(0o600)
        return super().launch(binary, [path], timeout=timeout, user_scope=True,
                              extra_properties=["RuntimeMaxSec=55", "TimeoutStopSec=3"])
