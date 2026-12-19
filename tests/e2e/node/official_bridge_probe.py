"""One strict planned replacement of actual official binaries, lab only."""
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path
from types import SimpleNamespace
import hashlib
import json
import os
import secrets
import time
from urllib.request import build_opener, Request, ProxyHandler

from gptadmin_node_manage import HANDOFF_ENDPOINT, canary_candidate, http_json, writer_handoff
from live_canary_native import MAX_RESPONSE, NoRedirect, metadata, PROTOCOL, exact_stdout
from ordered_ws_recovery import wait_event
from ordered_node_replacement import verify_process, validate_authority


def exact_read_once(url, bearer, accepted, rid):
    task_id, nonce, *_ = accepted
    data=json.dumps({"jsonrpc":"2.0","id":rid,"method":"tasks/get",
                     "params":{"taskId":task_id,"_meta":metadata()}}).encode()
    opener=build_opener(ProxyHandler({}),NoRedirect())
    req=Request(url,data=data,method="POST",headers={"Authorization":"Bearer "+bearer,
                "Content-Type":"application/json","Accept":"application/json",
                "Mcp-Method":"tasks/get","Mcp-Name":task_id,"MCP-Protocol-Version":PROTOCOL,
                "Connection":"close"})
    begin=time.monotonic()
    timeout = int(os.environ.get("GPTADMIN_QA_BRIDGE_REQUEST_TIMEOUT", "12"))
    assert timeout in (4, 12), "choose the strict continuity budget or the exploratory lab budget"
    with opener.open(req, timeout=timeout) as res:
        assert res.status==200, res.status
        raw=res.read(MAX_RESPONSE+1)
        assert len(raw)<=MAX_RESPONSE, 'oversized native receipt'
        reply=json.loads(raw)
    assert reply.get("jsonrpc")=="2.0" and reply.get("id")==rid and "error" not in reply, ("first read failed",reply.get("error",{}).get("code"))
    result=reply["result"]
    assert result.get("taskId")==task_id and result.get("status")=="completed"
    assert exact_stdout(result)==nonce+" b"
    return time.monotonic()-begin


def exercise(root, stack, recovery, processes, configs, nodes, candidate, previous,
             launch, stop, owner, auth_state, source, namespaces, retained, mesh, gate, settings, *,
             ingress_started=False, strict=False):
    from ordered_ingress import start_ingress
    if not ingress_started:
        start_ingress(root, namespaces[1][0], nodes, stack, stop)
    old=processes[0][1]
    reader=processes[1][1]
    d=root/"a"
    lock=stack.enter_context((d/"auth-continuity/runtime.lock").open("rb"))
    direct="http://192.0.2.2:4300"
    routes=(recovery.shell_url,settings.origin+"/mcp","https://localhost:4448/mcp")
    def authority():
        assert validate_authority(nodes[0]["node_id"],(owner(0),owner(1)),auth_state(0),auth_state(1),source)
    verify_process(old,previous,lock,d,settings,recovery.ctl)
    authority()
    for i,url in enumerate(routes):
        dt=exact_read_once(url,recovery.bearer,retained,92000+i)
        print("BASELINE first request",url,round(dt*1000),"ms",flush=True)
    candidate_commit = os.environ.get("GPTADMIN_QA_CANARY_COMMIT")
    if candidate_commit:
        # The release controller runs this exact production canary before draining A.
        # It must start the real candidate with only synthetic state while A owns the
        # original state and still answers through the public entry point.
        tracked = (d / "auth-continuity/state.json", d / "shellmcp_identity.json")
        def durable_bytes():
            return [hashlib.sha256(path.read_bytes()).digest() for path in tracked]
        before = durable_bytes()
        status, release = http_json("GET", direct + "/version", timeout=2)
        assert status == 200 and release["git_commit"] != candidate_commit, release
        canary = canary_candidate(candidate.parent.parent, candidate_commit, configs[0])
        assert canary == {"ok": True, "version": candidate_commit, "handoff_capable": True}
        assert old.poll() is None and durable_bytes() == before
        verify_process(old,previous,lock,d,settings,recovery.ctl)
        exact_read_once(routes[0],recovery.bearer,retained,92009)
        print("CANARY passed while official 1249 still owned state and answered; live auth and executor identity unchanged",flush=True)
    conflict=launch([candidate],d,dict(configs[0],GPTADMIN_HUB_PORT="4399"),index=0)
    wait_event("concurrent same-identity candidate refuses runtime lock",lambda: conflict.poll() is not None,12)
    assert conflict.returncode!=0 and old.poll() is None
    print("NO dual active authority; candidate exited",conflict.returncode, "while old active",flush=True)
    gated=False
    def connected():
        try:
            status,data=http_json("GET",direct+"/admin/api/nodes",token=recovery.ctl,timeout=2)
            return status==200 and any(row["name"]=="shell:b" and row.get("outbound_ws") is True and row.get("routing_ready") is True
                                      for row in data["nodes"])
        except (OSError,ValueError,TypeError):
            return False
    with ThreadPoolExecutor(max_workers=6) as pool:
        try:
            gate("close")
            gated=True
            cohorts=[pool.submit(exact_read_once,url,recovery.bearer,retained,92100+i) for i,url in enumerate(routes)]
            wait_event("all original reads wait before dispatch",lambda:gate("pending")>=3,5)
            wait_began=time.monotonic()
            writer_handoff(settings.origin,recovery.ctl,secrets.token_hex(16),wait_seconds=5)
            old.terminate()
            assert old.wait(timeout=12)==0
            assert reader.poll() is None
            authority()
            cohorts += [pool.submit(exact_read_once,url,recovery.bearer,retained,92200+i) for i,url in enumerate(routes)]
            wait_event("all fresh reads wait before dispatch while writer absent",lambda:gate("pending")>=6,5)
            new=launch([candidate],d,configs[0],index=0)
            processes[0]=(processes[0][0],new)
            assert old.returncode == 0 and reader.poll() is None
            def new_socket():
                try:
                    status,payload=http_json("GET",direct+HANDOFF_ENDPOINT,token=recovery.ctl,timeout=2)
                    return status==200 and payload["socket_inherited"] and payload["state"]=="idle" and Path(f"/proc/{new.pid}/exe").resolve()==candidate
                except (OSError,ValueError,TypeError):
                    return False
            wait_event("exact candidate active with inherited listener",new_socket,20)
            wait_event("original executor still alive and reattached before reopening ingress",connected,20)
            authority()
            verify_process(new,candidate,lock,d,SimpleNamespace(origin=direct,deadline=2),recovery.ctl)
            print("SLOTS old process exited before exact activated candidate owned runtime lock",flush=True)
            print("REOPEN gated reads", gate("pending"),"elapsed",round((time.monotonic()-wait_began)*1000),"ms",flush=True)
            gate("open")
            gated=False
            for i,future in enumerate(cohorts):
                duration = future.result(timeout=12)
                if strict:
                    assert duration < 3, ("writer first receipt budget", i, duration)
                print("FIRST-ATTEMPT RESPONSE",i,round(duration*1000),"ms, original receipt verified",flush=True)
        finally:
            if gated:
                gate("open")
    assert reader.poll() is None and retained[2].read_text().splitlines()==[retained[1]]
    assert retained[4].exists()
    fresh=recovery.start("post-bridge-executor-b")
    recovery.receipt(fresh,"post-bridge-executor-b")
    print("PASS six held first attempts, exact old TaskID, original executor uninterrupted, one invocation",flush=True)
