#!/usr/bin/env python3
"""Isolated real-process quorum probe; this is not production acceptance.

The default CI entry runs the owner-local voter matrix in its isolated container.
The pre-existing replicated-quorum probes are available with --legacy-shared-probe
or --immediate-auth.
"""
import argparse
import asyncio
import base64
from contextlib import ExitStack
import datetime as dt
import hashlib
import http.client
import http.server
import json
import os
from pathlib import Path
import pwd
import secrets
import signal
import socket
import sqlite3
import ssl
import subprocess
import sys
import tempfile
import threading
import time
import traceback
import urllib.error
import urllib.parse
import urllib.request

from cryptography import x509
from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import ec
from cryptography.x509.oid import ExtendedKeyUsageOID, NameOID

parser = argparse.ArgumentParser(description=__doc__)
parser.add_argument("node_binary", type=Path)
parser.add_argument("private_tmp", type=Path)
mode = parser.add_mutually_exclusive_group()
mode.add_argument("--secret-handoff", action="store_true", help="verify follower ingress, leader browser entry and use on an enrolled executor")
mode.add_argument("--immediate-auth", action="store_true")
mode.add_argument("--legacy-shared-probe", action="store_true")
mode.add_argument("--command-isolation", action="store_true", help="check replicated voters for queued executable input")
mode.add_argument("--owner-local-receipt-probe", action="store_true")
mode.add_argument("--case", choices=("outages", "fencing", "storage", "dispatch-capacity"),
                  help="run one part of the default voter matrix")
parser.add_argument("--shell-binary", type=Path, help="standalone ShellMCP for the voter matrix")
parser.add_argument("--additional-member-fixture", action="store_true", help="use a fourth enrolled ordinary Node for the owner-local in-flight command")
parser.add_argument("--hold-executor-claim", action="store_true",
                    help="hold the enrolled executor's on-disk journal lock across the original dispatch")
parser.add_argument("--freeze-owner", action="store_true", help="keep the failed issuer TCP listener open while its process is stopped")
parser.add_argument("--secret-receipt-fixture", action="store_true", help="use a synthetic one-time secret input in the running task")
parser.add_argument("--legacy-executor-binary", type=Path, help="use an unmodified older Node as the fourth executor")
options = parser.parse_args()
if options.hold_executor_claim and (not options.additional_member_fixture or options.legacy_executor_binary):
    parser.error("claim contention requires the candidate as the fourth enrolled executor")
if options.legacy_executor_binary and not (options.secret_receipt_fixture and options.additional_member_fixture):
    parser.error("legacy executor verification requires both the member and secret receipt fixtures")
if (options.additional_member_fixture or options.secret_receipt_fixture or options.freeze_owner) and not options.owner_local_receipt_probe:
    parser.error("optional receipt fixtures require the owner-local receipt probe")
member_matrix = not (options.command_isolation or options.secret_handoff or options.legacy_shared_probe or options.immediate_auth or options.owner_local_receipt_probe)
BINARY = options.node_binary.resolve(strict=True)
BASE = options.private_tmp.resolve()
BASE.mkdir(parents=True, exist_ok=True)
ROOT = Path(tempfile.mkdtemp(prefix="real-quorum-", dir=BASE))
os.chmod(ROOT, 0o700)
NOW = dt.datetime.now(dt.timezone.utc)
password = secrets.token_urlsafe(32)
signer = secrets.token_urlsafe(32)
nodes = []
proxies = []
used_ports = set()


def private(path, data):
    path.write_bytes(data)
    path.chmod(0o600)


def port():
    while True:
        with socket.socket() as sock:
            sock.bind(("127.0.0.1", 0))
            chosen = sock.getsockname()[1]
        if chosen not in used_ports:
            used_ports.add(chosen)
            return chosen


def cert(name, ca_key, ca):
    key = ec.generate_private_key(ec.SECP256R1())
    subject = x509.Name([x509.NameAttribute(NameOID.COMMON_NAME, name)])
    certificate = (x509.CertificateBuilder().subject_name(subject).issuer_name(ca.subject)
        .public_key(key.public_key()).serial_number(x509.random_serial_number())
        .not_valid_before(NOW - dt.timedelta(minutes=2)).not_valid_after(NOW + dt.timedelta(hours=2))
        .add_extension(x509.SubjectAlternativeName([x509.DNSName(name), x509.DNSName("localhost")]), critical=False)
        .add_extension(x509.ExtendedKeyUsage([ExtendedKeyUsageOID.SERVER_AUTH, ExtendedKeyUsageOID.CLIENT_AUTH]), critical=False)
        .sign(ca_key, hashes.SHA256()))
    crt, pem = ROOT / (name + ".crt"), ROOT / (name + ".key")
    private(crt, certificate.public_bytes(serialization.Encoding.PEM))
    private(pem, key.private_bytes(serialization.Encoding.PEM, serialization.PrivateFormat.PKCS8, serialization.NoEncryption()))
    return crt, pem


def request(index, path, body=None, token=None, form=None, basic=None, *, method=None, extra_headers=None):
    headers = {"Content-Type": "application/json", "Accept": "application/json, text/event-stream"}
    headers.update(extra_headers or {})
    data = None if body is None else json.dumps(body).encode()
    if form is not None:
        data = urllib.parse.urlencode(form).encode()
        headers["Content-Type"] = "application/x-www-form-urlencoded"
    if token:
        headers["Authorization"] = "Bearer " + token
    if basic:
        headers["Authorization"] = "Basic " + base64.b64encode((':'.join(basic)).encode()).decode()
    connection = http.client.HTTPConnection("127.0.0.1", nodes[index]["http"], timeout=45)
    connection.request(method or ("POST" if data is not None else "GET"), path, body=data, headers=headers)
    response = connection.getresponse()
    raw = response.read()
    headers = dict(response.getheaders())
    try:
        value = json.loads(raw) if raw else None
    except json.JSONDecodeError:
        value = None
    connection.close()
    return response.status, value, headers


def start(i):
    node = nodes[i]
    node["log"] = (node["dir"] / "runtime.log").open("ab")
    node["proc"] = subprocess.Popen([str(node.get("binary", BINARY))], cwd=node["dir"], env=node["env"], stdout=node["log"],
                                    stderr=node["log"], group=node.get("group"))


def stop(i, *, crash=False):
    node = nodes[i]
    process = node.get("proc")
    if process and process.poll() is None:
        if node.pop("frozen", False):
            process.send_signal(signal.SIGCONT)
        if crash:
            process.kill()
        else:
            process.terminate()
        try:
            process.wait(timeout=12)
        except subprocess.TimeoutExpired:
            process.kill()
            process.wait()
    if node.get("log"):
        node["log"].close()
        node["log"] = None


def wait_for(label, check, seconds=45):
    deadline = time.monotonic() + seconds
    last = None
    while time.monotonic() < deadline:
        for node in nodes:
            process = node.get("proc")
            if process and node.get("log") and process.poll() is not None:
                raise RuntimeError(f"{node['dir'].name} exited with code {process.returncode}")
        try:
            last = check()
            if last:
                print(label, "ok", flush=True)
                return last
        except (OSError, ValueError, KeyError, http.client.HTTPException):
            pass
        time.sleep(.25)
    raise RuntimeError(label + " did not become ready")


def health(i):
    status, data, _ = request(i, "/healthz")
    return data if status == 200 else None


def rpc(i, token, method, params):
    return request(i, "/mcp", {"jsonrpc": "2.0", "id": 1, "method": method, "params": params}, token)


