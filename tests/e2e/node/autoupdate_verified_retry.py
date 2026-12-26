#!/usr/bin/env python3
"""Real manager/updater deadline, rollback, persisted cooldown and retry.

Run only on a fresh disposable GitHub-hosted Linux runner. The existing native
CLI requires its normal protected layout and systemd. Never run on a live host.
Only public release discovery/delivery and time budgets are fixture inputs;
manager subprocess, systemd, binaries, receipt, HTTP and disk are real.
"""
import argparse
from contextlib import ExitStack
import hashlib
import importlib.util
import json
import os
from pathlib import Path
import secrets
import ctypes
import errno
import select
import struct
import signal
import socket
import shlex
import shutil
import subprocess
import sys
import tarfile
import tempfile
import time

sys.path.insert(0, str(Path(__file__).resolve().parents[3] / "scripts"))
import gptadmin_node_manage as node
from topology_fixture import Hub
from update_continuity import rpc, exact_stdout, read_write_receipt

DEADLINE = 36
FIXTURE_START_TIMEOUT = 90
COOLDOWN = 30


def cleanup_cpu_dropin(path):
    """Remove only the exact manager-created fixture drop-in, not foreign data."""
    if path.parent.is_symlink() or path.is_symlink():
        raise RuntimeError(f"unexpected CPU drop-in path: {path}")
    if path.exists():
        if not path.is_file() or path.read_text() != node.CPU_DROPIN:
            raise RuntimeError(f"unexpected CPU drop-in content: {path}")
        path.unlink()
    if path.parent.exists():
        path.parent.rmdir()


def fixture_command(hub, seq, cmd):
    def call(request_id, tool, code):
        return rpc(hub, request_id, tool, code)
    options = {"idempotency_key": f"verified-retry-{hub.target}-{seq}"}
    code = f'return await mcp.call({json.dumps(hub.target)},"shell_exec",{json.dumps(cmd)},{json.dumps(options)});'
    accepted = call(seq, "exec", code)
    result, refused = read_write_receipt(call, seq + 1000, accepted)
    assert not refused, "consumer receipt refused"
    return exact_stdout(result)


def require_disposable():
    if (sys.platform != "linux" or os.geteuid() != 0
            or os.environ.get("GITHUB_ACTIONS") != "true"
            or os.environ.get("RUNNER_ENVIRONMENT") != "github-hosted"):
        raise RuntimeError("requires a fresh disposable GitHub-hosted Linux runner")


# Linux UAPI: permission event on an already verified package inode. No
# private manager symbols; the real argv is executed unchanged.
FAN_OPEN_PERM = 0x10000
FAN_METADATA = struct.Struct("=IBBHQii")
FAN_RESPONSE = struct.Struct("=iI")


def package_open_event(raw, pid):
    if len(raw) != FAN_METADATA.size:
        raise RuntimeError("expected exactly one package-open permission event")
    length, version, reserved, metadata_len, mask, fd, observed_pid = FAN_METADATA.unpack(raw)
    if (length != len(raw) or metadata_len != FAN_METADATA.size or version != 3
            or reserved != 0 or mask != FAN_OPEN_PERM or fd < 0 or observed_pid != pid):
        raise RuntimeError("unverified package-open permission event")
    return fd


def manager_alarm_armed(pid):
    fields = dict(line.split(":", 1) for line in Path(f"/proc/{pid}/status").read_text().splitlines()
                  if ":" in line)
    alarm = 1 << (signal.SIGALRM - 1)
    return bool(int(fields["SigCgt"], 16) & alarm) and not bool(int(fields["SigBlk"], 16) & alarm)


