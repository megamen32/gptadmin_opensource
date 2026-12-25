#!/usr/bin/env python3
"""Partial answers of a child server reach every client before the final one.

Run: python3 tests/e2e/mcp2_progress.py /path/to/gptadmin-node
A client that sent a progressToken gets notifications/progress as they come. A
client that cannot show them reads the same text when it polls the call.
"""
import concurrent.futures
import json
import sys
import tempfile
import time
import urllib.request
from pathlib import Path

from mcp2_bridge import P, TASKS, VERSION, Lab

HOSTS = ["host0: xxx", "host1: xxx", "host2: xxx"]
DONE = {"found": 3}


def stream(lab, path, token, arguments, name="search", caps=None):
    """One tools/call as a client with a progress handler makes it: [(seconds, frame)], content type."""
    params = {"name": name, "arguments": arguments, "_meta": {} if token is None else {"progressToken": token}}
    headers = {"Content-Type": "application/json", "Accept": "application/json, text/event-stream", "Authorization": "Bearer " + lab.token}
    if caps is not None:
        params["_meta"].update({P + "protocolVersion": VERSION, P + "clientInfo": {"name": "t", "version": "1"}, P + "clientCapabilities": caps})
        headers.update({"MCP-Protocol-Version": VERSION, "Mcp-Method": "tools/call", "Mcp-Name": name})
    body = json.dumps({"jsonrpc": "2.0", "id": "call-1", "method": "tools/call", "params": params}).encode()
    began, frames = time.monotonic(), []
    with lab.opener.open(urllib.request.Request(lab.origin + path, body, headers), timeout=60) as response:
        kind = response.headers["Content-Type"]
        if "event-stream" not in kind:
            return [(time.monotonic() - began, json.loads(response.read()))], kind
        for line in response:
            if line.startswith(b"data:"):
                frames.append((time.monotonic() - began, json.loads(line[5:])))
    return frames, kind


def check_stream(frames, token):
    *parts, (ended, final) = frames
    assert final["id"] == "call-1" and "result" in final, final
    assert parts, "no partial answer came"
    assert all(p["method"] == "notifications/progress" and p["params"]["progressToken"] == token and type(p["params"]["progressToken"]) is type(token)
               for _, p in parts), parts
    numbers = [p["params"]["progress"] for _, p in parts]
    assert numbers == sorted(set(numbers)), numbers
    assert "\n".join(p["params"]["message"] for _, p in parts).split("\n") == HOSTS, parts
    assert ended - parts[0][0] > .8, f"the first part came only {ended - parts[0][0]:.2f}s before the end"
    return [p["params"] for _, p in parts], final["result"]


def direct_client(lab, ref):
    for token, caps in (("tok-1", None), (7, {})):
        frames, _ = stream(lab, f"/server/shell-lab-{ref}/mcp", token, {}, caps=caps)
        parts, result = check_stream(frames, token)
        assert result["structuredContent"] == DONE, result
        assert parts[0]["total"] == 3 and parts[0]["_meta"] == {"fixture/partial": {"found": [HOSTS[0]]}}, parts[0]


def script_client(lab, ref):
    call = f"mcp:shell:lab:{ref}"
    frames, _ = stream(lab, "/mcp", "tok-2", {"code": f"return await mcp.call('{call}','search',{{}})"}, name="exec")
    _, result = check_stream(frames, "tok-2")
    assert result["structuredContent"]["result"] == DONE, result
    code = f"const t = await mcp.tasks.start('{call}','search',{{}}); return (await mcp.tasks.wait(t.taskId)).status"
    frames, _ = stream(lab, "/mcp", "tok-3", {"code": code}, name="exec")
    _, result = check_stream(frames, "tok-3")
    assert result["structuredContent"]["result"] == "completed", result


