"""Reject the real release manager's first stop if there is no live prepared successor.

An isolated runner models systemd's read-only service/socket observations and
places a guard at the first retirement effect. It never invokes systemctl.
The previous Node, candidate, authenticated handoff, release receipt and
filesystem transitions are all real and private to this process.
"""
from pathlib import Path
import json
import shutil
import socket
import sys
import tempfile
from types import SimpleNamespace
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parents[3] / "scripts"))
import gptadmin_node_manage as manager
from planned_replacement_startup import prepare, stop, verify_public_mcp, wait_version

TOKEN = "fixture-only-ctl"


class ManagedSlotNotPrepared(AssertionError):
    pass


class ManagedCutoverBoundaryObserved(Exception):
    pass


class IsolatedServiceRunner:
    def __init__(self, process, prepared, layout):
        self.old = process
        self.prepared = prepared
        self.layout = layout
        self.stop_requested = False

    def run(self, argv, timeout=None):
        assert argv[0] == "systemctl", argv
        action = argv[1]
        output = ""
        if action == "is-active":
            assert self.old.poll() is None
            output = "active\n"
        elif action == "show":
            if "Listen" in argv:
                output = "127.0.0.1:9001 (Stream)\n"
            else:
                output = f"MainPID={self.old.pid}\nActiveState=active\n"
        elif action == "daemon-reload":
            pass
        elif action == "stop":
            assert argv[2] == manager.PRIMARY_SERVICE
            self.stop_requested = True
            assert self.old.poll() is None
            receipt = json.loads(self.layout.release_receipt("primary").read_text())
            assert receipt["handoff"]["ready"] is True
            assert receipt["handoff"]["socket_inherited"] is True
            assert self.prepared, "real candidate did not even reach canary launch"
            expected = (self.layout.current_link() / "bin/gptadmin-node").resolve(strict=True)
            def same_running_candidate(proc):
                try:
                    return proc.poll() is None and Path(f"/proc/{proc.pid}/exe").resolve(strict=True) == expected
                except FileNotFoundError:
                    return False
            if not any(standby and same_running_candidate(proc) for proc, standby in self.prepared):
                raise ManagedSlotNotPrepared(
                    f"managed systemctl stop precedes a live prepared A-prime; "
                    f"old_alive=true authenticated_handoff=ready "
                    f"candidate_exit_codes={[proc.poll() for proc, _ in self.prepared]} "
                    f"receipt_phase={receipt['phase']}")
            raise ManagedCutoverBoundaryObserved
        else:
            raise AssertionError(f"unmodeled systemd action: {action}")
        return SimpleNamespace(returncode=0, stdout=output, stderr="")


def package(path, binary, revision, version):
    (path / "bin").mkdir(parents=True)
    target = path / "bin/gptadmin-node"
    shutil.copy2(binary, target)
    metadata = dict(schema=manager.PACKAGE_SCHEMA, platform="linux", arch="amd64",
                    git_commit=revision, build_version=version, source_dirty=False, files={})
    (path / "manifest.json").write_text(json.dumps(metadata))
    return target, metadata


def exercise(previous, candidate, previous_revision, candidate_revision):
    with tempfile.TemporaryDirectory(prefix="managed-handoff-") as work:
        root = Path(work)
        layout = manager.Layout(opt_root=root / "opt", state_root=root / "state",
                                config_root=root / "config",
                                unit_path=root / "units/gptadmin-node@.service")
        old_slot = layout.versions_root() / f"{previous_revision}-1"
        staging = layout.versions_root() / ".staging-prepared-fixture"
        old_file, _ = package(old_slot, previous, previous_revision, 1250)
        _, manifest = package(staging, candidate, candidate_revision, 1251)
        manager.switch_current(layout, old_slot)
        with socket.create_server(("127.0.0.1", 0), backlog=16) as listener:
            port = listener.getsockname()[1]
            old = prepare(str(old_file), root, listener, GPTADMIN_NODE_STANDBY="",
                          GPTADMIN_AUTH_MODE="writer")
        try:
            origin = f"http://127.0.0.1:{port}"
            assert wait_version(origin)["git_commit"] == previous_revision
            verify_public_mcp(origin)
            env = {"GPTADMIN_HUB_HOST": "127.0.0.1", "GPTADMIN_HUB_PORT": str(port)}
            seen = []
            runner = IsolatedServiceRunner(old, seen, layout)
            original_popen = manager.subprocess.Popen

            def observe_popen(argv, *args, **kwargs):
                proc = original_popen(argv, *args, **kwargs)
                if Path(argv[0]).name == "gptadmin-node":
                    seen.append((proc, (kwargs.get("env") or {}).get("GPTADMIN_NODE_STANDBY") == "1"))
                return proc

            # Capture PID observation only; the updater still runs the actual canary.
            with patch.object(manager.subprocess, "Popen", side_effect=observe_popen):
                try:
                    manager.update_primary_socket_controller(
                        layout, runner, staging=staging, manifest=manifest, env=env,
                        token=TOKEN, expected_revision=previous_revision)
                except ManagedCutoverBoundaryObserved:
                    assert runner.stop_requested
                    print("PASS next managed retirement has a live planned successor; stop was not executed")
                    return
            raise AssertionError("release returned before reaching the guarded retirement boundary")
        finally:
            stop(old)


if __name__ == "__main__":
    exercise(*sys.argv[1:])
