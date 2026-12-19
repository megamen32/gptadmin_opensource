"""Private-netns acceptance for replacing the process-owned ordered member."""
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path
from types import SimpleNamespace
import hashlib
import json
import os
import socket
import subprocess as sp
import sys
import time

from gptadmin_node_manage import (
    DRAIN_ENDPOINT, RuntimeFailure, http_json, managed_planned_transaction, planned_bridge_request,
)
from gptadmin_planned_handoff import PreparedNode, prepared_address, read_prepared
from official_bridge_probe import exact_read_once, exercise as writer_exercise
from ordered_ingress import start_ingress
from ordered_node_replacement import validate_authority
from ordered_ws_recovery import wait_event

UPSTREAM = "127.0.0.1:4311"
OLD_ORIGIN = "http://" + UPSTREAM


def start_member_bridge(root, stack, netns, namespace, stop):
    """Test owns the isolated public bind; the shipped Bridge owns all traffic."""
    with netns:
        listener = socket.create_server(("0.0.0.0", 4301))
    with listener:
        script = """
import signal, socket, sys
sys.path.insert(0, sys.argv[1])
from gptadmin_socket_bootstrap import Bridge
listener = socket.socket(fileno=int(sys.argv[2]))
socket.create_server = lambda *a, **k: listener
bridge = Bridge("127.0.0.1:1", sys.argv[3], sys.argv[4], 32768, 3, 32, 4096, sys.argv[5])
signal.signal(signal.SIGTERM, bridge.close)
bridge.run()
"""
        scripts = Path(__file__).resolve().parents[3] / "scripts"
        control = root / "member-bridge.sock"
        route = root / "member-bridge.json"
        fd = listener.fileno()
        process = sp.Popen([*namespace, sys.executable, "-B", "-c", script, str(scripts),
                            str(fd), UPSTREAM, str(control), str(route)], pass_fds=(fd,))
    stack.callback(stop, process)
    wait_event("reader stable ingress", control.exists, 4)
    assert planned_bridge_request(control, "status")["upstream"] == UPSTREAM


def prepare(stack, candidate, directory, env, namespace):
    child = dict(env, GPTADMIN_NODE_STANDBY="1", GPTADMIN_HUB_HOST="127.0.0.1",
                 GPTADMIN_HUB_PORT="0")
    log = stack.enter_context((directory / "dev.log").open("ab"))
    proc = sp.Popen([*namespace, candidate], cwd=directory, env=child, stdin=sp.PIPE,
                    stdout=sp.PIPE, stderr=log)
    slot = PreparedNode(proc, candidate)
    stack.callback(slot.stop)
    slot.origin = prepared_address(read_prepared(proc.stdout.fileno(), 8), proc.pid)
    assert slot.alive()
    return slot


def probe_local(namespace, url, token, body=None):
    program = """
import json, sys, urllib.request
token = sys.stdin.readline().rstrip("\\n")
body = sys.stdin.read()
r = urllib.request.Request(sys.argv[1], data=body.encode() if body else None,
                          headers={"Authorization": "Bearer " + token, "Content-Type": "application/json"})
with urllib.request.urlopen(r, timeout=.5) as response:
    print(response.read().decode())
"""
    try:
        proc = sp.run([*namespace, sys.executable, "-B", "-c", program, url], input=token + "\n" + (json.dumps(body) if body else ""),
                      text=True, capture_output=True, timeout=1)
        return json.loads(proc.stdout) if not proc.returncode else None
    except (OSError, ValueError, sp.TimeoutExpired):
        return None


