"""Process-level contract for the optional live Hub acceptance runner."""

from __future__ import annotations

import http.cookiejar
import importlib.util
import json
import os
import signal
import socket
import subprocess
import threading
import time
import urllib.error
import urllib.parse
import urllib.request
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from typing import Any

import pytest


ROOT = Path(__file__).resolve().parents[1]
RUNNER_PATH = ROOT / "tests" / "e2e" / "live_acceptance.py"
SPEC = importlib.util.spec_from_file_location("live_acceptance", RUNNER_PATH)
assert SPEC and SPEC.loader
live_acceptance = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(live_acceptance)


class _Handler(BaseHTTPRequestHandler):
    """Local logic fixture; actual acceptance uses the compiled Hub below."""

    calls: list[dict[str, Any]] = []
    failure: str | None = None
    repeated_discovery: bool = False
    reread_failure: str | None = None

    def _send(self, status: int, payload: Any, content_type: str = "application/json") -> None:
        body = payload if isinstance(payload, bytes) else json.dumps(payload).encode()
        self.send_response(status)
        self.send_header("Content-Type", content_type)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self) -> None:  # noqa: N802 - stdlib handler contract
        if self.path == "/actions/openapi.yaml":
            self._send(200, b"openapi: 3.1.0\n", "application/yaml")
        elif self.path == "/connect.json":
            self._send(200, {"mcp_endpoint": "/mcp", "oauth_authorization_server": "/.well-known/oauth-authorization-server"})
        elif self.path == "/.well-known/oauth-authorization-server":
            self._send(200, {"authorization_endpoint": "http://127.0.0.1/oauth/authorize", "token_endpoint": "http://127.0.0.1/oauth/token"})
        elif self.path in {"/healthz", "/version"}:
            self._send(200, {"ok": True})
        else:
            self._send(404, {"error": "not found"})

    def do_POST(self) -> None:  # noqa: N802 - stdlib handler contract
        if self.path != "/mcp" or self.headers.get("Authorization") != "Bearer test-bearer":
            self._send(401, {"error": "unauthorized"})
            return
        request = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        self.calls.append(request)
        if request["method"] == "tools/list":
            self._send(200, {"jsonrpc": "2.0", "id": request["id"], "result": {"tools": [{"name": name} for name in ("discover", "schema", "search", "exec", "ro", "job", "expand")]}})
        else:
            name = request["params"]["name"]
            if name == "discover":
                payload = {"servers": [{"server_id": "hub"}], "instructions": "Read-only local fixture.",
                           "context": "fixture-context", "instructions_status": "delivered", "instruction_version": "fixture-v1"}
                if self.repeated_discovery:
                    payload.pop("instructions")
                    payload["instructions_status"] = "unchanged"
            elif name == "schema":
                payload = {"response": {"tools": [{"name": "access_clients", "inputSchema": {"type": "object"}}]}, }
                if "tool" not in request["params"]["arguments"]:
                    payload.update({"instructions": "Read-only local fixture.", "context": "fresh-fixture-context",
                                    "instructions_status": "delivered", "instruction_version": "fixture-v1"})
                    if self.reread_failure == "text":
                        payload["instructions"] = ""
                    elif self.reread_failure == "context":
                        payload.pop("context")
                    elif self.reread_failure == "version":
                        payload["instruction_version"] = "fixture-v2"
                    elif self.reread_failure == "status":
                        payload["instructions_status"] = "unchanged"
            else:
                payload = {"result": {"client_id": "test-client", "access_mode": "full"}, "status": "completed"}
            result = {"structuredContent": payload}
            if name == "exec" and self.failure:
                payload.update({"status": "failed", "executed": False, "error": {"code": self.failure, "message": "test-bearer private-provider-text"}})
                if self.failure == "tool_error":
                    result["isError"] = True
            self._send(200, {"jsonrpc": "2.0", "id": request["id"], "result": result})

    def log_message(self, *_args: object) -> None:
        return


