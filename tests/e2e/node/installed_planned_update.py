"""Invoke the installed node update command dispatch against disposable user units."""
import argparse
from concurrent.futures import ThreadPoolExecutor
from contextlib import ExitStack
import hashlib
import json
from pathlib import Path
import secrets
import shlex
import socket
import subprocess
import sys
import tarfile
import tempfile
from threading import Thread
from types import SimpleNamespace
from unittest.mock import patch

from planned_replacement_controller import (
    Bridge, TOKEN, call, control, listening_socket, rpc_receipt, start_ingress, wait,
)
import gptadmin_node_manage as manager

NAME = "planned-fixture"


class FixtureLayout(manager.Layout):
    def __init__(self, root, unit):
        super().__init__(opt_root=root / "opt", config_root=root / "conf",
                         state_root=root / "state", unit_path=root / "units/node@.service")
        self.fixture_unit = unit

    def unit_instance(self, name):
        assert name == NAME, name
        return self.fixture_unit


def make_candidate(previous, archive, candidate, revision, root):
    d = root / "candidate"
    manifest = manager.verify_and_extract(previous, manager.host_arch(), d)
    data = candidate.read_bytes()
    exe = d / "bin/gptadmin-node"
    exe.write_bytes(data)
    manifest["git_commit"] = revision
    manifest["build_version"] = 1251
    manifest["files"]["bin/gptadmin-node"] = {"size": len(data), "sha256": hashlib.sha256(data).hexdigest()}
    (d / "manifest.json").write_text(json.dumps(manifest))
    with tarfile.open(archive, "w:gz", compresslevel=1) as tar:
        for name in sorted(set(manifest["files"]) | {"manifest.json"}):
            tar.add(d / name, arcname=name, recursive=False)


def reserve_port():
    with socket.create_server(("127.0.0.1", 0)) as bound:
        return bound.getsockname()[1]