def run_with_package_open_alarm(argv, marker, **kwargs):
    """Native protected package open blocks in the kernel until we signal."""
    require_disposable()
    package = Path(argv[argv.index("--package") + 1])
    stage = node.Layout().state_root / "autoupdate"
    relative = package.resolve(strict=True).relative_to(stage)
    if (len(relative.parts) != 2 or not relative.parts[0].startswith("package-")
            or package.is_symlink() or not package.is_file() or argv[2] != "update"
            or os.path.lexists(marker)):
        raise RuntimeError("refusing unknown fixture manager/package")
    libc = ctypes.CDLL(None, use_errno=True)
    # FAN_CLOEXEC | FAN_NONBLOCK | FAN_CLASS_CONTENT, protected by CAP_SYS_ADMIN.
    libc.fanotify_init.argtypes = [ctypes.c_uint, ctypes.c_uint]
    libc.fanotify_init.restype = ctypes.c_int
    fan = libc.fanotify_init(0x1 | 0x2 | 0x4, os.O_RDONLY | os.O_CLOEXEC)
    if fan < 0:
        raise OSError(ctypes.get_errno(), "disposable runner lacks fanotify permission events")
    libc.fanotify_mark.argtypes = [ctypes.c_int, ctypes.c_uint, ctypes.c_uint64,
                                  ctypes.c_int, ctypes.c_char_p]
    libc.fanotify_mark.restype = ctypes.c_int
    timeout = kwargs.pop("timeout", 275)
    check = kwargs.pop("check", False)
    process = None
    try:
        # FAN_MARK_ADD, AT_FDCWD, exact inode (not a directory or filesystem).
        if libc.fanotify_mark(fan, 0x1, FAN_OPEN_PERM, -100, os.fsencode(package)) < 0:
            raise OSError(ctypes.get_errno(), "cannot mark exact disposable package")
        process = subprocess.Popen(argv, **kwargs)
        if not select.select([fan], [], [], 30)[0]:
            raise RuntimeError("manager never reached controlled package open")
        raw = os.read(fan, 4096)
        event_fd = package_open_event(raw, process.pid)
        try:
            if not manager_alarm_armed(process.pid):
                raise RuntimeError("package open occurred before native operation alarm was armed")
            if os.fstat(event_fd).st_ino != package.stat().st_ino or os.fstat(event_fd).st_dev != package.stat().st_dev:
                raise RuntimeError("package permission event refers to another inode")
            with marker.open("x") as stream:
                stream.write("package-open\n")
            os.kill(process.pid, signal.SIGALRM)
            try:
                os.write(fan, FAN_RESPONSE.pack(event_fd, 1))  # FAN_ALLOW
            except OSError as error:
                # The alarm can cancel the blocked open before our response.
                if error.errno != errno.ENOENT:
                    raise
        finally:
            os.close(event_fd)
        # Closing the group unmarks the archive before cleanup hashes that
        # same immutable file. No persistent mount, fault or source rewrite.
        os.close(fan)
        fan = -1
        out, err = process.communicate(timeout=timeout)
        result = subprocess.CompletedProcess(argv, process.returncode, out, err)
        if check:
            result.check_returncode()
        return result
    finally:
        if fan >= 0:
            os.close(fan)
        if process is not None and process.poll() is None:
            process.terminate()
            try:
                process.communicate(timeout=90)
            except subprocess.TimeoutExpired:
                process.kill()
                process.communicate()