def test_live_runner_checks_public_and_authenticated_surfaces_without_echoing_bearer() -> None:
    """The runner must exercise the minimum deployment smoke without leaking auth."""

    server = ThreadingHTTPServer(("127.0.0.1", 0), _Handler)
    _Handler.calls = []
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    try:
        summary = live_acceptance.run_acceptance(
            f"http://127.0.0.1:{server.server_port}",
            "test-bearer",
            required_tools={"access_clients"},
        )
    finally:
        server.shutdown()
        thread.join(timeout=5)
        server.server_close()

    assert summary["status"] == "passed"
    assert summary["stages"] == ["health", "version", "connection", "oauth", "openapi", "mcp"]
    assert "test-bearer" not in json.dumps(summary)
    calls = [call["params"] for call in _Handler.calls if call["method"] == "tools/call"]
    assert [call["name"] for call in calls] == ["discover", "schema", "exec"]
    assert calls[1]["arguments"] == {"target": "hub", "tool": "access_clients", "detail": "full"}
    assert calls[2]["arguments"] == {"code": 'return await mcp.call("hub", "access_clients", {action:"whoami"});'}


@pytest.mark.parametrize("failure", ["instructions_required", "tool_error"])
def test_live_runner_rejects_tool_failure_without_echoing_provider_data(failure: str) -> None:
    """HTTP success cannot turn a refused or failed tool into acceptance."""

    server = ThreadingHTTPServer(("127.0.0.1", 0), _Handler)
    _Handler.failure = failure
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    try:
        with pytest.raises(live_acceptance.LiveAcceptanceError) as caught:
            live_acceptance.run_acceptance(f"http://127.0.0.1:{server.server_port}", "test-bearer")
        assert "test-bearer" not in str(caught.value)
        assert "private-provider-text" not in str(caught.value)
    finally:
        _Handler.failure = None
        server.shutdown()
        thread.join(timeout=5)
        server.server_close()


@pytest.mark.parametrize("reread_failure", [None, "text", "context", "version", "status"])
def test_live_runner_requires_actual_profile_reread_after_unchanged_discovery(reread_failure: str | None) -> None:
    """Local control-flow test: an unchanged marker cannot substitute for delivered text."""

    server = ThreadingHTTPServer(("127.0.0.1", 0), _Handler)
    _Handler.calls = []
    _Handler.repeated_discovery = True
    _Handler.reread_failure = reread_failure
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    try:
        if reread_failure is None:
            summary = live_acceptance.run_acceptance(f"http://127.0.0.1:{server.server_port}", "test-bearer")
            assert summary["status"] == "passed"
        else:
            with pytest.raises(live_acceptance.LiveAcceptanceError):
                live_acceptance.run_acceptance(f"http://127.0.0.1:{server.server_port}", "test-bearer")
        calls = [call["params"] for call in _Handler.calls if call["method"] == "tools/call"]
        assert calls[1] == {"name": "schema", "arguments": {"target": "hub", "detail": "full"}}
        assert [call["name"] for call in calls] == (
            ["discover", "schema", "schema", "exec"] if reread_failure is None else ["discover", "schema"]
        )
    finally:
        _Handler.repeated_discovery = False
        _Handler.reread_failure = None
        server.shutdown()
        thread.join(timeout=5)
        server.server_close()


@pytest.fixture
def disposable_real_hub(tmp_path: Path):
    """Build and run the actual Go Hub for a process-level live smoke."""

    binary = tmp_path / "gptadmin-hub"
    subprocess.run(
        ["go", "build", "-buildvcs=false", "-o", str(binary), "./cmd/gptadmin-hub"],
        cwd=ROOT / "go-hub",
        check=True,
        timeout=120,
    )
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as sock:
        sock.bind(("127.0.0.1", 0))
        port = int(sock.getsockname()[1])
    config_dir = tmp_path / "config"
    config_dir.mkdir()
    env = os.environ.copy()
    env.update(
        {
            "GPTADMIN_HUB_HOST": "127.0.0.1",
            "GPTADMIN_HUB_PORT": str(port),
            "HUB_HOST": "127.0.0.1",
            "HUB_PORT": str(port),
            "PORT": str(port),
            "CTL_TOKEN": "ctl",
            "ADMIN_PASSWORD": "pw",
            "GPTADMIN_INSTRUCTION_CONTEXT_REQUIRED": "1",
            "PUBLIC_ORIGIN": f"http://127.0.0.1:{port}",
            "MCP_RESOURCE": f"http://127.0.0.1:{port}",
            "GPTADMIN_CONFIG_DIR": str(config_dir),
            "GPTADMIN_ROOT": str(ROOT),
            "NO_PROXY": "localhost,127.0.0.1",
            "no_proxy": "localhost,127.0.0.1",
            "HTTP_PROXY": "",
            "HTTPS_PROXY": "",
            "ALL_PROXY": "",
        }
    )
    process = subprocess.Popen(
        [str(binary)],
        cwd=ROOT,
        env=env,
        stdout=subprocess.DEVNULL,
        stderr=subprocess.DEVNULL,
        start_new_session=True,
    )
    base_url = f"http://127.0.0.1:{port}"
    deadline = time.monotonic() + 15
    while time.monotonic() < deadline:
        try:
            with urllib.request.urlopen(f"{base_url}/version", timeout=1) as response:
                if response.status == 200:
                    break
        except (OSError, urllib.error.URLError):
            time.sleep(0.1)
    else:
        process.kill()
        process.wait(timeout=5)
        pytest.fail("disposable Go Hub did not become ready")
    try:
        yield base_url
    finally:
        if process.poll() is None:
            os.killpg(os.getpgid(process.pid), signal.SIGTERM)
            try:
                process.wait(timeout=5)
            except subprocess.TimeoutExpired:
                os.killpg(os.getpgid(process.pid), signal.SIGKILL)
                process.wait(timeout=5)


