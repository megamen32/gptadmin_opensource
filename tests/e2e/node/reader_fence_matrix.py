"""Exact ordered reader: authorized ingress matrix, no changes to fleet or creds."""
from concurrent.futures import ThreadPoolExecutor
import json
from pathlib import Path
import subprocess as sp
import sys
from urllib.parse import urlencode

from gptadmin_node_manage import DRAIN_ENDPOINT, http_json
from live_canary_native import metadata, PROTOCOL
from official_bridge_probe import exact_read_once
from ordered_ws_recovery import wait_event

POST = """
import json, sys, urllib.error, urllib.request
token,data,extra,method=json.load(sys.stdin)
req=urllib.request.Request(sys.argv[1], data=json.dumps(data).encode() if data is not None else None,
                            method=method, headers={"Authorization":"Bearer "+token,
                            "Content-Type":"application/json","Accept":"application/json",**extra})
class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self,*unused): return None
try:
    with urllib.request.build_opener(NoRedirect()).open(req, timeout=4) as reply:
        print(json.dumps([reply.status, json.loads(reply.read(1048576))]))
except urllib.error.HTTPError as error:
    try: content=json.loads(error.read(1048576))
    except ValueError: content={}
    print(json.dumps([error.code, content]))
"""


def request(namespace, url, token, body, headers=None, method="POST"):
    command = [*namespace, sys.executable, "-B", "-c", POST, url]
    return json.loads(sp.check_output(command, input=json.dumps((token, body, headers or {}, method)),
                                     text=True, timeout=5))


def mcp_request(rid, tool, args):
    return {"jsonrpc":"2.0", "id":rid, "method":"tools/call",
            "params":{"name":tool, "arguments":args, "_meta":metadata()}}