def cross_boundary_child(candidate, scripts, name, old_sha, downloads, deadline, fault="", marker=""):
    """Fresh process: only the accepted release source is supplied by fixture."""
    require_disposable()
    spec = importlib.util.spec_from_file_location("fixture_updater",
                                                 scripts / "gptadmin_node_autoupdate.py")
    updater = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(updater)
    with tarfile.open(candidate) as archive:
        manifest = json.load(archive.extractfile("manifest.json"))
    with candidate.open("rb") as stream:
        digest = hashlib.file_digest(stream, "sha256").hexdigest()
    source = manifest["git_commit"]
    release = {"tag_name": "node-v" + str(manifest["build_version"]) + "-" + source[:12],
               "build_version": manifest["build_version"]}
    asset = {"name": candidate.name, "browser_download_url": "fixture:accepted",
             "digest": "sha256:" + digest, "size": candidate.stat().st_size}

    def selection(arch, deadline, **kwargs):
        assert arch == manifest["arch"]
        assert kwargs["installed_source"] == old_sha
        return release, asset, source, False

    def delivery(url, maximum, deadline, destination=None):
        assert url == asset["browser_download_url"] and destination is not None
        assert candidate.stat().st_size <= maximum and time.monotonic() < deadline
        with downloads.open("a") as stream:
            stream.write("download\n")
        shutil.copyfile(candidate, destination)
        with destination.open("rb") as stream:
            return hashlib.file_digest(stream, "sha256").hexdigest()

    updater.select_release_with_fallback = selection
    updater.get = delivery
    updater.RETRY_INITIAL_SECONDS = COOLDOWN
    sys.argv = [str(scripts / "gptadmin_node_autoupdate.py")]
    native_run = subprocess.run

    def run_with_fault(argv, *args, **kwargs):
        if (fault and isinstance(argv, list) and len(argv) > 2
                and argv[2] == "update" and Path(argv[1]).name == "gptadmin_node_manage.py"):
            assert not args and fault == "preflight" and marker
            return run_with_package_open_alarm(argv, Path(marker), **kwargs)
        return native_run(argv, *args, **kwargs)

    if fault:
        assert fault == "preflight" and marker
        updater.subprocess.run = run_with_fault
    try:
        updater.main(admitted_voter=(name, old_sha), operation_deadline_secs=deadline)
    finally:
        updater.subprocess.run = native_run


def own_directory(path, mode):
    """GitHub's /opt hands group write to everything created below it by a default
    ACL. The manager refuses such a root, so a fixture directory drops the ACL."""
    path.mkdir(mode=mode)
    try:
        os.removexattr(path, "system.posix_acl_default")
    except OSError as error:
        if error.errno not in (errno.ENODATA, errno.EOPNOTSUPP):
            raise


def manager_words(name):
    """The manager's own refusal; request lines and tokens stay in the private log."""
    log = node.Layout().state_root / "autoupdate" / (name + "-last-private.log")
    lines = log.read_text().splitlines() if log.is_file() else []
    return [line for line in lines if line.startswith("gptadmin-node-manage: ")]


def run_child(candidate, scripts, name, old_sha, downloads, deadline=180, fault="", marker=""):
    result = subprocess.run(
        [sys.executable, str(Path(__file__).resolve()), "--child",
         str(candidate), str(scripts), name, old_sha, str(downloads), str(deadline), fault, str(marker)],
        capture_output=True, text=True, timeout=300, check=False,
    )
    if result.returncode:
        # Logs contain fixture-only identities and requests; do not dump secrets.
        raise AssertionError(f"real updater exited {result.returncode}: {result.stderr[-1000:]} {manager_words(name)}")
    return json.loads(result.stdout)


def seed_old_releases(layout, installed):
    """What a long-lived server keeps beside the installed release: four older
    folders, builds before 1271 without a mesh commit, one of them pinned, and a
    folder whose removal was interrupted. Returns the pinned and interrupted ones."""
    slots = []
    for letter, build in zip("abcde", (1247, 1248, 1260, 1276, 1246)):
        slot = layout.versions_root() / (letter * 40 + "-1")
        shutil.copytree(installed, slot)
        path = slot / "manifest.json"
        manifest = {**json.loads(path.read_text()), "git_commit": letter * 40, "build_version": build}
        if build < 1271:
            del manifest["mesh_core_commit"]
        path.write_text(json.dumps(manifest))
        slots.append(slot)
    pinned, removed = slots[2], slots.pop()
    pins = layout.opt_root / "pins"
    pins.mkdir()
    (pins / pinned.name).symlink_to(pinned)
    identity = hashlib.sha256(json.dumps(json.loads((removed / "manifest.json").read_text()),
                                         sort_keys=True).encode()).hexdigest()
    return pinned, removed.rename(removed.with_name(f".pruning-{identity}-{removed.name}"))