def test_live_runner_checks_actual_go_hub_process(disposable_real_hub: str) -> None:
    """The deployment runner must work against the real Hub binary, not only a mock."""

    summary = live_acceptance.run_acceptance(disposable_real_hub, "ctl", required_tools={"access_clients"})
    assert summary["status"] == "passed"
    assert summary["tool_count"] >= 7


def test_default_instruction_three_surfaces(disposable_real_hub: str, tmp_path: Path) -> None:
    import sys
    fixture = 'isolated default instruction'
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}), urllib.request.HTTPCookieProcessor(http.cookiejar.CookieJar()))
    login = urllib.request.Request(disposable_real_hub + '/admin/login', data=urllib.parse.urlencode({'password': 'pw'}).encode(), method='POST')
    opener.open(login, timeout=10).close()
    path = '/admin/api/instruction-sets/default'
    with opener.open(disposable_real_hub + path, timeout=10) as response:
        etag = response.headers['ETag']
    put = urllib.request.Request(disposable_real_hub + path, data=json.dumps({'content': fixture}).encode(), method='PUT', headers={'Content-Type': 'application/json', 'If-Match': etag})
    opener.open(put, timeout=10).close()
    with opener.open(disposable_real_hub + path, timeout=10) as response:
        web = json.load(response)
    live_acceptance._call_tool(disposable_real_hub, 'ctl', 'discover', {})
    mcp = live_acceptance._call_tool(disposable_real_hub, 'ctl', 'exec', {'code': 'return await mcp.call("hub","instruction_sets",{action:"get",id:"default"});'})['result']
    config = tmp_path / 'config'
    env = dict(os.environ, GPTADMIN_CONFIG_DIR=str(config))
    cli = subprocess.run([sys.executable, str(ROOT/'cli.py'), 'instructions', 'show'], env=env, capture_output=True, text=True, check=True, timeout=20)
    assert web['content'] == mcp['content'] == cli.stdout.rstrip('\n') == fixture
    with pytest.raises(urllib.error.HTTPError) as denied:
        urllib.request.urlopen(disposable_real_hub + path, timeout=10)
    assert denied.value.code in (401, 403)
    with pytest.raises(live_acceptance.LiveAcceptanceError):
        live_acceptance._call_tool(disposable_real_hub, 'invalid', 'exec', {'code': 'return await mcp.call("hub","instruction_sets",{action:"get",id:"default"});'})


def test_default_instruction_cli_local_file_permissions(tmp_path: Path) -> None:
    import sys
    config = tmp_path / 'config'
    config.mkdir()
    target = config / 'startup_instructions.md'
    target.write_text('synthetic private instruction')
    env = dict(os.environ, GPTADMIN_CONFIG_DIR=str(config))
    command = [sys.executable, str(ROOT/'cli.py'), 'instructions', 'show']
    accessible = subprocess.run(command, env=env, capture_output=True, text=True, timeout=20)
    assert accessible.returncode == 0 and accessible.stdout == 'synthetic private instruction'
    target.chmod(0)
    try:
        denied = subprocess.run(command, env=env, capture_output=True, text=True, timeout=20)
        assert denied.returncode != 0 and 'synthetic private instruction' not in denied.stdout + denied.stderr
    finally:
        target.chmod(0o600)