def exercise(root, recovery, namespace, retained, routes, old_origin):
    # Warm the genuine enrolled child and prove real authorized work before
    # observing the fence. The second marker cannot be created by this warmup.
    recovery.child("fence-before", wait=True)
    node = json.loads((root/"b"/"node-identity.json").read_text())
    identity = json.loads((root/"b"/"shellmcp_identity.json").read_text())
    query = urlencode({key: identity[key] for key in ("server_id","public_key","fingerprint")})
    queue_origin = "http://192.0.2.2:4300/admin/api/nodes/executor/queue/b"
    claim_status, _ = request([], queue_origin + "/durable-capability?" + query,
                              node["node_key"], None, method="GET")
    assert claim_status == 200, "exact enrolled B claim credential was not accepted in baseline"
    header = {"MCP-Protocol-Version": PROTOCOL, "Mcp-Method":"tools/call"}
    def matrix(phase):
        effects = {}
        def shell(label):
            marker = root / ("fence-" + phase + "-" + label)
            effects[label] = marker
            return {"cmd":"printf effect > " + str(marker), "timeout":3}
        def rpc(label, rid):
            code = 'return await mcp.tasks.start("shell:b", "shell_exec", ' + json.dumps(shell(label)) + ');'
            return mcp_request(rid,"exec",{"code":code})
        def relay(label):
            return {"target":"shell:b","tool":"shell_exec","arguments":shell(label),"background":True}
        def child(label, rid):
            effects[label] = "child-" + phase + "-" + label
            return mcp_request(rid, "echo", {"value":effects[label]})
        return [
            ("public-mcp", [], routes[0], recovery.bearer, rpc("public-mcp",90100), header),
            ("reader-direct-mcp", namespace, old_origin+"/mcp", recovery.bearer, rpc("reader-direct-mcp",90104), header),
            ("reader-ctl-relay", namespace, old_origin+"/mcp-relay/call", recovery.ctl, relay("reader-ctl-relay"), {}),
            ("reader-ctl-relay-alias", namespace, old_origin+"/mcp-relay/call_mcp_tool", recovery.ctl, relay("reader-ctl-relay-alias"), {}),
            ("reader-ctl-shell", namespace, old_origin+"/mcp-relay/shell_exec", recovery.ctl,
             {"target":"shell:b", **shell("reader-ctl-shell"), "background":True}, {}),
            ("public-child", [], recovery.child_url, recovery.bearer, child("public-child",90101), header),
            ("reader-direct-child", namespace, old_origin+"/server/agent-herder/mcp", recovery.bearer,
             child("reader-direct-child",90102), header),
            ("reader-direct-child-alias", namespace, old_origin+"/agent/agent-herder/mcp", recovery.bearer,
             child("reader-direct-child-alias",90103), header),
        ], effects

    def observed(effect):
        if isinstance(effect, Path):
            return effect.exists()
        return effect in (root/"b"/"child-invocations").read_text().splitlines()

    def send(row):
        label, ns, url, cred, body, headers = row
        if body.get("method") == "tools/call":
            headers = dict(headers, **{"Mcp-Name": body["params"]["name"]})
        return label, *request(ns, url, cred, body, headers)

    base, baseline_effects = matrix("authorized-baseline")
    for row in base:
        label, status, reply = send(row)
        rpc_error = reply.get("error")
        assert status in (200, 202) and not rpc_error, (label, status, rpc_error)
        print("FENCE baseline", label, status, flush=True)
    for label, effect in baseline_effects.items():
        wait_event("genuine baseline effect for "+label, lambda: observed(effect), 10)
    code, state = request(namespace, old_origin + DRAIN_ENDPOINT, recovery.ctl,
                         {"action":"begin", "reason":"qa-write-fence-matrix"})
    assert code == 200 and state.get("draining") is True
    effects = {}
    failures = []
    accepted = []
    try:
        # Keep A and B receipt routes live throughout. No public transport is
        # held and no process is replaced. Record whether A has observed B's
        # actual member drain before probing its independently reachable ingress.
        def writer_observes_drain():
            status, state = http_json("GET", "http://192.0.2.2:4300/admin/api/nodes",
                                      token=recovery.ctl, timeout=1)
            return status == 200 and any(row["name"] == "shell:b" and row.get("state") == "draining"
                                        for row in state["nodes"])
        wait_event("writer observes enrolled B drain before public probes", writer_observes_drain, 6)
        claim_status, denial = request([], queue_origin + "?" + query + "&timeout=1",
                                       node["node_key"], None, method="GET")
        assert claim_status == 403 and denial.get("detail") == "member poll does not match enrolled identity"
        print("FENCE authenticated alternate member queue claim explicitly refused", flush=True)
        for i, url in enumerate(routes):
            assert exact_read_once(url, recovery.bearer, retained, 90200+i) < 3
        (root/"a"/"executor-name").write_text("a")
        live_a = recovery.start("healthy-a-during-b-fence", executor="a")
        recovery.receipt(live_a, "healthy-a-during-b-fence", executor="a")
        fenced, effects = matrix("must-never-execute")
        with ThreadPoolExecutor(max_workers=8) as pool:
            for label, status, reply in pool.map(send, fenced):
                detail = reply.get("error") or reply.get("detail") or {}
                denied = "drain" in json.dumps(reply).lower() and (
                    status == 503 or isinstance(detail, dict) and (detail.get("data") or {}).get("executed") is False
                )
                result = reply.get("result") if isinstance(reply.get("result"),dict) else reply
                structured = result.get("structuredContent") or {}
                nested = structured.get("result") if isinstance(structured.get("result"),dict) else {}
                flags = {"drain_denied":denied,
                         "rpc_code":detail.get("code") if isinstance(detail,dict) else None,
                         "type":result.get("resultType") or nested.get("resultType"),
                         "status":result.get("status") or structured.get("status"),
                         "is_error":bool(result.get("isError")),
                         "task_admitted":any(bool(data.get("taskId") or data.get("job_id"))
                                             for data in (result, structured, nested))}
                print("FENCE drained", label, status, flags, flush=True)
                if flags["task_admitted"]:
                    accepted.append(label)
                terminal_failure = (flags["type"] == "complete" and flags["status"] == "failed"
                                    and not flags["task_admitted"])
                if not denied and not terminal_failure:
                    failures.append((label,status))
        committed = [label for label, effect in effects.items() if observed(effect)]
        print("FENCE effects during drain", committed, flush=True)
        assert not committed, ("forbidden code produced effects", committed)
        assert retained[2].read_text().splitlines() == [retained[1]]
    finally:
        code, result = request(namespace, old_origin + DRAIN_ENDPOINT, recovery.ctl, {"action":"cancel"})
        assert code == 200 and result.get("draining") is False
    wait_event("same enrolled writer route ready after cancel", recovery.connected, 10)
    recovery.shell("drain-cleared-independent-positive")
    deferred = [label for label, effect in effects.items() if observed(effect)]
    print("FENCE accepted while drained", accepted, "effects after cancel and new positive", deferred, flush=True)
    assert not accepted and not deferred and not failures, (accepted, deferred, failures)
