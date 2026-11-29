"""Exercise the agent-visible MCP path and a separate browser on real quorum Nodes."""
import json
import secrets
import ssl
import time
import urllib.error
import urllib.parse
import urllib.request


def verify(nodes, rpc, request, ca_path, token):
    marker = secrets.token_urlsafe(32)
    target = nodes[3]["dir"]
    leader = f"https://localhost:{nodes[0]['public']}"
    tls = ssl.create_default_context(cafile=str(ca_path))

    def call(name, args):
        status, body, _ = rpc(1, token, "tools/call", {"name": name, "arguments": args})
        assert marker not in json.dumps(body), "secret in AI response"
        assert status == 200 and "result" in body, f"{name} HTTP {status}, missing MCP result"
        payload = body["result"]["structuredContent"]
        if payload.get("executed") is False and payload.get("context") and "context" not in args:
            return call(name, {**args, "context": payload["context"]})
        return payload

    assert request(1, "/healthz")[0] == 503, "expected a follower at client ingress"
    call("search", {"query": "secret_request"})
    info = call("secret_request", {"label": "Password for site X", "ttl_seconds": 60})
    assert "input_url" in info, f"secret request failed: {info.get('error')} fields={list(info)}"
    expiry_deadline = time.monotonic() + 61
    url = info["input_url"]
    assert url.startswith(leader + "/secret-input/"), "form must be issued at leader origin"
    with urllib.request.urlopen(url, context=tls) as form:
        assert b"<form" in form.read(), "missing browser form"
    def submit():
        req = urllib.request.Request(url, data=urllib.parse.urlencode({"value": marker}).encode())
        with urllib.request.urlopen(req, context=tls) as response:
            assert response.status == 200 and marker.encode() not in response.read()
    submit()
    try:
        submit()
    except urllib.error.HTTPError as exc:
        assert exc.code in (409, 410), f"second form POST returned {exc.code}"
    else:
        raise AssertionError("form accepted a second submission")

    ref = info["secret_ref"]
    assert call("secret_status", {"secret_ref": ref})["status"] == "ready"
    ctx = call("search", {"query": "shell_exec", "target": "shell:node3"}).get("context")
    def execute(filename, handle):
        command = {"cmd": f'umask 077; printf %s "$DB_PASSWORD" > {filename} && printf %s "$DB_PASSWORD"',
                   "secret_env": {"DB_PASSWORD": handle}}
        args = {"code": "return await mcp.call('shell:node3','shell_exec'," + json.dumps(command) + ")"}
        if ctx:
            args["context"] = ctx
        return call("exec", args)

    result = execute("site-x.password", ref)
    path = target / "site-x.password"
    assert path.exists() and path.read_text() == marker and path.stat().st_mode & 0o777 == 0o600, "target file mismatch"
    assert "***" in json.dumps(result), "expected redacted stdout"
    # The form token and the execution handle have distinct replay contracts.
    once = call("secret_request", {"label": "One-use credential", "single_use": True})
    assert "input_url" in once, "single-use handle not issued"
    url = once["input_url"]
    assert url.startswith(leader + "/secret-input/")
    submit()
    first = execute("one-use.password", once["secret_ref"])
    once_path = target / "one-use.password"
    assert "***" in json.dumps(first) and once_path.read_text() == marker
    second = execute("one-use-replayed", once["secret_ref"])
    assert second.get("status") == "failed" and not (target / "one-use-replayed").exists(), "single-use handle resolved twice"
    once_path.unlink()
    time.sleep(max(0, expiry_deadline - time.monotonic()))
    assert call("secret_status", {"secret_ref": ref})["status"] == "failed", "ready reference outlived its TTL"
    denied = execute("second-use", ref)
    assert denied.get("status") == "failed" and not (target / "second-use").exists(), "expired handle executed"
    path.unlink()
    for node in nodes:
        for name in ("runtime.log", "audit.jsonl"):
            log = node["dir"] / name
            if name == "runtime.log" or log.exists():
                assert marker.encode() not in log.read_bytes(), f"secret in {name}"
    assert (nodes[0]["dir"] / "audit.jsonl").stat().st_size, "missing writer audit"
    print("Follower issued leader URL; form replay refused; enrolled node3 file mode/content verified; "
          "MCP stdout redacted; runtime and audit logs clean; immediate single-use replay and expired handle reuse denied.", flush=True)