def test_instruction_get_registry_and_three_real_consumers(disposable_real_hub: str) -> None:
    """One existing read must have a discoverable operation identity and one result."""
    import shutil
    assert shutil.which("bwrap"), "three-surface gate requires bubblewrap isolation"
    opener = urllib.request.build_opener(
        urllib.request.ProxyHandler({}),
        urllib.request.HTTPCookieProcessor(http.cookiejar.CookieJar()),
    )
    login = urllib.request.Request(disposable_real_hub + "/admin/login",
        data=urllib.parse.urlencode({"password": "pw", "next": "/admin/"}).encode(), method="POST")
    with opener.open(login, timeout=10):
        pass
    path = "/admin/api/instruction-sets/parity-fixture"
    create = urllib.request.Request(disposable_real_hub + path,
        data=b'{"content":"independent fixture"}', method="PUT",
        headers={"Content-Type": "application/json", "If-Match": "*"})
    with opener.open(create, timeout=10):
        pass
    with opener.open(disposable_real_hub + path, timeout=10) as response:
        web = json.load(response)
        etag = response.headers["ETag"]
    live_acceptance._call_tool(disposable_real_hub, "ctl", "discover", {})
    envelope = live_acceptance._json_response(disposable_real_hub, "/mcp", "ctl", {
        "jsonrpc": "2.0", "id": 42, "method": "tools/call", "params": {
            "name": "exec", "arguments": {
                "code": 'return await mcp.call("control:hub", "control_catalog", {section:"operations"});',
            },
        },
    })
    assert not envelope.get("result", {}).get("isError"), envelope
    assert "result" in envelope["result"]["structuredContent"], envelope
    catalog = envelope["result"]["structuredContent"]["result"]
    operations = catalog["section"]["operations"]
    operation = next(item for item in operations if item["id"] == "instruction_sets.get")
    assert operation == {
        "id": "instruction_sets.get", "target": "hub", "tool": "instruction_sets",
        "action": "get", "method": "GET", "path": "/admin/api/instruction-sets/{id}",
        "cli": "gptadmin node instruction-set show", "scope": "named_non_default", "read_only": True,
    }
    schema = live_acceptance._call_tool(disposable_real_hub, "ctl", "schema", {
        "target": "hub", "tool": operation["tool"], "detail": "full",
    })
    actions = schema["response"]["tools"][0]["inputSchema"]["properties"]["action"]["enum"]
    assert operation["action"] in actions
    mcp = live_acceptance._call_tool(disposable_real_hub, "ctl", "exec", {
        "code": 'return await mcp.call("hub", "instruction_sets", {action:"get",id:"parity-fixture"});',
    })["result"]
    port = urllib.parse.urlsplit(disposable_real_hub).port
    command = '''set -eu
mkdir /etc/gptadmin-node
mkdir /etc/gptadmin-node/fixture
printf 'GPTADMIN_HUB_PORT=%s\\nCTL_TOKEN=%s\\n' "$1" "$3" > /etc/gptadmin-node/fixture/gptadmin.env
exec python3 "$2/cli.py" node instruction-set "${@:4}" --name fixture
'''
    args = ["bwrap", "--unshare-user", "--uid", "0", "--gid", "0", "--ro-bind", "/", "/", "--dev-bind", "/dev", "/dev",
            "--proc", "/proc", "--tmpfs", "/etc", "bash", "-c", command,
            "fixture", str(port), str(ROOT)]
    show = ["show", "--set-id", "parity-fixture"]
    result = subprocess.run([*args, "ctl", *show],
                            capture_output=True, text=True, timeout=20, check=True)
    cli = json.loads(result.stdout)
    for value in (mcp, cli):
        assert {key: value[key] for key in web} == web
        assert value["etag"] == etag
    denied = subprocess.run([*args, "invalid", *show], capture_output=True, text=True, timeout=20)
    assert denied.returncode != 0 and "independent fixture" not in denied.stdout
    with pytest.raises(urllib.error.HTTPError) as http_denied:
        urllib.request.urlopen(disposable_real_hub + path, timeout=10)
    assert http_denied.value.code in (401, 403)
    with pytest.raises(live_acceptance.LiveAcceptanceError):
        live_acceptance._call_tool(disposable_real_hub, "invalid", "exec", {
            "code": 'return await mcp.call("hub", "instruction_sets", {action:"get",id:"parity-fixture"});',
        })

    collection = '/admin/api/instruction-sets'
    with opener.open(disposable_real_hub + collection, timeout=10) as response:
        assert response.headers['Cache-Control'] == 'no-store'
        listing = json.load(response)['instruction_sets']
    ids = [item['id'] for item in listing]
    assert ids == sorted(ids) and 'default' in ids and web in listing
    code = {'code': 'return await mcp.call("hub", "instruction_sets", {action:"list"});'}
    assert live_acceptance._call_tool(disposable_real_hub, 'ctl', 'exec', code)['result']['instruction_sets'] == listing
    listed = subprocess.run([*args, 'ctl', 'list'], capture_output=True, text=True, timeout=20)
    assert listed.returncode == 0, listed.stderr
    assert json.loads(listed.stdout)['instruction_sets'] == listing
    assert {**operation, 'id': 'instruction_sets.list', 'action': 'list', 'path': collection,
            'scope': 'default_and_named', 'cli': 'gptadmin node instruction-set list'} in operations
    for token, options in [('invalid', ['list']), ('ctl', ['list', '--set-id', 'parity-fixture']), ('ctl', ['show'])]:
        rejected = subprocess.run([*args, token, *options], capture_output=True, text=True, timeout=20)
        assert rejected.returncode and not rejected.stdout
    with pytest.raises(urllib.error.HTTPError) as denied_list:
        urllib.request.urlopen(disposable_real_hub + collection, timeout=10)
    assert denied_list.value.code in (401, 403)
    with pytest.raises(live_acceptance.LiveAcceptanceError):
        live_acceptance._call_tool(disposable_real_hub, 'invalid', 'exec', code)