def start_tls_ingress(i):
    node = nodes[i]
    class Proxy(http.server.BaseHTTPRequestHandler):
        def log_message(self, *_):
            pass

        def forward(self):
            try:
                size = int(self.headers.get("Content-Length", "0"))
                data = self.rfile.read(size) if size else None
                headers = {k: v for k, v in self.headers.items() if k.lower() not in {"connection", "host", "transfer-encoding"}}
                headers["Host"] = f"localhost:{node['public']}"
                conn = http.client.HTTPConnection("127.0.0.1", node["http"], timeout=8)
                conn.request(self.command, self.path, body=data, headers=headers)
                response = conn.getresponse()
                body = response.read()
                self.send_response(response.status)
                for key, value in response.getheaders():
                    if key.lower() not in {"connection", "transfer-encoding", "content-length"}:
                        self.send_header(key, value)
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)
                conn.close()
            except (OSError, http.client.HTTPException):
                self.send_error(502)

        do_GET = forward
        do_POST = forward
    server = http.server.ThreadingHTTPServer(("127.0.0.1", node["public"]), Proxy)
    context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    context.load_cert_chain(node["cert"], node["cert_key"])
    server.socket = context.wrap_socket(server.socket, server_side=True)
    threading.Thread(target=server.serve_forever, daemon=True).start()
    proxies.append(server)


def oauth_client(callback, resource, name, *, bind_profile=False):
    status, registration, _ = request(0, "/register", {"redirect_uris": [callback], "client_name": name})
    assert status == 201, f"register HTTP {status}"
    basic = (registration["client_id"], registration["client_secret"])
    if bind_profile:
        profile = {"id": "other-client", "access_mode": "full", "approval_mode": "unrestricted",
                   "allowed_targets": ["*"], "allowed_tools": ["*"]}
        status, created, _ = request(0, "/admin/api/access-profiles/other-client", profile, nodes[0]["env"]["CTL_TOKEN"],
                               method="PUT", extra_headers={"If-Match": "*"})
        assert status == 200, f"create ACL profile HTTP {status}"
        status, _, _ = request(0, "/admin/api/client-bindings/" + basic[0], {"profile_id": profile["id"]},
                               nodes[0]["env"]["CTL_TOKEN"], method="PUT")
        assert status == 428, f"unconfirmed OAuth binding HTTP {status}"
        status, inventory, _ = request(0, "/admin/api/clients", token=nodes[0]["env"]["CTL_TOKEN"])
        assert status == 200, f"OAuth inventory HTTP {status}"
        record, = [client for client in inventory["clients"] if client["id"] == basic[0]]
        status, _, _ = request(0, "/admin/api/client-bindings/" + basic[0], {"profile_id": profile["id"], "profile_version": created["version"], "binding_revision": record["binding_revision"], "confirm": True},
                               nodes[0]["env"]["CTL_TOKEN"], method="PUT")
        assert status == 200, f"bind second OAuth client HTTP {status}"
    verifier = secrets.token_urlsafe(48)
    challenge = base64.urlsafe_b64encode(hashlib.sha256(verifier.encode()).digest()).decode().rstrip("=")
    for attempt in range(5):
        status, _, headers = request(0, "/oauth/authorize", form={"client_id": basic[0], "redirect_uri": callback,
            "resource": resource, "scope": "gptadmin.read gptadmin.exec offline_access", "password": password,
            "code_challenge": challenge, "code_challenge_method": "S256"})
        if status == 302:
            break
        time.sleep(0.2 * (attempt + 1))
    assert status == 302, f"authorize HTTP {status}"
    code = urllib.parse.parse_qs(urllib.parse.urlparse(headers["Location"]).query)["code"][0]
    status, oauth, _ = request(0, "/oauth/token", form={"grant_type": "authorization_code", "code": code,
        "redirect_uri": callback, "resource": resource, "code_verifier": verifier}, basic=basic)
    assert status == 200 and oauth.get("refresh_token"), f"OAuth exchange HTTP {status}"
    return basic, oauth


def command_isolation():
    ctl = nodes[0]["env"]["CTL_TOKEN"]
    relay = nodes[0]["env"]["MCP_RELAY_AGENT_TOKEN"]
    status, _, _ = request(0, "/mcp-relay/register", {"agent_id": "demo", "name": "Demo",
                            "capabilities": ["tools/list", "tools/call"]}, relay)
    assert status == 200, f"relay registration HTTP {status}"
    marker = secrets.token_hex(16)
    cmd = f"printf {marker} > isolation-proof"
    jobs = {}
    # Keep one executor from consuming the offer until the other voter applies it.
    nodes[1]["proc"].send_signal(signal.SIGSTOP)
    try:
        # A long poll opened before SIGSTOP can still receive one response.
        status, warmup, _ = request(0, "/mcp-relay/shell_exec", {
            "target": "shell:node1", "cmd": "true", "background": True}, ctl)
        assert status == 200 and warmup.get("job_id"), f"warmup HTTP {status}"
        for path, body in [
            ("/mcp-relay/shell_exec", {"target": "shell:node1", "cmd": cmd}),
            ("/mcp-relay/call", {"target": "shell:node1", "tool": "shell_exec", "args": {"cmd": cmd}}),
            ("/mcp-relay/call", {"target": "file:node1", "tool": "system_inspect",
                                 "args": {"action": "list_directory", "path": marker}}),
            ("/mcp-relay/call", {"target": "control:node1", "tool": "mcp_tools", "args": {"ref": marker}}),
            ("/mcp-relay/call_mcp_tool", {"target": "demo", "tool": "ping", "args": {"query": marker}}),
        ]:
            body["background"] = True
            status, reply, _ = request(0, path, body, ctl)
            if status == 428 and reply.get("executed") is False and reply.get("context"):
                body["context"] = reply["context"]
                status, reply, _ = request(0, path, body, ctl)
            assert status == 200 and reply.get("job_id"), (path, status, str(reply)[:180])
            jobs[path + " → " + body["target"]] = reply["job_id"]
        path = "/server/shell-node1/mcp"
        params = {"name": "shell_exec", "arguments": {"cmd": cmd + f"; printf x >> history-effect; printf {marker}"}, "_meta": {
            "com.gptadmin/idempotencyKey": "isolation-" + marker,
            "io.modelcontextprotocol/clientCapabilities": {"extensions": {"io.modelcontextprotocol/tasks": {}}}}}
        status, reply, _ = request(0, path, {"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": params}, ctl)
        task = (reply or {}).get("result", {})
        assert status == 200 and task.get("taskId"), (path, status, str(reply)[:180])
        jobs[path] = task["taskId"]
        def copies(index):
            with sqlite3.connect(f"file:{nodes[index]['dir']}/tasks_state.sqlite?mode=ro", uri=True) as db:
                records = dict(db.execute("SELECT key,payload FROM task_records WHERE kind IN ('shell','relay')"))
                copies = [path for path, key in jobs.items() if key in records or any(marker in str(raw) for raw in records.values())]
                if db.execute("SELECT count(*) FROM task_requests WHERE instr(key, ?) OR job_id=?", (marker, task["taskId"])).fetchone()[0]:
                    copies.append("operation key or response")
                return copies
        queued = [copies(i) for i in (0, 2)]
    finally:
        nodes[1]["proc"].send_signal(signal.SIGCONT)
    status, offer, _ = request(0, "/mcp-relay/poll/demo?timeout=1", token=relay)
    assert status == 200 and marker in json.dumps(offer), "relay lost original arguments"
    proof = nodes[1]["dir"] / "isolation-proof"
    wait_for("original executor received command", lambda: proof.exists() and proof.read_text() == marker)
    effect = nodes[1]["dir"] / "history-effect"
    def receipt(index):
        status, reply, _ = request(index, path, {"jsonrpc": "2.0", "id": 2, "method": "tasks/get",
            "params": {"taskId": task["taskId"], "_meta": params["_meta"]}}, nodes[index]["env"]["CTL_TOKEN"])
        value = (reply or {}).get("result", {})
        if status == 503 and (reply or {}).get("code") in ("quorum_replica_not_ready", "quorum_authority_not_ready"):
            return False
        if status != 200 or (reply or {}).get("error"):
            raise AssertionError((index, status, str(reply)[:300]))
        return value.get("status") == "completed" and marker in json.dumps(value)
    wait_for("original authorized receipt", lambda: receipt(0))
    completed = [copies(i) for i in (0, 2)]
    assert not any(queued + completed), f"Server task copies (writer, follower): queued={queued}, after execution={completed}"
    stop(0)
    successor = wait_for("successor", lambda: next((i for i in (1, 2) if health(i)), None), 90)
    wait_for("authorized Client receipt through successor", lambda: receipt(successor))
    assert effect.read_text() == "x" and not copies(successor), "replay or Server copy after election"