def run(previous, candidate):
    require_disposable()
    assert FIXTURE_START_TIMEOUT > DEADLINE, "systemd must not time out before the manager alarm"
    layout = node.Layout()
    name = "retry-" + secrets.token_hex(6)
    unit = layout.unit_instance(name)
    runner = node.Runner()
    unit_file = layout.unit_path
    drop = Path("/run/systemd/system") / (unit + ".d")
    cpu_dropin = layout.unit_path.parent / (unit + ".d") / "zzzzzz-node-cpu.conf"
    # Never overwrite existing installation roots, helper directory or unit.
    owned_dirs = [layout.opt_root, layout.state_root, layout.config_root,
                  node.HELPER_INSTALL_DIR]
    for path in [*owned_dirs, unit_file, drop, cpu_dropin.parent, node.socket_unit_path(name)]:
        if os.path.lexists(path):
            raise RuntimeError(f"refusing existing native path: {path}")
    if subprocess.check_output(
        ["systemctl", "list-units", "gptadmin-node@*.service", "--state=active",
         "--plain", "--no-legend"], text=True, timeout=5
    ).strip():
        raise RuntimeError("refusing existing active Full units")

    with tempfile.TemporaryDirectory(prefix="verified-retry-") as work, ExitStack() as stack:
        root = Path(work)
        for directory in owned_dirs:
            own_directory(directory, 0o700 if directory == layout.state_root else 0o755)
            stack.callback(shutil.rmtree, directory)
        layout.versions_root().mkdir()
        layout.config(name).mkdir(mode=0o700)
        layout.state(name).mkdir(mode=0o700)
        unpacked = layout.versions_root() / "previous"
        old = node.verify_and_extract(previous, node.host_arch(), unpacked)
        old_slot = unpacked.rename(layout.versions_root() / (old["git_commit"] + "-1"))
        accepted = root / "accepted"
        newer = node.verify_and_extract(candidate, node.host_arch(), accepted)
        assert newer["build_version"] > old["build_version"]
        assert newer["git_commit"] != old["git_commit"]
        node.switch_current(layout, old_slot)
        pinned, interrupted = seed_old_releases(layout, old_slot)
        node.refresh_installed_helpers(accepted)

        hub = Hub(stack, root, name, old_slot / "bin/gptadmin-node")
        hub.env["GPTADMIN_MESH_MODE"] = "ordered"
        hub.env["MCP_RELAY_AGENT_TOKEN"] = secrets.token_hex(32)
        # The drain waits for the open queue poll, 55 s by default: end it inside DEADLINE.
        hub.env.update(QUEUE_LONG_POLL_TIMEOUT_S="3", MCP_RELAY_POLL_MAX_TIMEOUT="5")
        node.write_env_file(layout.env_file(name), hub.env)
        config = layout.config_root / "autoupdate.json"
        config.write_text(json.dumps({"enabled": True, "names": [name],
                                      "minimum_build_version": old["build_version"],
                                      "minimum_sources": [old["git_commit"]]}))
        config.chmod(0o600)
        state = layout.state_root / "autoupdate"
        marker, blocked, fault, downloads = (root / part for part in
                                            ("business-data", "candidate-blocked", "fault", "downloads"))
        fault.touch()
        # Real systemd service start is deliberately delayed after the candidate
        # slot switch. The manager's real ITIMER_REAL must expire, then restart
        # the previous slot. The script stops delaying as soon as rollback
        # restores that slot; there is no synthetic manager or health receipt.
        delay = root / "delay-candidate"
        delay.write_text("#!/bin/sh\n"
                         f"if [ -e {shlex.quote(str(fault))} ] && "
                         f"[ \"$(readlink -f {shlex.quote(str(layout.current_link()))})\" != "
                         f"{shlex.quote(str(old_slot))} ]; then\n"
                         f"  touch {shlex.quote(str(blocked))}\n"
                         f"  while [ -e {shlex.quote(str(fault))} ] && "
                         f"[ \"$(readlink -f {shlex.quote(str(layout.current_link()))})\" != "
                         f"{shlex.quote(str(old_slot))} ]; do sleep 0.1; done\nfi\n")
        delay.chmod(0o700)
        stack.callback(node.systemctl, runner, "daemon-reload")
        node.write_unit_template(layout)
        stack.callback(unit_file.unlink, missing_ok=True)
        drop.mkdir()
        (drop / "10-fixture-deadline.conf").write_text(
            f"[Service]\nTimeoutStartSec={FIXTURE_START_TIMEOUT}s\nExecStartPre={delay}\n")
        stack.callback(shutil.rmtree, drop)
        stack.callback(cleanup_cpu_dropin, cpu_dropin)
        def stop_fixture():
            node.systemctl(runner, "stop", unit)
            node.systemctl(runner, "daemon-reload")
        stack.callback(stop_fixture)
        node.systemctl(runner, "daemon-reload")
        node.systemctl(runner, "start", unit)
        old_sha, new_sha = old["git_commit"], newer["git_commit"]
        node.wait_managed_healthy(hub.origin, old_sha, runner, unit, old_slot)
        # A real consumer effect before the upgrade must survive exactly once.
        cmd = {"cmd": "printf one >> " + shlex.quote(str(marker)) + "; cat " + shlex.quote(str(marker)),
               "run_as_user": "root"}
        assert fixture_command(hub, 1, cmd) == "one"
        first_pid = node.service_identity(runner, unit)["pid"]
        args = (candidate, accepted / "scripts", name, old_sha, downloads)
        first = run_child(*args, deadline=DEADLINE)
        assert blocked.is_file(), ("deadline did not reach candidate service start", first, manager_words(name))
        assert first.get("reason") == "verified_deadline_rollback", first
        assert first.get("rollback_receipt", {}).get("restored_commit") == old_sha, first
        failed_slots = list(layout.versions_root().glob(new_sha + "-*"))
        assert len(failed_slots) == 1
        failed_slot = failed_slots[0]
        failed_inode = failed_slot.stat().st_ino
        assert not (state / "hold.json").exists(), "verified rollback left permanent hold"
        retry = json.loads((state / "retry.json").read_text())
        assert retry["attempt"] == 1 and retry["source"] == new_sha, retry
        assert retry["next_retry_at"] - retry["last_attempt_at"] == COOLDOWN, retry
        assert layout.current_link().resolve() == old_slot
        assert node.service_identity(runner, unit)["pid"] != first_pid
        assert hub.api("/version")["git_commit"] == old_sha
        assert marker.read_text() == "one"
        read = {**cmd, "cmd": "cat " + shlex.quote(str(marker))}
        assert fixture_command(hub, 2, read) == "one"

        fault.unlink()
        second = run_child(*args)
        assert second.get("waiting_for_retry") is True, second
        assert downloads.read_text().splitlines() == ["download"]
        assert json.loads((state / "retry.json").read_text()) == retry
        assert marker.read_text() == "one"
        stop = time.monotonic() + COOLDOWN + 5
        while time.time() <= retry["next_retry_at"]:
            assert time.monotonic() < stop, "retry cooldown did not expire"
            time.sleep(0.25)
        third = run_child(*args)
        assert third.get("updated") is True and third.get("source") == new_sha, third
        assert layout.current_link().resolve() == failed_slot
        assert failed_slot.stat().st_ino == failed_inode
        assert list(layout.versions_root().glob(new_sha + "-*")) == [failed_slot]
        assert downloads.read_text().splitlines() == ["download", "download"]
        assert not (state / "retry.json").exists()
        assert not (state / "hold.json").exists()
        assert hub.api("/version")["git_commit"] == new_sha
        # The update made room for itself: five releases, the pinned one among them.
        kept = {path.name for path in layout.versions_root().iterdir()}
        assert len(kept) == 5 and {pinned.name, old_slot.name, failed_slot.name} <= kept, kept
        assert not interrupted.exists()
        cmd["cmd"] = "cat " + shlex.quote(str(marker))
        assert fixture_command(hub, 3, cmd) == "one"
        print("PASS real deadline rollback, durable cooldown in a fresh process, "
              "successful adjacent retry, room made among old releases and original consumer data", flush=True)