def ordinary_answers_stay_ordinary(lab, ref):
    path = f"/server/shell-lab-{ref}/mcp"
    for token, name, args in ((None, "search", {"gap": .1}), ("t", "add", {"a": 1, "b": 1})):
        [(_, frame)], kind = stream(lab, path, token, args, name=name)
        assert kind.startswith("application/json") and frame["result"]["structuredContent"], (kind, frame)


def polling_client(lab, ref):
    task = lab.script(f"return await mcp.tasks.start('mcp:shell:lab:{ref}','search',{{hosts:4,gap:1}})")["taskId"]
    time.sleep(2.3)
    for view in (lab.script(f"return await mcp.tasks.get('{task}')"),
                 lab.rpc("/mcp", "tools/call", {"name": "job", "arguments": {"id": task}})["result"]["structuredContent"]):
        assert HOSTS[0] in json.dumps(view) and HOSTS[1] in json.dumps(view), view
    done = json.dumps(lab.script(f"return await mcp.tasks.wait('{task}')"))
    assert '"found": 4' in done and HOSTS[0] not in done, done


def impatient_script(lab, ref):
    code = f"return await mcp.call('mcp:shell:lab:{ref}','search',{{hosts:4,gap:1}})"
    given_up = lab.rpc("/mcp", "tools/call", {"name": "exec", "arguments": {"code": code, "timeout_ms": 2600}})["result"]["structuredContent"]
    assert HOSTS[1] in json.dumps(given_up) and "mcp.tasks.wait" in json.dumps(given_up), given_up
    time.sleep(2)  # stdio serves one call at a time


def native_task_client(lab, ref):
    task = lab.direct(ref, "tools/call", {"name": "search", "arguments": {"hosts": 4, "gap": 1}}, TASKS)["result"]["taskId"]
    time.sleep(2.3)
    state = lab.direct(ref, "tasks/get", {"taskId": task}, TASKS)["result"]
    assert state["status"] == "working" and HOSTS[1] in state["statusMessage"], state


def flood(lab, ref):
    """Many and large parts neither break the call nor pile up in memory."""
    path, before = f"/server/shell-lab-{ref}/mcp", rss(lab)
    frames, _ = stream(lab, path, "t", {"hosts": 9000, "gap": 0})
    assert frames[-1][1]["result"]["structuredContent"] == {"found": 9000}, frames[-1]
    frames, _ = stream(lab, path, "t", {"hosts": 300, "gap": .005, "size": 200_000})
    assert frames[-1][1]["result"]["structuredContent"] == {"found": 300}, frames[-1]
    sent = sum(len(json.dumps(frame)) for _, frame in frames)
    assert sent < 8_000_000 and rss(lab) - before < 150_000, (sent, before, rss(lab))
    assert lab.direct(ref, "tools/call", {"name": "add", "arguments": {"a": 1, "b": 2}})["result"]["structuredContent"] == {"sum": 3}


def rss(lab):
    return next(int(line.split()[1]) for line in open(f"/proc/{lab.node.pid}/status") if line.startswith("VmRSS"))


CHECKS = [direct_client, script_client, ordinary_answers_stay_ordinary, polling_client, impatient_script, native_task_client]


def main(binary):
    failed = []
    with tempfile.TemporaryDirectory(prefix="mcp2-", ignore_cleanup_errors=True) as root:
        lab = Lab(binary, Path(root))

        def one(check, ref):
            try:
                check(lab, ref)
                print("ok  ", check.__name__, ref, flush=True)
            except Exception as error:  # noqa: BLE001 - every check reports
                failed.append(check.__name__)
                print("FAIL", check.__name__, ref, type(error).__name__, str(error)[:600], flush=True)
        try:
            with concurrent.futures.ThreadPoolExecutor(2) as pool:
                list(pool.map(lambda ref: [one(check, ref) for check in CHECKS], ("stdio", "http")))
            for ref in ("stdio", "http"):
                one(flood, ref)
        finally:
            lab.close()
    print(f"{len(failed)} failed")
    return bool(failed)


if __name__ == "__main__":
    sys.exit(main(sys.argv[1]))