def exercise(previous, candidate, candidate_revision, fail):
    with tempfile.TemporaryDirectory(prefix="planned-installed-") as work, ExitStack() as stack:
        root = Path(work)
        unit = f"gptadmin-e2e-old-{secrets.token_hex(8)}.service"
        layout = FixtureLayout(root, unit)
        package = root / "candidate.tar.gz"
        make_candidate(previous, package, candidate, candidate_revision, root)
        with tarfile.open(previous) as tar:
            previous_sha = json.load(tar.extractfile("manifest.json"))["git_commit"]
        previous_slot = layout.versions_root() / (previous_sha + "-1")
        layout.versions_root().mkdir(parents=True, mode=0o755)
        manager.verify_and_extract(previous, manager.host_arch(), previous_slot)
        manager.switch_current(layout, previous_slot)
        old_exe = previous_slot / "bin/gptadmin-node"
        old_port = reserve_port()
        old_upstream = f"127.0.0.1:{old_port}"
        old_origin = "http://" + old_upstream
        env_path = layout.env_file(NAME)
        env_path.parent.mkdir(parents=True)
        env = dict(HOME=str(root), GPTADMIN_ROOT=str(root), GPTADMIN_CONFIG_DIR=str(root / "live"),
                   GPTADMIN_AUTH_MODE="writer", GPTADMIN_HUB_HOST="127.0.0.1",
                   GPTADMIN_HUB_PORT=str(old_port), SHELL_NAME=NAME, CTL_TOKEN=TOKEN,
                   SHELL_TOKEN="fixture-only-shell", GPTADMIN_INSTRUCTION_CONTEXT_REQUIRED="0")
        env_path.write_text("".join(f'{k}="{v}"\n' for k, v in env.items()))
        env_path.chmod(0o600)
        launch_legacy = ["systemd-run", "--user", "--quiet", "--service-type=exec", "--unit=" + unit,
                         "--property=EnvironmentFile=" + str(env_path), str(old_exe)]

        def launch():
            result = subprocess.run(launch_legacy, capture_output=True, text=True, timeout=5)
            if result.returncode:
                raise RuntimeError(result.stderr)
            return result

        stack.callback(subprocess.run, ["systemctl", "--user", "stop", unit], capture_output=True)
        launch()
        legacy = manager.wait_healthy(old_origin, previous_sha, timeout=5)
        assert legacy["git_commit"] == previous_sha
        original_pid = int(subprocess.check_output(
            ["systemctl", "--user", "show", unit, "-p", "MainPID", "--value"], text=True))
        assert not listening_socket(SimpleNamespace(pid=original_pid, poll=lambda: None), None, old_exe
                                    )["inherited_listener"]

        marker = root / "calls"
        result = call(old_origin, "/mcp-relay/call", {
            "target": "shell:" + NAME, "tool": "shell_exec", "background": True,
            "arguments": {"cmd": "echo effect >> " + shlex.quote(str(marker))},
            "idempotency_key": "installer-planned-one-effect",
        })
        task_id = result["job_id"]
        original = wait(lambda: (v if (v := rpc_receipt(old_origin, task_id, 41))["status"] ==
                                "completed" else False), timeout=8)
        route = root / "bridge.sock"
        bridge = Bridge("127.0.0.1:0", old_upstream, str(route), 32768, 3, 5, 4096,
                        root / "bridge-route.json")
        thread = Thread(target=bridge.run, daemon=True)
        thread.start()
        stack.callback(thread.join, 5)
        stack.callback(bridge.close)
        wait(route.exists)
        public = start_ingress(stack, root, bridge.listener.getsockname()[1])
        profile = root / "profile.json"
        profile.write_text(json.dumps({"schema": "gptadmin.managed-planned-profile/v1",
                                       "public_origin": public, "bridge_control": str(route)}))
        profile.chmod(0o600)
        held = []
        task_pool = stack.enter_context(ThreadPoolExecutor(max_workers=2))
        journal = layout.state(NAME) / "managed-planned.json"
        launched_pids = []

        class FixtureRunner(manager.Runner):
            planned_systemd_user_scope = True

            def run(self, argv, timeout=None):
                assert argv[0] == "systemctl", argv
                if argv[1:3] == ["stop", unit]:
                    record = json.loads(journal.read_text())
                    assert record["phase"] == "retiring"
                    launched_pids.append(record["candidate_pid"])
                    assert int(subprocess.check_output(
                        ["systemctl", "--user", "show", record["candidate_unit"],
                         "-p", "MainPID", "--value"], text=True)) == launched_pids[0]
                    held.extend(task_pool.submit(rpc_receipt, public, task_id, number)
                                for number in (50, 51))
                    wait(lambda: control(route, "status")["held"] == 2)
                if argv[1:3] == ["start", unit]:
                    return launch()
                return super().run([argv[0], "--user", *argv[1:]], timeout=timeout)

        native_proof = manager.planned_mcp_receipt

        def proof(url, *args):
            receipt = native_proof(url, *args)
            if fail and url not in (old_origin, public):
                raise manager.RuntimeFailure("injected post-activation refusal")
            return receipt

        cli = ["update", "--name", NAME, "--package", str(package),
               "--expected-revision", previous_sha, "--planned-profile", str(profile),
               "--planned-receipt", task_id]
        # Only privilege and path boundaries are isolated. The packaged manager
        # parser, exact extraction, lifecycle lock, route and retirement are real.
        with patch.object(manager, "Layout", return_value=layout), \
             patch.object(manager, "Runner", return_value=FixtureRunner()), \
             patch.object(manager, "require_root"), patch.object(manager, "planned_mcp_receipt", side_effect=proof):
            try:
                manager.main(cli)
            except SystemExit as error:
                if not fail or error.code != manager.EX_RUNTIME:
                    raise
            else:
                assert not fail, "injected activation refusal unexpectedly committed"
        process = json.loads(journal.read_text())
        stack.callback(subprocess.run, ["systemctl", "--user", "stop", process["candidate_unit"]],
                       capture_output=True)
        assert len(held) == 2 and launched_pids == [process["candidate_pid"]]
        expected = previous_sha if fail else candidate_revision
        assert call(public, "/version")["git_commit"] == expected
        if not fail:
            assert int(subprocess.check_output(
                ["systemctl", "--user", "show", process["candidate_unit"], "-p", "MainPID", "--value"],
                text=True)) == launched_pids[0]
        assert process["phase"] == ("rolled-back" if fail else "committed")
        for pending in held:
            receipt = pending.result(timeout=4)
            assert receipt["taskId"] == task_id and receipt["status"] == original["status"]
            for key, value in original.items():
                if key != "_meta":
                    assert receipt[key] == value
        assert marker.read_text().splitlines() == ["effect"]
        print("PASS installed updater", "native rollback" if fail else "same bound A-prime PID",
              "original receipts on first attempt and one effect", flush=True)


if __name__ == "__main__":
    cli = argparse.ArgumentParser(description=__doc__)
    cli.add_argument("previous", type=Path)
    cli.add_argument("candidate", type=Path)
    cli.add_argument("revision")
    args = cli.parse_args()
    for fail in (False, True):
        exercise(args.previous, args.candidate, args.revision, fail)