def wait_retry(retry):
    stop = time.monotonic() + (retry["next_retry_at"] - int(time.time())) + 5
    while time.time() <= retry["next_retry_at"]:
        assert time.monotonic() < stop, "retry cooldown did not expire"
        time.sleep(0.25)


def candidate_start_latch(latch, marker, current, previous):
    """Observable systemd ExecStartPre: never block the restored old slot."""
    return ("#!/bin/sh\n"
            f"if [ -e {shlex.quote(str(latch))} ] && "
            f"[ \"$(readlink -f {shlex.quote(str(current))})\" != {shlex.quote(str(previous))} ]; then\n"
            f"  touch {shlex.quote(str(marker))}\n"
            f"  while [ -e {shlex.quote(str(latch))} ] && "
            f"[ \"$(readlink -f {shlex.quote(str(current))})\" != {shlex.quote(str(previous))} ]; do sleep 0.1; done\nfi\n")


def run_primary_deadlines(previous, candidate):
    """Exact protected primary socket path, in a new empty disposable fixture."""
    require_disposable()
    layout, runner, name = node.Layout(), node.Runner(), "primary"
    unit = node.PRIMARY_SERVICE
    unit_file = Path("/etc/systemd/system") / unit
    unit_drop = unit_file.with_name(unit + ".d")
    runtime_drop = Path("/run/systemd/system") / (unit + ".d")
    env_root = node.PRIMARY_ENV_FILE.parents[1]
    owned_dirs = [layout.opt_root, layout.state_root, layout.config_root,
                  node.HELPER_INSTALL_DIR, env_root]
    for path in [*owned_dirs, unit_file, unit_drop, runtime_drop, node.SOCKET_UNIT_PATH]:
        if os.path.lexists(path):
            raise RuntimeError(f"refusing existing primary/native path: {path}")
    for target in (unit, node.PRIMARY_SOCKET_UNIT):
        status = subprocess.run(["systemctl", "show", target, "-p", "LoadState", "--value"],
                                capture_output=True, text=True, timeout=5)
        if status.stdout.strip() != "not-found":
            raise RuntimeError(f"refusing existing primary unit: {target}")
    if subprocess.check_output(["systemctl", "list-units", "gptadmin-node@*.service",
                                "--state=active", "--plain", "--no-legend"], text=True, timeout=5).strip():
        raise RuntimeError("refusing existing active Full units")
    with socket.socket() as listener:
        listener.bind(("127.0.0.1", 9001))

    with tempfile.TemporaryDirectory(prefix="verified-primary-retry-") as work, ExitStack() as stack:
        root = Path(work)
        for directory in owned_dirs:
            own_directory(directory, 0o700 if directory in (layout.state_root, env_root) else 0o755)
            stack.callback(shutil.rmtree, directory)
        layout.versions_root().mkdir()
        layout.config(name).mkdir(mode=0o700)
        layout.state(name).mkdir(mode=0o700)
        unpacked = layout.versions_root() / "previous"
        old = node.verify_and_extract(previous, node.host_arch(), unpacked)
        old_slot = unpacked.rename(layout.versions_root() / (old["git_commit"] + "-1"))
        accepted = root / "accepted"
        newer = node.verify_and_extract(candidate, node.host_arch(), accepted)
        assert newer["build_version"] > old["build_version"]
        old_sha, new_sha = old["git_commit"], newer["git_commit"]
        assert old_sha != new_sha
        node.switch_current(layout, old_slot)
        node.refresh_installed_helpers(accepted)
        hub = Hub(stack, root, name, old_slot / "bin/gptadmin-node")
        hub.origin = "http://127.0.0.1:9001"
        hub.env.update(GPTADMIN_HUB_PORT="9001", PUBLIC_ORIGIN=hub.origin,
                       GPTADMIN_MESH_MODE="ordered", MCP_RELAY_AGENT_TOKEN=secrets.token_hex(32))
        # The drain waits for the open queue poll, 55 s by default: end it inside DEADLINE.
        hub.env.update(QUEUE_LONG_POLL_TIMEOUT_S="3", MCP_RELAY_POLL_MAX_TIMEOUT="5")
        node.write_env_file(layout.env_file(name), hub.env)
        node.PRIMARY_ENV_FILE.parent.mkdir(mode=0o700)
        node.write_env_file(node.PRIMARY_ENV_FILE, hub.env)
        config = layout.config_root / "autoupdate.json"
        config.write_text(json.dumps({"enabled": True, "names": [name],
                                      "minimum_build_version": old["build_version"],
                                      "minimum_sources": [old_sha]}))
        config.chmod(0o600)
        state = layout.state_root / "autoupdate"
        downloads = root / "downloads"
        data = root / "business-data"
        preflight_marker, socket_marker, latch = (root / name for name in
                                                  ("preflight-fired", "socket-fired", "startup-latch"))
        # Real PID 1 startup handshake on the newly selected slot. The ordinary
        # manager deadline must expire before systemd's own service timeout.
        assert FIXTURE_START_TIMEOUT > DEADLINE
        delay = root / "delay-primary-candidate"
        delay.write_text(candidate_start_latch(latch, socket_marker, layout.current_link(), old_slot))
        delay.chmod(0o700)
        stack.callback(node.systemctl, runner, "daemon-reload")
        unit_file.write_text(node.render_unit_template(layout).replace("%i", name))
        stack.callback(unit_file.unlink, missing_ok=True)
        unit_drop.mkdir()
        runtime_drop.mkdir()
        stack.callback(shutil.rmtree, runtime_drop)
        (runtime_drop / "10-fixture-deadline.conf").write_text(
            f"[Service]\nTimeoutStartSec={FIXTURE_START_TIMEOUT}s\nExecStartPre={delay}\n")
        stack.callback(cleanup_cpu_dropin, unit_drop / "zzzzzz-node-cpu.conf")
        stack.callback(node.PRIMARY_SOCKET_DROPIN.unlink, missing_ok=True)
        stack.callback(node.SOCKET_UNIT_PATH.unlink, missing_ok=True)

        def stop_primary():
            node.systemctl(runner, "stop", node.PRIMARY_SOCKET_UNIT, unit)
            node.systemctl(runner, "daemon-reload")
        stack.callback(stop_primary)
        node.install_primary_socket_activation(runner)
        node.systemctl(runner, "start", node.PRIMARY_SOCKET_UNIT, unit)
        node.wait_managed_healthy(hub.origin, old_sha, runner, unit, old_slot)
        original = node.verify_inherited_socket(runner, hub.origin, hub.owner,
                                                expected_commit=old_sha, expected_dir=old_slot)
        assert original["handoff"]["state"] == "idle"
        # Fresh fixture provisioned from an externally verified package.
        # Seed its exact committed journal only after observing live old slot.
        node.write_release_receipt(layout, {"phase": "committed", "instance": name,
                                            "target_dir": old_slot.name, "target_commit": old_sha})
        journal = layout.release_receipt(name)
        committed = journal.read_bytes()
        helpers = node.deadline_helper_snapshot()
        assert helpers is not None
        write = {"cmd": "printf one >> " + shlex.quote(str(data)) + "; cat " + shlex.quote(str(data)),
                 "run_as_user": "root"}
        assert fixture_command(hub, 10, write) == "one"
        args = (candidate, accepted / "scripts", name, old_sha, downloads)

        first = run_child(*args, fault="preflight", marker=preflight_marker)
        assert preflight_marker.read_text() == "package-open\n"
        assert first.get("reason") == "verified_deadline_no_replacement", first
        proof = first["rollback_receipt"]
        assert proof["no_replacement_verified"] is True and proof["restored_commit"] == old_sha
        with candidate.open("rb") as stream:
            assert proof["package_sha256"] == hashlib.file_digest(stream, "sha256").hexdigest()
        assert journal.read_bytes() == committed and node.deadline_helper_snapshot() == helpers
        assert layout.current_link().resolve() == old_slot
        assert node.service_identity(runner, unit)["pid"] == original["pid"]
        assert not (state / "hold.json").exists()
        retry = json.loads((state / "retry.json").read_text())
        assert retry["attempt"] == 1 and retry["source"] == new_sha
        latch.touch()
        immediate = run_child(*args)
        assert immediate.get("waiting_for_retry") is True and not socket_marker.exists()
        assert downloads.read_text().splitlines() == ["download"]
        assert journal.read_bytes() == committed and data.read_text() == "one"
        wait_retry(retry)

        second = run_child(*args, deadline=DEADLINE)
        assert socket_marker.is_file(), ("deadline did not reach real candidate startup latch", second,
                                        manager_words(name))
        latch.unlink()
        assert second.get("reason") == "verified_deadline_rollback", second
        proof = second["rollback_receipt"]
        assert proof["mode"] == "socket-primary" and proof["rollback_verified"] is True
        assert proof["restored_commit"] == old_sha and proof["target_commit"] == new_sha
        record = json.loads(journal.read_text())
        assert record["phase"] == "rolled-back" and record["previous_dir"] == old_slot.name
        assert record["previous_commit"] == old_sha and record["target_commit"] == new_sha
        failed_slots = list(layout.versions_root().glob(new_sha + "-*"))
        assert len(failed_slots) == 1 and failed_slots[0].name == record["target_dir"]
        failed_slot = failed_slots[0]
        failed_inode = failed_slot.stat().st_ino
        assert not (state / "hold.json").exists() and layout.current_link().resolve() == old_slot
        restored = node.verify_inherited_socket(runner, hub.origin, hub.owner,
                                                expected_commit=old_sha, expected_dir=old_slot)
        assert restored["pid"] != original["pid"] and restored["handoff"]["state"] == "idle"
        assert hub.api("/version")["git_commit"] == old_sha
        assert fixture_command(hub, 11, {**write, "cmd": "cat " + shlex.quote(str(data))}) == "one"
        retry2 = json.loads((state / "retry.json").read_text())
        assert retry2["attempt"] == 2 and retry2["source"] == new_sha
        assert retry2["next_retry_at"] - retry2["last_attempt_at"] == 2 * COOLDOWN
        deferred = run_child(*args)
        assert deferred.get("waiting_for_retry") is True
        assert downloads.read_text().splitlines() == ["download", "download"]
        assert json.loads(journal.read_text()) == record
        assert node.service_identity(runner, unit)["pid"] == restored["pid"]
        wait_retry(retry2)
        final = run_child(*args)
        assert final.get("updated") is True and final.get("source") == new_sha, final
        assert layout.current_link().resolve() == failed_slot
        assert failed_slot.stat().st_ino == failed_inode
        assert list(layout.versions_root().glob(new_sha + "-*")) == [failed_slot]
        assert downloads.read_text().splitlines() == ["download", "download", "download"]
        assert not (state / "hold.json").exists() and not (state / "retry.json").exists()
        assert hub.api("/version")["git_commit"] == new_sha
        assert fixture_command(hub, 12, {**write, "cmd": "cat " + shlex.quote(str(data))}) == "one"
        print("PASS primary socket: pre-replacement exact archive/PID proof, "
              "verified inherited rollback, durable retries and one original consumer effect", flush=True)


if __name__ == "__main__":
    if len(sys.argv) > 1 and sys.argv[1] == "--child":
        _, _, candidate, scripts, name, old_sha, downloads, deadline, fault, marker = sys.argv
        cross_boundary_child(Path(candidate), Path(scripts), name, old_sha, Path(downloads),
                             int(deadline), fault, marker)
    else:
        parser = argparse.ArgumentParser(description=__doc__)
        parser.add_argument("previous", type=Path)
        parser.add_argument("candidate", type=Path)
        args = parser.parse_args()
        run(args.previous.resolve(), args.candidate.resolve())
        run_primary_deadlines(args.previous.resolve(), args.candidate.resolve())