def exercise(root, stack, recovery, processes, configs, nodes, candidate, previous,
             launch, stop, owner, auth_state, source, namespaces, retained, mesh, gate, settings):
    directory = root / "b"
    control = root / "member-bridge.sock"
    namespace = namespaces[1][0]
    stable = directory / "shellmcp_identity.json"
    old_hash = hashlib.sha256(stable.read_bytes()).digest()
    writer = processes[0][1]
    assert Path(f"/proc/{writer.pid}/exe").resolve() == previous
    assert Path(f"/proc/{processes[1][1].pid}/exe").resolve() == previous
    routes = (recovery.shell_url, settings.origin + "/mcp", "https://localhost:4448/mcp")
    start_ingress(root, namespace, nodes, stack, stop)
    writer_first = os.environ.get("GPTADMIN_QA_STAGED_WRITER_FIRST") == "1"
    candidate_reader = os.environ.get("GPTADMIN_QA_CANDIDATE_READER_DRAIN") == "1"
    if writer_first:
        writer_exercise(root, stack, recovery, processes, configs, nodes, candidate, previous,
                        launch, stop, owner, auth_state, source, namespaces, retained, mesh, gate, settings,
                        ingress_started=True, strict=True)
        writer = processes[0][1]
        assert Path(f"/proc/{writer.pid}/exe").resolve() == candidate

    def authority():
        assert writer.poll() is None
        assert validate_authority(nodes[0]["node_id"], (owner(0), owner(1)),
                                  auth_state(0), auth_state(1), source)

    def member_row():
        try:
            status, data = http_json("GET", "http://192.0.2.2:4300/admin/api/nodes",
                                     token=recovery.ctl, timeout=.5)
            if status == 200:
                return next(row for row in data["nodes"] if row["name"] == "shell:b")
        except (OSError, ValueError, TypeError, StopIteration):
            pass
        return {}

    baseline_member = member_row()
    pins = ("node_id", "local_id", "local_fingerprint")
    assert all(baseline_member.get(key) for key in pins)
    assert baseline_member.get("routing_ready") is True

    def phase_row(label):
        row = member_row()
        print(label, "state", row.get("state"), "ws", row.get("outbound_ws"),
              "ready", row.get("routing_ready"),
              "same_pins", all(row.get(key) == baseline_member[key] for key in pins), flush=True)
        return row

    def connected():
        row = member_row()
        return row.get("state") == "ready" and row.get("outbound_ws") is True and (
            row.get("routing_ready") is True and all(row.get(key) == baseline_member[key] for key in pins))

    def establish_direct(port):
        return probe_local(namespace, port + "/version", recovery.ctl)

    for i, url in enumerate(routes):
        exact_read_once(url, recovery.bearer, retained, 93000 + i)
    authority()
    if os.environ.get("GPTADMIN_QA_TRACE_WRITER_ACK") == "1":
        from gptadmin_node_manage import PlannedWriterDrainAck, managed_reader_planned_transaction
        import secrets

        writer_origin = "http://192.0.2.2:4300"
        old = processes[1][1]
        status, writer_version = http_json("GET", writer_origin + "/version", timeout=1)
        assert status == 200
        member_version = probe_local(namespace, OLD_ORIGIN + "/version", recovery.ctl)
        enrolled = json.loads((directory / "node-identity.json").read_text())
        local = json.loads((directory / "shellmcp_identity.json").read_text())
        generation = auth_state(1)["generation"]
        assert generation == auth_state(0)["generation"]
        nonce = secrets.token_hex(16)
        expected = {
            "writer": {"pid":writer.pid, "invocation":configs[0]["INVOCATION_ID"],
                       "node_id":nodes[0]["node_id"], "git_commit":writer_version["git_commit"],
                       "authority_generation":generation},
            "member": {"pid":old.pid, "invocation":configs[1]["INVOCATION_ID"],
                       "node_id":enrolled["node_id"], "git_commit":member_version["git_commit"],
                       "authority_generation":generation, "executor_id":local["server_id"],
                       "executor_fingerprint":local["fingerprint"]},
            "drain_nonce":nonce,
        }
        def rows():
            code, state = http_json("GET", writer_origin+"/admin/api/nodes", token=recovery.ctl, timeout=.5)
            assert code == 200
            return state

        def pre_drain():
            previous = probe_local(namespace, OLD_ORIGIN + DRAIN_ENDPOINT, recovery.ctl)
            assert previous["draining"] is False
            now = probe_local(namespace, OLD_ORIGIN + DRAIN_ENDPOINT, recovery.ctl,
                              {"action":"begin", "reason":"planned-member:"+nonce})
            assert now["draining"] is True
            return wait_event("writer observes stable member drain",
                              lambda:any(row.get("state")=="draining" and row.get("node_id")==enrolled["node_id"]
                                         for row in rows()["nodes"]), 5)

        def undo():
            result = probe_local(namespace, OLD_ORIGIN + DRAIN_ENDPOINT, recovery.ctl, {"action":"cancel"})
            return isinstance(result, dict) and result.get("draining") is False

        def observe(_):
            observed = rows()
            member = next(row for row in observed["nodes"] if row["node_id"] == enrolled["node_id"])
            assert member["state"] == "draining" and member["routing_ready"] is False
            assert member["local_id"] == local["server_id"] and member["local_fingerprint"] == local["fingerprint"]
            assert auth_state(0)["generation"] == generation
            # This exact writer's authenticated endpoint still cannot
            # correlate a stable row to the drain nonce and exact member PID.
            return observed

        trace = []
        def forbidden():
            trace.append("lifecycle attempted without exact acknowledgement")
            raise AssertionError(trace[-1])

        bridge_before = planned_bridge_request(control, "status")["generation"]
        ops = SimpleNamespace(old_serving=lambda:old.poll() is None, pre_drain=pre_drain, undo_drain=undo,
                              prepare=forbidden, hold=forbidden, retire_old=forbidden)
        try:
            managed_reader_planned_transaction(ops, lambda phase, _ : trace.append(phase),
                                               PlannedWriterDrainAck(expected, observe))
        except RuntimeFailure as error:
            assert "writer drain acknowledgement" in str(error), error
        else:
            raise AssertionError("stable membership was incorrectly accepted as exact acknowledgement")
        assert trace == ["draining","rolled-back"] and old.poll() is None and writer.poll() is None, trace
        assert planned_bridge_request(control, "status")["generation"] == bridge_before
        wait_event("same enrolled reader ready after refusal", recovery.connected, 10)
        for i, url in enumerate(routes):
            assert exact_read_once(url, recovery.bearer, retained, 93160 + i) < 3
        assert retained[2].read_text().splitlines() == [retained[1]]
        authority()
        print("PASS exact writer's stable drain row refused; original live PIDs, generation and three exact first receipts unchanged", flush=True)
        return
    if os.environ.get("GPTADMIN_QA_TRACE_READER_FENCE") == "1":
        from reader_fence_matrix import exercise as fence_matrix
        fence_matrix(root, recovery, namespace, retained, routes, OLD_ORIGIN)
        return
    capability_mode = os.environ.get("GPTADMIN_QA_TRACE_ENROLLED_CAPABILITY")
    if capability_mode:
        sys.path.insert(0, str(Path(__file__).resolve().parents[3] / "scripts"))
        from gptadmin_node_manage import PlannedCapabilityChallenge, PreflightError
        version = probe_local(namespace, OLD_ORIGIN + "/version", recovery.ctl)
        enrolled = json.loads((directory / "node-identity.json").read_text())
        expected = {"pid": processes[1][1].pid, "invocation": configs[1]["INVOCATION_ID"],
                    "build_version": str(version["build_version"]), "git_commit": version["git_commit"],
                    "member_node_id": enrolled["node_id"], "coordinator_id": nodes[0]["node_id"],
                    "authority_generation": auth_state(1)["generation"]}
        challenge = PlannedCapabilityChallenge(expected)
        def probe(body, token=recovery.ctl):
            return probe_local(namespace, OLD_ORIGIN + "/admin/api/node/planned-capability", token, body)
        proof = probe(challenge.request()) if capability_mode != "candidate-control" else None
        if capability_mode == "candidate-control":
            time.sleep(.5)
        elif capability_mode == "legacy":
            assert proof is None, "published old reader must not present the compiled capability"
        else:
            if proof is None:
                view = json.loads((directory / "membership" / "member-view.json").read_text())
                member = next(row for row in view["nodes"] if row["node_id"] == expected["member_node_id"])
                state = auth_state(1)
                print("Capability native diagnostics",
                      {"same_auth_writer": state["writer_id"] == enrolled["writer_id"] == view["writer_id"],
                       "readonly": state["read_only"], "pending": state["pending"],
                       "state": member["state"], "outbound_ws": member.get("outbound_ws"),
                       "pinned_executor": bool(member.get("local_id") and member.get("local_fingerprint")),
                       "invocation_shape_ok": len(expected["invocation"]) == 32}, flush=True)
            assert challenge.consume(proof)
            try:
                challenge.consume(proof)
            except PreflightError:
                pass
            else:
                raise AssertionError("caller accepted a capability response twice")
            for key, wrong in (("pid", expected["pid"] + 1), ("authority_generation", expected["authority_generation"] + 1),
                               ("member_node_id", "another-member"), ("coordinator_id", "another-coordinator"),
                               ("invocation", "0" * 32)):
                rejected = PlannedCapabilityChallenge({**expected, key: wrong})
                assert probe(rejected.request()) is None
            assert probe(PlannedCapabilityChallenge(expected).request(), "") is None
        assert probe_local(namespace, OLD_ORIGIN + DRAIN_ENDPOINT, recovery.ctl)["draining"] is False
        assert processes[1][1].poll() is None and processes[1][1].pid == expected["pid"]
        print("Verified local challenge phase", capability_mode, "drain off, same PID", flush=True)
        for i, url in enumerate(routes):
            ms = round(1000 * exact_read_once(url, recovery.bearer, retained, 93180 + i))
            assert ms < 3000, (i, ms)
            print("Post-probe original receipt", i, ms, "ms", flush=True)
        assert retained[2].read_text().splitlines() == [retained[1]]
        assert probe_local(namespace, OLD_ORIGIN + DRAIN_ENDPOINT, recovery.ctl)["draining"] is False
        print("PASS native enrolled capability", capability_mode,
              "with unchanged original first receipts and no drain", flush=True)
        return
    if os.environ.get("GPTADMIN_QA_TRACE_UNSUPPORTED_PREFLIGHT") == "1":
        import contextlib
        import io
        from unittest.mock import patch
        import gptadmin_node_manage as manager

        # The live system is the real old ordered pair. Only filesystem roots
        # of the ordinary CLI are redirected to its disposable install record.
        layout = manager.Layout(opt_root=root/"reader-opt", config_root=root/"reader-conf",
                                state_root=root/"reader-state", unit_path=root/"units/node@.service")
        installed = probe_local(namespace, OLD_ORIGIN + "/version", recovery.ctl)
        revision = installed["git_commit"]
        slot = layout.versions_root() / (revision + "-1")
        (slot/"bin").mkdir(parents=True)
        os.link(previous, slot/"bin/gptadmin-node")
        (slot/"manifest.json").write_text(json.dumps(installed))
        manager.switch_current(layout, slot)
        env = layout.env_file("b")
        env.parent.mkdir(parents=True)
        manager.write_env_file(env, configs[1])
        files_before = sorted(str(path) for path in layout.versions_root().iterdir())
        old = processes[1][1]
        bridge_before = planned_bridge_request(control, "status")
        error = io.StringIO()
        out = io.StringIO()
        argv = ["update", "--name", "b", "--package", os.environ["GPTADMIN_QA_PUBLISHED_NODE_PACKAGE"],
                "--expected-revision", revision, "--planned-profile", str(root/"unused.json"),
                "--planned-receipt", retained[0]]
        with patch.object(manager, "Layout", lambda: layout), contextlib.redirect_stderr(error), contextlib.redirect_stdout(out):
            try:
                manager.main(argv)
            except SystemExit as exc:
                assert exc.code == manager.EX_PREFLIGHT
            else:
                raise AssertionError("unsafe ordered reader update was not refused")
        assert out.getvalue() == ""
        assert old.poll() is None and manager.current_target(layout) == slot
        assert files_before == sorted(str(path) for path in layout.versions_root().iterdir())
        assert not (layout.state("b")/"managed-planned.json").exists()
        assert planned_bridge_request(control, "status")["generation"] == bridge_before["generation"]
        assert probe_local(namespace, OLD_ORIGIN + DRAIN_ENDPOINT, recovery.ctl)["draining"] is False
        for i, url in enumerate(routes):
            assert exact_read_once(url, recovery.bearer, retained, 93170 + i) < 3
        assert retained[2].read_text().splitlines() == [retained[1]]
        issue = json.loads(error.getvalue())
        assert issue["code"] == "planned_reader_history_fence_unverified", issue
        assert issue["state_changed"] is False
        print("PASS exact installed ordered reader refused before mutation; three unchanged first MCP receipts", flush=True)
        return
    if os.environ.get("GPTADMIN_QA_TRACE_WRITER_FENCE_ONLY") == "1":
        # No service stop and no alternate auth. Prove what the shipped
        # coordinator admission fence does to the independent executor edge.
        writer_api = "http://192.0.2.2:4300" + DRAIN_ENDPOINT
        code, result = http_json("POST", writer_api, token=recovery.ctl, timeout=1,
                                 body={"action": "begin", "reason": "qa-fence-scope"})
        assert code == 200 and result["draining"] is True
        try:
            assert connected()
            marker = root / "writer-fence-independent-edge"
            payload = {"target": "shell:b", "tool": "shell_exec", "background": True,
                       "idempotency_key": "qa-writer-fence-independent-edge",
                       "arguments": {"cmd": "printf one > " + str(marker)}}
            # Exact same legacy B/CTL authorization, not a bypass of either.
            value = probe_local(namespace, OLD_ORIGIN + "/mcp-relay/call", recovery.ctl, payload)
            assert isinstance(value, dict) and value.get("job_id"), value
            wait_event("approved direct work can still complete on legacy B", marker.exists, 4)
            assert marker.read_text() == "one"
            assert retained[2].read_text().splitlines() == [retained[1]]
            print("RED writer-only fence: independently approved B operation admitted with A fenced", flush=True)
            return
        finally:
            code, result = http_json("POST", writer_api, token=recovery.ctl, timeout=1,
                                     body={"action": "cancel"})
            assert code == 200 and result["draining"] is False
    for attempt in ("reject", "commit"):
        old = processes[1][1]
        assert establish_direct(OLD_ORIGIN)
        old_tag = establish_direct(OLD_ORIGIN)["git_commit"]
        serial = 93100 if attempt == "reject" else 93200
        reads = []
        phases = []
        current = [old]

        def send_reads(base):
            reads.extend(pool.submit(exact_read_once, url, recovery.bearer, retained, base + i)
                         for i, url in enumerate(routes))
            wait_event("original requests waiting before dispatch", lambda:gate("pending") >= len(reads), 2)

        def create():
            slot = prepare(stack, candidate, directory, configs[1], namespace)
            assert old.poll() is None and establish_direct(OLD_ORIGIN)["git_commit"] == old_tag
            current[:] = [slot.process]
            return slot

        def drain(payload=None):
            return probe_local(namespace, OLD_ORIGIN + DRAIN_ENDPOINT, recovery.ctl, payload) or {}

        def pre_drain():
            assert drain().get("draining") is False
            assert drain({"action": "begin", "reason": "ordered-member-handoff"}).get("draining") is True
            wait_event("reader drain readiness", lambda: drain().get("ready_to_stop") is True, 75)
            # Do not let an advertised ready lease from A match an already
            # draining B. Observe this operation fence at the real writer.
            wait_event("writer observes member drain", lambda: member_row().get("state") == "draining", 5)
            row = phase_row("RED pre-cutover member fence")
            if row.get("routing_ready") is not False:
                return False
            if writer_first or candidate_reader:
                # The reader is genuinely draining and the coordinator still
                # serves existing owner-scoped receipts without opening writes.
                for i, url in enumerate(routes):
                    assert exact_read_once(url, recovery.bearer, retained, 93990 + i) < 3
                # A normal independently authorized direct write must
                # still be refused by B while the ordinary reads succeed.
                payload = {"target": "shell:b", "tool": "shell_exec", "background": True,
                           "arguments": {"cmd": "printf unexpected > " + str(root / "forbidden-drain-effect")}}
                direct_relay = OLD_ORIGIN + "/mcp-relay/call"
                status_probe = """
import json, sys, urllib.error, urllib.request
token, body = json.load(sys.stdin)
req = urllib.request.Request(sys.argv[1], data=json.dumps(body).encode(),
     headers={"Authorization": "Bearer " + token, "Content-Type": "application/json"})
try:
    with urllib.request.urlopen(req, timeout=1) as response:
        print(response.status)
except urllib.error.HTTPError as error:
    print(error.code)
"""
                result = sp.run([*namespace, sys.executable, "-B", "-c", status_probe, direct_relay],
                                input=json.dumps((recovery.ctl, payload)), capture_output=True,
                                text=True, timeout=2, check=True)
                assert result.stdout.strip() == "503" and not (root/"forbidden-drain-effect").exists()
                print("Verified exact receipts during fenced member drain; direct write 503", flush=True)
            if os.environ.get("GPTADMIN_QA_TRACE_PREDRAIN_ONLY") == "1":
                started = time.monotonic()
                try:
                    exact_read_once("http://192.0.2.2:4300/mcp", recovery.bearer, retained, 93997)
                except (AssertionError, OSError) as exc:
                    print("RED original receipt with all processes alive and ingress ungated",
                          str(exc), "ms", round((time.monotonic() - started) * 1000), flush=True)
                else:
                    print("Original exact receipt remains available during predrain", flush=True)
                return False
            return True

        def undo_drain():
            return drain({"action": "cancel"}).get("draining") is False

        def hold():
            assert planned_bridge_request(control, "hold")["mode"] == "hold"
            gate("close")
            if not reads:
                send_reads(serial)
            return True

        def retire():
            assert drain().get("ready_to_stop") is True
            started = time.monotonic()
            old.terminate()
            try:
                assert old.wait(timeout=3) == 0
            except sp.TimeoutExpired:
                print("ORDERED RETIREMENT EXCEEDED 3S", flush=True)
                lines = (directory / "dev.log").read_text().splitlines()
                print("\n".join(line for line in lines[-70:] if any(item in line.lower()
                      for item in ("shutdown", "drain", "member", "closed", "terminat"))), flush=True)
                raise
            print("ORDERED RETIREMENT MS", round(1000 * (time.monotonic()-started)), flush=True)
            send_reads(serial + 10)
            return True

        def verify(slot):
            def ready():
                version = establish_direct(slot.origin)
                return slot.alive() and version and version["git_commit"] != old_tag and connected()
            wait_event("same reader prepared process active with original WS", ready, 2)
            phase_row("Prepared member writer readback")
            authority()
            if attempt == "commit":
                program = """
import json, sys
sys.path[:0] = sys.argv[1:3]
from official_bridge_probe import exact_read_once
bearer, task_id, nonce = json.load(sys.stdin)
print(exact_read_once(sys.argv[3] + "/mcp", bearer, (task_id, nonce), 93999))
"""
                fixture = Path(__file__).resolve().parent
                probe = sp.Popen([*namespace, sys.executable, "-B", "-c", program,
                                   str(fixture), str(fixture.parents[2] / "scripts"), slot.origin],
                                  stdin=sp.PIPE, stdout=sp.PIPE, stderr=sp.PIPE, text=True)
                probe.stdin.write(json.dumps([recovery.bearer, *retained[:2]]))
                probe.stdin.close()
                deadline = time.monotonic() + 1
                peak = gate("pending")
                while probe.poll() is None and time.monotonic() < deadline:
                    time.sleep(.025)
                    peak = max(peak, gate("pending"))
                print("PRIVATE MCP held peak", peak, flush=True)
                if probe.poll() is None:
                    print("PRIVATE MCP probe blocked",
                          [(bits[0], bits[1], bits[2], bits[3])
                           for line in (root/"access.log").read_text().splitlines()[-12:]
                           if len(bits := line.split()) >= 4], flush=True)
                    probe.kill()
                    probe.wait()
                    return False
                proof = probe.stdout.read()
                print("CANDIDATE LOCAL MCP PROBE", probe.returncode, proof.strip(), flush=True)
                assert probe.returncode == 0
            endpoint = slot.origin.removeprefix("http://")
            assert planned_bridge_request(control, "upstream " + endpoint)["upstream"] == endpoint
            if attempt != "commit":
                return False
            # Reopen only B's owner transport. The external MCP queues stay
            # held until unchanged A can read the original from prepared B.
            assert planned_bridge_request(control, "release")["mode"] == "forward"
            try:
                duration = exact_read_once("http://192.0.2.2:4300/mcp", recovery.bearer, retained, 93998)
                assert duration < 3
                print("PRIVATE WRITER original receipt ms", round(duration * 1000), flush=True)
                return True
            except Exception:
                assert planned_bridge_request(control, "hold")["mode"] == "hold"
                print("PRIVATE WRITER original receipt failed", flush=True)
                return False

        def restore():
            # Never overlap the old executable with its replacement. This
            # recovery bound is not a request allowance: the held traffic
            # is still failed by the real Bridge after three seconds.
            try:
                assert old.wait(timeout=8) == 0
            except sp.TimeoutExpired:
                return False
            proc = launch([previous], directory, configs[1], index=1)
            current[:] = [proc]
            wait_event("restored original reader", lambda:establish_direct(OLD_ORIGIN) and connected(), 2)
            return planned_bridge_request(control, "upstream " + UPSTREAM)["upstream"] == UPSTREAM

        def release():
            assert planned_bridge_request(control, "release")["mode"] == "forward"
            gate("open")
            return True

        def public(slot):
            for i, url in enumerate(routes):
                try:
                    assert exact_read_once(url, recovery.bearer, retained, serial + 30 + i) < 3
                except Exception:
                    print("FAILED PUBLIC PROOF ROUTE", i, url, flush=True)
                    for name in ("a", "b"):
                        lines = (root / name / "dev.log").read_text().splitlines()
                        print("OWNER PATH", name, [line.rsplit(" path=", 1)[-1].split(" authorization_", 1)[0]
                              for line in lines[-110:] if " ingress " in line and " path=" in line
                              and any(item in line for item in ("owner/read", "mcp status="))], flush=True)
                    print("NGINX PATH", "\n".join((root/"access.log").read_text().splitlines()[-25:]), flush=True)
                    raise
            return slot.alive()

        with ThreadPoolExecutor(max_workers=6) as pool:
            ops = SimpleNamespace(prepare=create, old_serving=lambda: bool(establish_direct(OLD_ORIGIN)),
                                  pre_drain=pre_drain, undo_drain=undo_drain, hold=hold, retire_old=retire,
                                  activate=lambda slot:slot.activate(),
                                  verify_candidate=verify, release=release, verify_public=public,
                                  cancel_candidate=lambda slot:slot.stop(), restore_old=restore)
            try:
                accepted = managed_planned_transaction(ops, lambda phase, _: phases.append(phase))
                assert attempt == "commit" and accepted.alive() and current[0].pid == accepted.pid
            except RuntimeFailure as error:
                print("CUTOVER TRACE", (root/"access.log").read_text().splitlines()[-24:], flush=True)
                assert attempt == "reject" and str(error) == "candidate proof failed", error
                assert phases[-1] == "rolled-back"
            durations = [round(future.result(timeout=4)*1000) for future in reads]
            assert len(durations) == 6 and all(ms < 3000 for ms in durations), durations
        processes[1] = (processes[1][0], current[0])
        authority()
        assert hashlib.sha256(stable.read_bytes()).digest() == old_hash
        assert retained[2].read_text().splitlines() == [retained[1]]
        print("PLANNED READER", attempt, "six exact first receipts ms", durations,
              "last phase", phases[-1], "one effect, writer unchanged", flush=True)

    if not writer_first and not candidate_reader:
        writer_exercise(root, stack, recovery, processes, configs, nodes, candidate, previous,
                        launch, stop, owner, auth_state, source, namespaces, retained, mesh, gate, settings,
                        ingress_started=True)