def main(services):
    edge_port = port()
    issuer = f"https://localhost:{edge_port}" if (member_matrix or options.secret_handoff) else "https://quorum-test.invalid"
    resource = issuer + "/mcp"
    shell_token = secrets.token_urlsafe(32)
    ca_key = ec.generate_private_key(ec.SECP256R1())
    subject = x509.Name([x509.NameAttribute(NameOID.COMMON_NAME, "GPTAdmin isolated quorum CA")])
    ca = (x509.CertificateBuilder().subject_name(subject).issuer_name(subject).public_key(ca_key.public_key())
        .serial_number(x509.random_serial_number()).not_valid_before(NOW - dt.timedelta(minutes=2))
        .not_valid_after(NOW + dt.timedelta(hours=2)).add_extension(x509.BasicConstraints(ca=True, path_length=None), critical=True)
        .add_extension(x509.KeyUsage(False, False, False, False, False, True, True, False, False), critical=True)
        .sign(ca_key, hashes.SHA256()))
    ca_path = ROOT / "ca.pem"
    private(ca_path, ca.public_bytes(serialization.Encoding.PEM))
    state_key = ROOT / "state.key"
    private(state_key, secrets.token_bytes(32))
    fixture_count = 4 if options.additional_member_fixture or options.secret_handoff else 3
    for i in range(fixture_count):
        directory = ROOT / f"node{i}"
        directory.mkdir(mode=0o700)
        crt, key = cert(f"node{i}.test", ca_key, ca)
        env = dict(PATH=os.environ["PATH"], HOME=str(directory), GPTADMIN_HOME=str(directory))
        env.update(GPTADMIN_CONFIG_DIR=str(directory), GPTADMIN_ROOT=str(directory), GPTADMIN_ENV_FILE=str(directory / "missing.env"),
            GPTADMIN_HUB_HOST="127.0.0.1", GPTADMIN_HUB_PORT=str(port()), GPTADMIN_MESH_MODE="raft", CTL_TOKEN=secrets.token_urlsafe(32),
            SHELL_TOKEN=shell_token, OAUTH_CLIENT_SECRET=signer, ADMIN_PASSWORD=password,
            MCP_RELAY_AGENT_TOKEN=secrets.token_urlsafe(32), PUBLIC_ORIGIN=issuer, MCP_RESOURCE=resource,
            GPTADMIN_OAUTH_ALLOWED_REDIRECTS=json.dumps(["https://legacy.example/oauth/callback"]),
            GPTADMIN_AUTH_MODE="writer" if i == 0 else "reader", SHELL_NAME=f"node{i}",
            SHELL_IDENTITY_DIR=str(directory), SHELL_SPOOL_DIR=str(directory / "spool"),
            SHELL_OUTBOX_DIR=str(directory / "spool/outbox"), SHELL_DEFAULT_CWD=str(directory),
            SHELL_DEFAULT_USER=pwd.getpwuid(os.getuid()).pw_name,
            SHELL_DEFAULT_HOME=str(directory), SHELLMCP_MCP_CONFIG=str(directory / "no-child.json"),
            HUB_URL="http://127.0.0.1:1", SHELLMCP_SELF_REPAIR_DISABLE="1", NO_PROXY="*", SSL_CERT_FILE=str(ca_path),
            GPTADMIN_NODE_HEARTBEAT_INTERVAL_S="1")
        nodes.append({"dir": directory, "http": int(env["GPTADMIN_HUB_PORT"]), "raft": port(), "private": port(), "public": edge_port if options.secret_handoff and i == 0 else port(),
            "key": secrets.token_hex(32), "cert": crt, "cert_key": key, "env": env})
        if options.secret_handoff:
            env["GPTADMIN_PUBLIC_DIR"] = str(Path(__file__).resolve().parents[3] / "public")
        if i == 3 and options.legacy_executor_binary:
            nodes[i]["binary"] = options.legacy_executor_binary.resolve(strict=True)
        physical_host = f"node{i}.test" if member_matrix else "localhost"
        env["GPTADMIN_NODE_PUBLIC_URL"] = f"https://{physical_host}:{nodes[i]['public']}"
        if member_matrix:
            if options.case == "outages" and i == 2:
                env["GPTADMIN_READER_OFFLINE_SHARED_SIGNER"] = "1"
            nodes[i]["group"] = 31000 + i  # identifies this voter's sockets in the isolated netns
            env["QUEUE_LONG_POLL_TIMEOUT_S"] = "3"
            env["MCP_RELAY_POLL_MAX_TIMEOUT"] = "5"
            (directory / "executor-name").write_text(f"node{i}")
    if member_matrix:
        import quorum_matrix as matrix
        services.enter_context(matrix.member_tls(ROOT, nodes))
    else:
        for i in range(fixture_count):
            start_tls_ingress(i)
    start(0)
    wait_for("ordinary writer", lambda: health(0))
    writer_id = json.loads((nodes[0]["dir"] / "shellmcp_identity.json").read_text())["server_id"]
    nodes[0]["id"] = writer_id
    callback = "http://127.0.0.1:49173/callback/quorum"
    basic, oauth = oauth_client(callback, resource, "quorum-probe")
    if member_matrix or options.owner_local_receipt_probe:
        _, outsider = oauth_client(callback, resource, "quorum-other-caller", bind_profile=True)
    if member_matrix:
        history = asyncio.run(matrix.seed_history(nodes[0], oauth["access_token"]))
    def enroll(name, identity, key, public_url, local_id=""):
        status, grant, _ = request(0, "/admin/api/nodes/grant", {"name": name, "ttl_minutes": 30}, nodes[0]["env"]["CTL_TOKEN"])
        assert status == 200, f"grant HTTP {status}"
        status, joined, _ = request(0, "/admin/api/nodes/join", {"node_id": identity, "node_key": key,
            "name": name, "local_id": local_id, "endpoints": [public_url],
            "capabilities": ["ingress", "executor", "replica"]}, grant["grant"])
        assert status == 200, f"join HTTP {status}"
        return joined

    if member_matrix:
        # An upgraded installation can have a disabled enrollment with the name of its replacement.
        retired_id, retired_key = secrets.token_hex(16), secrets.token_hex(32)
        enroll("shell:node2", retired_id, retired_key, nodes[2]["env"]["GPTADMIN_NODE_PUBLIC_URL"])
        status, retired, _ = request(0, "/admin/api/nodes/disable", {"node_id": retired_id}, nodes[0]["env"]["CTL_TOKEN"])
        assert status == 200 and retired["state"] == "disabled", f"retire previous node2 enrollment HTTP {status}"
    for i in range(1, fixture_count):
        node = nodes[i]
        node["id"] = secrets.token_hex(16)
        name = f"shell:node{i}"
        identity = {"schema": "gptadmin.node-identity/v1", "node_id": node["id"], "node_key": node["key"],
            "created": NOW.isoformat(), "writer_url": nodes[0]["env"]["GPTADMIN_NODE_PUBLIC_URL"], "writer_id": writer_id}
        private(node["dir"] / "node-identity.json", json.dumps(identity).encode())
        node["env"]["GPTADMIN_AUTH_SOURCE_ID"] = writer_id
        start(i)
        wait_for(f"reader {i} health", lambda i=i: health(i))
        # Bind the grant to the actual embedded executor; its signed identity survives promotion.
        local = json.loads((node["dir"] / "shellmcp_identity.json").read_text())
        enroll(name, node["id"], node["key"], node["env"]["GPTADMIN_NODE_PUBLIC_URL"], local["server_id"])
    def members_ready():
        status, data, _ = request(0, "/admin/api/nodes", token=nodes[0]["env"]["CTL_TOKEN"])
        return status == 200 and all(any(n.get("node_id") == nodes[i]["id"] and n.get("state") == "ready" for n in data.get("nodes", [])) for i in range(1, fixture_count))
    wait_for("readers enrolled and synced", members_ready, 90)
    for i in range(fixture_count):
        stop(i)
    if options.owner_local_receipt_probe or options.command_isolation:
        # Historical fixtures exist before this opt-in is installed.
        prefix = "ot1." + base64.urlsafe_b64encode(writer_id.encode()).decode().rstrip("=") + "."
        historic_id, consumed_id = prefix + "historical", prefix + "acknowledged"
        # Match the submitting fixture grant, not just its application registration.
        claims = json.loads(base64.urlsafe_b64decode(oauth["access_token"].split(".")[1] + "=="))
        caller = {"client_id": basic[0], "subject": claims["sub"], "connection_id": claims["connection_id"]}
        with sqlite3.connect(nodes[0]["dir"] / "tasks_state.sqlite") as db:
            for task_id in (historic_id, consumed_id):
                done = time.time() - 12
                body = {"id": task_id, "caller": caller, "tool_name": "shell_exec", "server": "node0", "created_at": done - 2,
                        "started_at": done - 1, "completed_at": done, "status": "completed",
                        "result": {"stdout": "previously-retained-fixture", "returncode": 0}}
                db.execute("INSERT INTO task_records(kind,key,updated,done,payload,revision) VALUES(?,?,?,?,?,?)",
                           ("shell", task_id, done, done, json.dumps(body).encode(), 1))
    peers = [{"id": n["id"], "address": f"127.0.0.1:{n['raft']}", "server_name": f"node{i}.test",
        "hub_url": n["env"]["GPTADMIN_NODE_PUBLIC_URL"],
        "internal_hub_url": f"https://127.0.0.1:{n['private']}",
        "node_key_sha256": hashlib.sha256(n["key"].encode()).hexdigest(), "failure_domain": f"host{i}"} for i, n in enumerate(nodes[:3])]
    for i, n in enumerate(nodes[:3]):
        config = {"cluster_id": "isolated-probe", "node_id": n["id"], "bootstrapper_id": writer_id,
            "node_key": n["key"], "bind_address": peers[i]["address"], "advertise": peers[i]["address"],
            "data_dir": str(n["dir"] / "raft"), "tls_cert_file": str(n["cert"]), "tls_key_file": str(n["cert_key"]),
            "tls_ca_file": str(ca_path), "state_key_file": str(state_key), "external_snapshot_max_bytes": 67108864,
            "external_snapshot_free_reserve_bytes": 1048576, "peers": peers, "bootstrap": i == 0,
            # Exercise the real Raft snapshot path sooner, retaining its production
            # 1024-entry threshold, 2048 trailing logs and the full control workload.
            "snapshot_interval": 1000000000}
        if options.owner_local_receipt_probe or options.secret_handoff:
            config["mode"] = "owner_local"
            n["env"]["GPTADMIN_RECEIPT_COPY_GENERATION"] = "isolated-receipt-fixture"
        elif not member_matrix:
            config["mode"] = "replicated"
        config_path = n["dir"] / "quorum.json"
        private(config_path, json.dumps(config).encode())
        n["env"]["GPTADMIN_QUORUM_CONFIG_FILE"] = str(config_path)
        n["env"]["GPTADMIN_NODE_PUBLIC_URL"] = peers[i]["hub_url"]
    start(0)
    def bootstrap_ready():
        status, data, _ = request(0, "/healthz")
        return status == 503 and data and data.get("replica_ready") and data.get("voter_count") == 1
    wait_for("bootstrap authority without other voters", bootstrap_ready, 60)
    invalid_status, _, _ = request(0, "/admin/api/nodes/heartbeat", {"state": "ready", "snapshot_revision": 1}, "invalid-member-key")
    assert invalid_status in (401, 403, 503), f"unregistered heartbeat accepted HTTP {invalid_status}"
    registration_status, _, _ = request(0, "/register", {"redirect_uris": [callback]})
    assert registration_status == 503, f"client registration bypassed the voter gate HTTP {registration_status}"
    print("bootstrap rejects unregistered heartbeat and client registration", flush=True)
    for i in (1, 2):
        start(i)
    wait_for("three-voter leader ready", lambda: health(0), 90)
    if options.additional_member_fixture or options.secret_handoff:
        ordinary = nodes[3]
        path = ordinary["dir"] / "node-identity.json"
        identity = json.loads(path.read_text())
        identity["quorum_hubs"] = [p["hub_url"] for p in peers]
        private(path, json.dumps(identity).encode())
        start(3)
        print("started fourth ordinary Node with its enrolled member credential", flush=True)
    if member_matrix:
        status, _, _ = request(0, "/admin/api/nodes/heartbeat",
                               {"state": "ready", "snapshot_revision": 1}, retired_key)
        assert status in (401, 403), f"retired node2 credential returned HTTP {status}"
        drain = "/admin/api/node/drain"
        follower_token = nodes[1]["env"]["CTL_TOKEN"]
        # A request without the addressed voter's maintenance credential follows
        # the public routing path. Wait until the follower can reach the leader.
        wait_for("follower forwards authenticated admin reads", lambda:
                 request(1, "/admin/api/nodes", token=nodes[0]["env"]["CTL_TOKEN"])[0] == 200)
        status, _, _ = request(1, drain, {"action": "begin"}, "invalid-native-control-token")
        assert status in (401, 403), f"unauthorized follower drain HTTP {status}"
        status, local, _ = request(1, drain, {"action": "begin", "reason": "native maintenance"}, follower_token)
        assert status == 200 and local["draining"] and local["reason"] == "native maintenance", "follower drain failed"
        try:
            status, active, _ = request(0, drain, token=nodes[0]["env"]["CTL_TOKEN"])
            assert status == 200 and not active["draining"], "follower maintenance drained the leader"
        finally:
            status, local, _ = request(1, drain, {"action": "cancel"}, follower_token)
            assert status == 200 and not local["draining"], "follower drain did not clear"
    for i in range(1, fixture_count):
        target = f"shell:node{i}"
        identity = json.loads((nodes[i]["dir"] / "shellmcp_identity.json").read_text())
        def registration():
            status, response, _ = request(0, "/servers", token=nodes[0]["env"]["CTL_TOKEN"])
            if status == 200:
                return next((row for row in response["servers"] if row["server_id"] == target), None)
        # Approve the key produced by this real executor, never another registration with the same name.
        row = wait_for(f"registered {target}", registration, 60)
        assert all(row["meta"].get(key) == identity[key] for key in ("server_id", "fingerprint")), f"{target} identity differs"
        if row["meta"].get("approved") is True:
            continue
        assert row["status"] == "awaiting_approval", f"{target} cannot be approved from {row['status']}"
        approval = {"target": "hub", "tool": "approve_pending_server", "args": {"server_id": target}}
        status, response, _ = request(0, "/mcp-relay/call", approval, nodes[0]["env"]["CTL_TOKEN"])
        if status == 428 and response and response.get("executed") is False and response.get("context"):
            approval["context"] = response["context"]
            status, response, _ = request(0, "/mcp-relay/call", approval, nodes[0]["env"]["CTL_TOKEN"])
        assert status == 200 and response and not response.get("error"), f"approval failed for {target}: HTTP {status} {({k: (response or {}).get(k) for k in ('code', 'detail', 'executed')})}"
    if options.command_isolation:
        for i in range(3):
            with sqlite3.connect(f"file:{nodes[i]['dir']}/tasks_state.sqlite?mode=ro", uri=True) as db:
                count = db.execute("SELECT count(*) FROM task_records WHERE key IN (?,?)", (historic_id, consumed_id)).fetchone()[0]
                assert count == (2 if i == 0 else 0), ("legacy data deleted or copied during bootstrap", i, count)
        command_isolation()
        return
    if options.secret_handoff:
        import secret_handoff
        secret_handoff.verify(nodes, rpc, request, ca_path, oauth["access_token"])
        return
    if member_matrix and options.case == "outages":
        # Reach the active writer from a follower that also supports offline shell.
        follower_origin = f"https://localhost:{nodes[2]['public']}"
        command = matrix.Command(matrix.executor(nodes[0]), retry_unavailable=False)
        tls = ssl.create_default_context(cafile=str(ca_path))
        asyncio.run(command.submit(follower_origin, tls, oauth["access_token"]))
        command.check_owner(nodes[0])
    if member_matrix:
        shell = (options.shell_binary or BINARY.with_name("gptadmin-shellmcp")).resolve(strict=True)
        edge_cert, edge_key = cert("localhost", ca_key, ca)
        asyncio.run(matrix.run(ROOT, nodes, start, stop, request, issuer, ca_path, edge_cert, edge_key,
                               oauth["access_token"], outsider["access_token"], shell, history, options.case))
        return
    init = {"protocolVersion": "2025-03-26", "capabilities": {}, "clientInfo": {"name": "quorum-probe", "version": "1"}}
    status, response, _ = rpc(0, oauth["access_token"], "initialize", init)
    assert status == 200 and response and "result" in response, f"initial OAuth initialize HTTP {status}"
    print("OAuth client before leader loss ok", flush=True)
    status, found, _ = rpc(0, oauth["access_token"], "tools/call", {"name": "search", "arguments": {"query": "shell_exec", "target": "shell:node0", "limit": 5}})
    assert status == 200 and found and "result" in found, "initial command discovery failed"
    search = found["result"].get("structuredContent", {})
    before_args = {"code": "return await mcp.tasks.start('shell:node0', 'shell_exec', {cmd:\"printf 'once\\n' >> once.txt; printf quorum-before\"});"}
    if search.get("context"):
        before_args["context"] = search["context"]
    status, before, _ = rpc(0, oauth["access_token"], "tools/call", {"name": "exec", "arguments": before_args})
    assert status == 200 and before and "result" in before, "initial command request failed"
    before_detail = before["result"].get("structuredContent", {})
    if before_detail.get("status") == "failed" and before_detail.get("executed") is False and before_detail.get("context"):
        before_args["context"] = before_detail["context"]
        status, before, _ = rpc(0, oauth["access_token"], "tools/call", {"name": "exec", "arguments": before_args})
        assert status == 200 and before and "result" in before, "initial unexecuted command retry failed"
        before_detail = before["result"].get("structuredContent", {})
    before_job = (before_detail.get("result") or {}).get("taskId") or before_detail.get("error", {}).get("receipt", {}).get("job_id")
    if before_job:
        deadline = time.monotonic() + 60
        while time.monotonic() < deadline:
            status, response, _ = rpc(0, oauth["access_token"], "tools/call", {"name": "job", "arguments": {"id": before_job, "owner_target": "shell:node0"}})
            if status == 200 and response and "result" in response:
                item = response["result"].get("structuredContent", {})
                if item.get("status") == "completed":
                    before_detail = item
                    break
                if item.get("status") in ("failed", "cancelled"):
                    raise RuntimeError("the initial command ended with " + item["status"])
            time.sleep(1)
    assert before_detail.get("status") == "completed" and "quorum-before" in json.dumps(before_detail), "initial command was not confirmed"
    assert before_job and (nodes[0]["dir"] / "once.txt").read_text().splitlines() == ["once"], "initial command receipt or side effect missing"

    def no_server_copy(task_id):
        for node in nodes[:3]:
            with sqlite3.connect((node["dir"] / "tasks_state.sqlite").as_uri() + "?mode=ro", uri=True) as db:
                assert not db.execute("SELECT 1 FROM task_records WHERE key=?", (task_id,)).fetchone()
                for table in ("task_terminal_copies", "task_terminal_dispatch"):
                    if db.execute("SELECT 1 FROM sqlite_master WHERE type='table' AND name=?", (table,)).fetchone():
                        assert not db.execute(f"SELECT 1 FROM {table} WHERE id=?", (task_id,)).fetchone()

    no_server_copy(before_job)
    if options.owner_local_receipt_probe:
        ids = sorted(n["id"] for n in nodes[:3])
        backup_id = ids[(ids.index(nodes[0]["id"]) + 1) % len(ids)]
        backup = next(n for n in nodes if n["id"] == backup_id)
        def stored(task_id):
            try:
                with sqlite3.connect((backup["dir"] / "tasks_state.sqlite").as_uri() + "?mode=ro", uri=True) as db:
                    return db.execute("SELECT body IS NOT NULL FROM task_terminal_copies WHERE generation=? AND id=?",
                                      ("isolated-receipt-fixture", task_id)).fetchone() == (1,)
            except sqlite3.OperationalError:
                return False
        assert not stored(historic_id) and not stored(consumed_id), "ADR 0005 forbids historical backfill"
        status, acked, _ = request(0, "/mcp-relay/get_mcp_job/" + consumed_id + "?ack=true",
                                   token=nodes[0]["env"]["CTL_TOKEN"])
        assert status == 200 and "previously-retained-fixture" in json.dumps(acked), (status, acked)
        assert not stored(consumed_id), "destructive ACK left readable copy"
    if options.owner_local_receipt_probe:
        import owner_content_probe
        content_ids = owner_content_probe.prepare(rpc, nodes, 0, oauth["access_token"], wait_for)
    ongoing = None
    expected_output = "across-election"
    secret_value = None
    if options.owner_local_receipt_probe:
        backup_index = nodes.index(backup)
        running_index = backup_index if os.environ.get("GPTADMIN_TEST_EXECUTOR_ON_RECEIPT_COPY") == "1" else 3 - backup_index
        if options.additional_member_fixture:
            running_index = 3
        # Keep the real executor running after we remove its issuing Hub.
        # Writing the marker precedes the gate so a duplicate is observable.
        command = {"cmd": "echo once >> running-effects; while [ ! -f release-running ]; do sleep 0.2; done; printf across-election",
                   "timeout": 120}
        if options.secret_receipt_fixture:
            env_name = "COPY_TEST_VALUE"
            status, requested, _ = rpc(0, oauth["access_token"], "tools/call", {"name": "secret_request", "arguments": {"label": "ephemeral receipt fixture", "env_name": env_name}})
            info = (requested.get("result") or {}).get("structuredContent") or {}
            if not info and (requested.get("result") or {}).get("content"):
                info = json.loads(requested["result"]["content"][0]["text"])
            assert status == 200 and info.get("secret_ref") and info.get("input_url"), ("could not create fixture secret", list(info))
            secret_value = secrets.token_urlsafe(30)
            status, _, _ = request(0, urllib.parse.urlparse(info["input_url"]).path, form={"value": secret_value})
            assert status == 200, "one-time secret fixture input failed"
            command["cmd"] += """; printf ' %s' "$COPY_TEST_VALUE" """
            command["secret_env"] = {env_name: info["secret_ref"]}
            expected_output += " ***"
        params = {"code": f"const t=await mcp.tasks.start('shell:node{running_index}','shell_exec'," + json.dumps(command)
                  + ",{idempotency_key:'long-quorum-fixture'}); return {id:t.taskId};"}
        if search.get("context"):
            params["context"] = search["context"]
        if options.hold_executor_claim:
            import fcntl
            journal = nodes[running_index]["dir"] / "shellmcp-dispatch"
            journal.mkdir(mode=0o700, exist_ok=True)
            held_claim = services.enter_context((journal / "claims.lock").open("a+b"))
            fcntl.flock(held_claim, fcntl.LOCK_EX)
        def submit():
            return rpc(0, oauth["access_token"], "tools/call", {"name": "exec", "arguments": params})
        status, answer, _ = submit()
        detail = (answer.get("result") or {}).get("structuredContent") or {}
        if detail.get("executed") is False and detail.get("context"):
            params["context"] = detail["context"]
            status, answer, _ = submit()
            detail = (answer.get("result") or {}).get("structuredContent") or {}
        ongoing = (detail.get("result") or {}).get("id")
        assert status == 200 and isinstance(ongoing, str) and ongoing.startswith("ot1."), "no original running task handle"

        def current_route():
            code, page, _ = request(0, "/admin/api/jobs?view=compact&task_id=" + ongoing, token=nodes[0]["env"]["CTL_TOKEN"])
            assert code == 200, f"active route HTTP {code}"
            return next((row for row in page["tasks"] if row["task_id"] == ongoing), {})

        if options.hold_executor_claim:
            def leased():
                row = current_route()
                return row.get("status") == "running" and row.get("started_at")
            started_at = wait_for("original issuer shows a running route", leased, 60)
            no_server_copy(ongoing)
            time.sleep(2.5)
            assert not (nodes[running_index]["dir"] / "running-effects").exists(), "effect preceded durable claim"
            digest = hashlib.sha256(ongoing.encode()).hexdigest()
            bucket = journal / (digest[:2] + ".v2")
            assert not bucket.exists() or digest not in json.loads(bucket.read_bytes())["claims"], "lock was bypassed"
            fcntl.flock(held_claim, fcntl.LOCK_UN)
            print(f"original executor claim released {time.time()-started_at:.3f}s after the authenticated lease", flush=True)
        if options.legacy_executor_binary:
            def old_refused_lease():
                no_server_copy(ongoing)
                return current_route().get("status") == "queued" and not (nodes[running_index]["dir"] / "running-effects").exists()
            assert old_refused_lease()
            # An ordinary job behind the gated job proves the exact legacy
            # process completed a real queue poll without starting secret work.
            ordinary = {"code": "const t=await mcp.tasks.start('shell:node3','shell_exec',{cmd:'printf ready > ordinary-after-secret'}); return {id:t.taskId};"}
            if search.get("context"):
                ordinary["context"] = search["context"]
            for _ in range(2):
                status, response, _ = rpc(0, oauth["access_token"], "tools/call", {"name": "exec", "arguments": ordinary})
                details = (response.get("result") or {}).get("structuredContent") or {}
                if details.get("executed") is False and details.get("context"):
                    ordinary["context"] = details["context"]
                    continue
                break
            assert status == 200 and (details.get("result") or {}).get("id"), "missing ordinary task handle"
            wait_for("legacy executor ran following ordinary command", lambda: (nodes[running_index]["dir"] / "ordinary-after-secret").is_file(), 60)
            assert old_refused_lease()
            no_server_copy(ongoing)
            print("unmodified legacy executor ran ordinary work, protected task remained queued with zero grants", flush=True)
            stop(running_index)
            nodes[running_index]["binary"] = BINARY
            start(running_index)
        wait_for("one real dispatch before issuer outage", lambda: (nodes[running_index]["dir"] / "running-effects").exists())
    if options.freeze_owner:
        nodes[0]["proc"].send_signal(signal.SIGSTOP)
        nodes[0]["frozen"] = True
    else:
        stop(0, crash=options.owner_local_receipt_probe)
    leader = wait_for("surviving leader ready", lambda: next((i for i in (1, 2) if health(i)), None), 90)
    if ongoing:
        if options.additional_member_fixture:
            path = "/admin/api/nodes/executor/queue/node3/result?" + urllib.parse.urlencode({"job_id": ongoing})
            status, _, _ = request(leader, path, {"id": ongoing, "result": {"stdout": "wrong-executor"}},
                                   token=nodes[2]["key"])
            assert status != 200, "a different enrolled member acknowledged the running command"
            no_server_copy(ongoing)
            print("different enrolled credential denied before legitimate result", flush=True)
        (nodes[running_index]["dir"] / "release-running").touch()
        opted = {"io.modelcontextprotocol/clientCapabilities": {"extensions": {"io.modelcontextprotocol/tasks": {}}}}
        def original_result():
            status, reply, _ = rpc(leader, oauth["access_token"], "tasks/get", {"taskId": ongoing, "_meta": opted})
            body = reply.get("result") or {}
            return status == 200 and body.get("status") == "completed" and expected_output in json.dumps(body) and (not secret_value or secret_value not in json.dumps(body))
        wait_for("completed output from still-stopped issuer via native tasks/get", original_result, 90)
        assert (nodes[running_index]["dir"] / "running-effects").read_text().splitlines() == ["once"], "running task replayed"
    if options.owner_local_receipt_probe:
        owner_content_probe.verify(rpc, leader, oauth["access_token"], outsider["access_token"], content_ids,
                                   response_budget=7 if options.freeze_owner else None)
        opt = {"io.modelcontextprotocol/clientCapabilities": {"extensions": {"io.modelcontextprotocol/tasks": {}}}}
        for method, params in (("tasks/get", {"taskId": before_job, "_meta": opt}),
                               ("tools/call", {"name": "job", "arguments": {"id": before_job, "owner_target": "shell:node0"}})):
            status, reply, _ = rpc(leader, oauth["access_token"], method, params)
            assert "owner_unavailable" in json.dumps(reply) and "quorum-before" not in json.dumps(reply), (method, reply)
            status, denied, _ = rpc(leader, outsider["access_token"], method, params)
            assert "quorum-before" not in json.dumps(denied), "foreign client could read an existing copy"
        for task_id in (historic_id, consumed_id):
            _, result, _ = rpc(leader, oauth["access_token"], "tasks/get", {"taskId": task_id, "_meta": opt})
            assert "previously-retained-fixture" not in json.dumps(result), "legacy history copied to voter"
        if options.freeze_owner:
            assert nodes[0]["frozen"] and nodes[0]["proc"].poll() is None
        else:
            assert nodes[0]["proc"].poll() is not None
        # History survives even if delivery has already been acknowledged.
        outbox = nodes[running_index]["dir"] / "spool" / "outbox"
        history_files = [outbox / "history" / (ongoing + ext) for ext in (".meta", ".result")]
        assert all(path.is_file() for path in history_files)
        no_server_copy(ongoing)
        if secret_value:
            for path in history_files + list(outbox.glob(ongoing + ".json")):
                data = path.read_bytes()
                assert secret_value.encode() not in data and base64.b64encode(secret_value.encode()) not in data, "unredacted fixture value found"
            print("redacted Client output verified with original issuer stopped", flush=True)
        if options.additional_member_fixture:
            member = nodes[3]
            def proofs_match():
                code, snapshot, _ = request(leader, "/admin/api/nodes/control-snapshot", token=member["key"])
                if code != 200 or snapshot["bundle"]["writer_id"] != writer_id:
                    return False
                code, proof, _ = request(leader, "/admin/api/nodes/bearer-admission",
                                         {"token": oauth["access_token"]}, member["key"])
                local = json.loads((member["dir"] / "auth-continuity/state.json").read_text())
                identity = json.loads((member["dir"] / "node-identity.json").read_text())
                drain_code, _, _ = request(3, "/admin/api/node/drain", {"action": "status"}, member["env"]["CTL_TOKEN"])
                return (code == 200 and drain_code == 200 and
                        proof["writer_id"] == identity["writer_id"] == local["writer_id"] == writer_id and
                        proof["authority_digest"] == local["digest"] and
                        proof["generation"] == snapshot["generation"] == local["generation"])
            wait_for("member drain and delegated bearer match the original logical source after election", proofs_match, 75)
            if options.secret_receipt_fixture:
                status, answer, _ = rpc(leader, oauth["access_token"], "tools/call", {"name": "secret_request",
                    "arguments": {"label": "successor fixture", "env_name": "CHECK_SUCCESSOR"}})
                info = answer["result"].get("structuredContent") or json.loads(answer["result"]["content"][0]["text"])
                value = secrets.token_urlsafe(24)
                assert status == 200 and request(leader, urllib.parse.urlparse(info["input_url"]).path, form={"value": value})[0] == 200
                args = {"token": oauth["access_token"], "target": "shell:node3", "ref": info["secret_ref"], "args": {"cmd": "true"}}
                status, result, _ = request(leader, "/admin/api/nodes/secret-resolve", args, member["key"])
                assert status == 200 and result["value"] == value and result["writer_id"] == writer_id
                state = json.loads((member["dir"] / "auth-continuity/state.json").read_text())
                assert result["authority_digest"] == state["digest"] and result["generation"] == state["generation"]
                args["target"] = "shell:node2"
                status, denied, _ = request(leader, "/admin/api/nodes/secret-resolve", args, member["key"])
                assert status == 403 and value not in json.dumps(denied)
                print("successor secret proof matched the reader; different target was denied", flush=True)
        if options.freeze_owner:
            nodes[0]["proc"].send_signal(signal.SIGCONT)
            nodes[0]["frozen"] = False
        else:
            start(0)
        def reconciled():
            _, reply, _ = rpc(leader, oauth["access_token"], "tasks/get", {"taskId": before_job, "_meta": opt})
            return "quorum-before" in json.dumps(reply) and original_result()
        wait_for("both Client receipts after rejoin", reconciled, 90)
        no_server_copy(ongoing)
        no_server_copy(before_job)
        # The embedded Client can reconnect before the voter's authority catches up.
        def legacy_read(task_id, expected):
            status, result, _ = rpc(leader, oauth["access_token"], "tasks/get", {"taskId": task_id, "_meta": opt})
            error = (result.get("error") or {}).get("data") or {}
            if error.get("code") == "owner_unavailable" and error.get("retryable") is True:
                return False
            assert status == 200 and ("previously-retained-fixture" in json.dumps(result)) == expected, (status, result)
            if not expected:
                assert error.get("code") == "not_found", result
            return True

        wait_for("retained legacy receipt readable after rejoin", lambda: legacy_read(historic_id, True))
        wait_for("acknowledged legacy receipt absent after rejoin", lambda: legacy_read(consumed_id, False))
        _, denied, _ = rpc(leader, outsider["access_token"], "tasks/get", {"taskId": historic_id, "_meta": opt})
        assert "previously-retained-fixture" not in json.dumps(denied) and "not_found" in json.dumps(denied), denied
        assert (nodes[running_index]["dir"] / "running-effects").read_text().splitlines() == ["once"]
        assert (nodes[0]["dir"] / "once.txt").read_text().splitlines() == ["once"]
        print("owner_local: original tasks/get and job include output with issuer unavailable; foreign caller denied; one side effect", flush=True)
        return
    if options.immediate_auth:
        start(0)
        def old_follower_ready():
            status, data, _ = request(0, "/healthz")
            return status == 503 and data and data.get("role") == "follower" and data.get("leader_id")
        wait_for("old node rejoins before refresh", old_follower_ready, 90)
        # A client and an access policy created on the successor must survive its loss.
        callback2 = "https://legacy.example/oauth/callback"
        status, registration2, _ = request(leader, "/register", {"redirect_uris":[callback2], "client_name":"second-leader-client"})
        assert status == 201, f"registration on second leader HTTP {status}"
        basic2 = (registration2["client_id"], registration2["client_secret"])
        connection = http.client.HTTPConnection("127.0.0.1", nodes[leader]["http"], timeout=45)
        profile = {"id":"replicated-policy", "access_mode":"full", "approval_mode":"ask_before_write", "allowed_targets":["hub"], "allowed_tools":["discover"]}
        connection.request("PUT", "/admin/api/access-profiles/replicated-policy", body=json.dumps(profile).encode(), headers={"Authorization":"Bearer "+nodes[leader]["env"]["CTL_TOKEN"], "Content-Type":"application/json", "If-Match":"*"})
        profile_response = connection.getresponse(); profile_status=profile_response.status; profile_response.read(); connection.close()
        assert profile_status == 200, f"profile create on second leader HTTP {profile_status}"
        print("client and policy created on successor", flush=True)
        status, response, _ = rpc(leader, oauth["access_token"], "initialize", init)
        assert status == 200 and response and "result" in response, f"surviving OAuth initialize HTTP {status}"
        status, rotated, _ = request(leader, "/oauth/token", form={"grant_type": "refresh_token", "refresh_token": oauth["refresh_token"], "resource": resource}, basic=basic)
        assert status == 200 and rotated.get("refresh_token"), f"surviving OAuth refresh HTTP {status}"
        print("OAuth after leader loss and refresh ok", flush=True)
        stop(leader)
        second = wait_for("immediate second leader", lambda: next((i + 1 for i in range(3) if i != leader and health(i)), None), 90) - 1
        status, final, _ = request(second, "/oauth/token", form={"grant_type":"refresh_token", "refresh_token":rotated["refresh_token"], "resource":resource}, basic=basic)
        assert status == 200 and final.get("refresh_token"), f"new refresh lost immediately after acknowledgment HTTP {status}"
        status, _, _ = request(second, "/oauth/token", form={"grant_type":"refresh_token", "refresh_token":oauth["refresh_token"], "resource":resource}, basic=basic)
        assert status == 400, f"old revoked refresh restored HTTP {status}"
        print("immediate second failover preserves new refresh and old revocation", flush=True)
        status, restored_profile, _ = request(second, "/admin/api/access-profiles/replicated-policy", token=nodes[second]["env"]["CTL_TOKEN"])
        assert status == 200 and restored_profile.get("id") == "replicated-policy", f"access policy lost HTTP {status}"
        verifier2=secrets.token_urlsafe(48)
        challenge2=base64.urlsafe_b64encode(hashlib.sha256(verifier2.encode()).digest()).decode().rstrip("=")
        status, _, headers = request(second, "/oauth/authorize", form={"client_id":basic2[0], "redirect_uri":callback2, "resource":resource, "scope":"gptadmin.read gptadmin.exec offline_access", "password":password, "code_challenge":challenge2, "code_challenge_method":"S256"})
        assert status == 302, f"replicated client authorization HTTP {status}"
        code2=urllib.parse.parse_qs(urllib.parse.urlparse(headers["Location"]).query)["code"][0]
        status, issued2, _ = request(second, "/oauth/token", form={"grant_type":"authorization_code", "code":code2, "redirect_uri":callback2, "resource":resource, "code_verifier":verifier2}, basic=basic2)
        assert status == 200 and issued2.get("refresh_token"), f"replicated client exchange HTTP {status}"
        print("client registration, exact callback and access policy survive two leader changes", flush=True)
        return
    status, response, _ = rpc(leader, oauth["access_token"], "initialize", init)
    assert status == 200 and response and "result" in response, f"surviving OAuth initialize HTTP {status}"
    status, rotated, _ = request(leader, "/oauth/token", form={"grant_type": "refresh_token", "refresh_token": oauth["refresh_token"], "resource": resource}, basic=basic)
    assert status == 200 and rotated.get("refresh_token"), f"surviving OAuth refresh HTTP {status}"
    print("OAuth after leader loss and refresh ok", flush=True)
    token = rotated["access_token"]
    status, old_receipt, _ = rpc(leader, token, "tools/call", {"name": "job", "arguments": {"id": before_job, "owner_target": "shell:node0"}})
    assert "owner_unavailable" in json.dumps(old_receipt) and "quorum-before" not in json.dumps(old_receipt), "offline Client receipt not marked unavailable"
    assert (nodes[0]["dir"] / "once.txt").read_text().splitlines() == ["once"], "initial action was repeated"
    print("offline Client reported unavailable without replay", flush=True)
    target = f"shell:node{leader}"
    status, found, _ = rpc(leader, token, "tools/call", {"name": "search", "arguments": {"query": "shell_exec", "target": target, "limit": 5}})
    assert status == 200 and found and "result" in found, f"tool discovery HTTP {status}"
    search = found["result"].get("structuredContent", {})
    args = {"code": "return await mcp.tasks.start(" + json.dumps(target) + ", 'shell_exec', {cmd:'printf quorum-probe-result'});"}
    if search.get("context"):
        args["context"] = search["context"]
    status, executed, _ = rpc(leader, token, "tools/call", {"name": "exec", "arguments": args})
    assert status == 200 and executed and "result" in executed, f"command call HTTP {status}"
    detail = executed["result"].get("structuredContent", {})
    if detail.get("status") == "failed" and detail.get("executed") is False and detail.get("context"):
        args["context"] = detail["context"]
        status, executed, _ = rpc(leader, token, "tools/call", {"name": "exec", "arguments": args})
        assert status == 200 and executed and "result" in executed, f"unexecuted command retry HTTP {status}"
        detail = executed["result"].get("structuredContent", {})
    print("command result status", detail.get("status"), "keys", sorted(detail), flush=True)
    if detail.get("status") != "completed":
        print("command error", str(detail.get("error", ""))[:400], "executed", detail.get("executed"), flush=True)
    receipt = detail.get("error", {}).get("receipt", {})
    job_id = (detail.get("result") or {}).get("taskId") or receipt.get("job_id")
    if job_id:
        deadline = time.monotonic() + 60
        while time.monotonic() < deadline:
            status, response, _ = rpc(leader, token, "tools/call", {"name": "job", "arguments": {"id": job_id, "owner_target": target}})
            if status == 200 and response and "result" in response:
                item = response["result"].get("structuredContent", {})
                if item.get("status") == "completed":
                    detail = item
                    break
                if item.get("status") in ("failed", "cancelled"):
                    raise RuntimeError("the original command ended with " + item["status"])
            time.sleep(1)
    assert detail.get("status") == "completed" and "quorum-probe-result" in json.dumps(detail), "surviving command not verified"
    print("command payload", json.dumps(detail.get("result"), ensure_ascii=False)[:1200], flush=True)
    no_server_copy(job_id)
    status, response, _ = rpc(leader, token, "tools/call", {"name": "job", "arguments": {"id": job_id, "owner_target": target}})
    assert status == 200 and response and "quorum-probe-result" in json.dumps(response), "independent job receipt read failed"
    print("real shell command and independent receipt after leader loss ok", flush=True)
    start(0)
    def original_rejoined():
        status, data, _ = request(0, "/healthz")
        return status == 503 and data and data.get("role") == "follower" and data.get("leader_id")
    wait_for("original node rejoins as follower", original_rejoined, 60)
    status, response, _ = rpc(0, token, "initialize", init)
    assert status == 200 and response and "result" in response, "client through returned node failed"
    status, response, _ = rpc(0, token, "tools/call", {"name": "job", "arguments": {"id": before_job, "owner_target": "shell:node0"}})
    assert status == 200 and response and "quorum-before" in json.dumps(response), "old receipt unavailable through rejoined node"
    assert (nodes[0]["dir"] / "once.txt").read_text().splitlines() == ["once"], "initial action replayed on rejoin"
    print("rejoined node forwards client and original receipt without replay", flush=True)
    remote_target = "shell:node0"
    remote_args = {"code": "return await call('shell:node0', 'shell_exec', {cmd:'printf quorum-remote-result'});", "context": args.get("context", "")}
    status, response, _ = rpc(leader, token, "tools/call", {"name": "exec", "arguments": remote_args})
    assert status == 200 and response and "result" in response, "remote executor call failed"
    remote = response["result"].get("structuredContent", {})
    if remote.get("status") == "failed" and remote.get("executed") is False and remote.get("context"):
        remote_args["context"] = remote["context"]
        status, response, _ = rpc(leader, token, "tools/call", {"name": "exec", "arguments": remote_args})
        assert status == 200 and response and "result" in response, "unexecuted remote command retry failed"
        remote = response["result"].get("structuredContent", {})
    remote_job = remote.get("error", {}).get("receipt", {}).get("job_id")
    if remote.get("status") != "completed" and remote_job:
        deadline = time.monotonic() + 60
        while time.monotonic() < deadline:
            status, response, _ = rpc(leader, token, "tools/call", {"name": "job", "arguments": {"id": remote_job, "owner_target": remote_target}})
            item = response.get("result", {}).get("structuredContent", {}) if response else {}
            if status == 200 and item.get("status") == "completed":
                remote = item
                break
            if item.get("status") in ("failed", "cancelled"):
                raise RuntimeError("remote command ended with " + item["status"])
            time.sleep(1)
    assert remote.get("status") == "completed" and "quorum-remote-result" in json.dumps(remote), "remote executor result not confirmed"
    print("rejoined follower executes a new command through the leader", flush=True)


try:
    with ExitStack() as services:
        main(services)
except Exception as exc:
    def report(error):
        frames = [frame for frame in traceback.extract_tb(error.__traceback__)
                  if Path(frame.filename).parent == Path(__file__).parent]
        if frames:
            print(" > ".join(f"{Path(frame.filename).name}:{frame.lineno} {frame.name}" for frame in frames),
                  file=sys.stderr)
        children = getattr(error, "exceptions", ())
        if children:
            for child in children:
                report(child)
        elif isinstance(error, (RuntimeError, AssertionError, KeyError, FileNotFoundError, subprocess.CalledProcessError)):
            print("probe failed:", type(error).__name__, str(error), file=sys.stderr, flush=True)
        else:
            # SDK transport exceptions can contain request/response bodies.
            status = getattr(getattr(error, "response", None), "status_code", None)
            print("probe failed:", type(error).__name__, "HTTP", status, file=sys.stderr, flush=True)
    report(exc)
    print("private test state:", ROOT, file=sys.stderr, flush=True)
    sys.exit(1)
finally:
    for index in range(len(nodes)):
        stop(index)
    for proxy in proxies:
        proxy.shutdown()
        proxy.server_close()