def test_live_runner_rereads_profile_on_reconnect_to_actual_go_hub(disposable_real_hub: str) -> None:
    """A repeated smoke must read the real profile even when discovery deduplicates it."""

    first = live_acceptance.run_acceptance(disposable_real_hub, "ctl", required_tools={"access_clients"})
    discovery = live_acceptance._call_tool(disposable_real_hub, "ctl", "discover", {})
    assert discovery.get("instructions_status") == "unchanged"
    assert "instructions" not in discovery
    assert discovery.get("context") and discovery.get("instruction_version")
    repeated = live_acceptance.run_acceptance(disposable_real_hub, "ctl", required_tools={"access_clients"})
    assert first == repeated


def test_admin_password_login_persists_across_redirect_refresh_and_api(disposable_real_hub: str) -> None:
    """Black-box login must retain its cookie through redirects, refresh and API access."""

    cookie_jar = http.cookiejar.CookieJar()
    opener = urllib.request.build_opener(
        urllib.request.ProxyHandler({}),
        urllib.request.HTTPCookieProcessor(cookie_jar),
    )

    with opener.open(
        urllib.request.Request(disposable_real_hub + "/admin/login", headers={"Accept": "text/html"}),
        timeout=10,
    ) as response:
        assert response.status == 200
        assert b'name="password"' in response.read(8192)

    login_request = urllib.request.Request(
        disposable_real_hub + "/admin/login",
        data=urllib.parse.urlencode({"password": "pw", "next": "/admin/"}).encode(),
        headers={"Accept": "text/html", "Content-Type": "application/x-www-form-urlencoded"},
        method="POST",
    )
    with opener.open(login_request, timeout=10) as response:
        login_body = response.read(32768)
        assert response.status == 200
        assert response.status == 200, {
            "url": response.geturl(),
            "cookies": [cookie.name for cookie in cookie_jar],
            "login_page": b"GPTAdmin Login" in login_body,
        }
        assert b"GPTAdmin Login" not in login_body

    session_cookie = next((cookie for cookie in cookie_jar if cookie.name == "gptadmin_admin_session"), None)
    assert session_cookie is not None

    duplicate_cookie_request = urllib.request.Request(
        disposable_real_hub + "/admin/",
        headers={
            "Accept": "text/html",
            "Cookie": f"gptadmin_admin_session=stale.invalid; gptadmin_admin_session={session_cookie.value}",
        },
    )
    with urllib.request.build_opener(urllib.request.ProxyHandler({})).open(duplicate_cookie_request, timeout=10) as response:
        duplicate_cookie_body = response.read(32768)
        assert response.status == 200
        assert b"GPTAdmin Login" not in duplicate_cookie_body

    with opener.open(
        urllib.request.Request(disposable_real_hub + "/admin/", headers={"Accept": "text/html"}),
        timeout=10,
    ) as response:
        refresh_body = response.read(32768)
        assert response.status == 200
        assert response.geturl().endswith("/admin/")
        assert b"GPTAdmin Login" not in refresh_body

    with opener.open(
        urllib.request.Request(disposable_real_hub + "/admin/api/overview?limit=1", headers={"Accept": "application/json"}),
        timeout=10,
    ) as response:
        overview = json.loads(response.read())
        assert response.status == 200
        assert isinstance(overview.get("build"), dict)
