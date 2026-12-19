"""Strict official upgrade rehearsal, reader then writer, with private lab buffering."""
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path
from urllib.error import HTTPError
import hashlib
import time
from gptadmin_node_manage import http_json
from official_bridge_probe import exact_read_once, exercise as writer_exercise
from ordered_ws_recovery import wait_event
from ordered_ingress import start_ingress
from ordered_node_replacement import validate_authority


def assert_receipts_still_held(cohort, phase):
    # The Bridge reports held sockets, not the identities or results of MCP
    # reads. Observe the actual first attempts before waiting for a count that
    # cannot be reached once the original requests have already expired.
    finished = []
    for index, result in enumerate(cohort):
        if not result.done():
            continue
        if result.cancelled():
            outcome = "cancelled"
        else:
            error = result.exception()
            if isinstance(error, HTTPError):
                outcome = f"HTTP_{error.code}"
            else:
                outcome = type(error).__name__ if error is not None else "completed"
        finished.append(f"{index}:{outcome}")
    if finished:
        raise AssertionError(f"{phase}: first attempts ended while held: {', '.join(finished)}")


def exercise(root, stack, recovery, processes, configs, nodes, candidate, previous,
             launch, stop, owner, auth_state, source, namespaces, retained, mesh, gate, settings):
    start_ingress(root, namespaces[1][0], nodes, stack, stop)
    writer=processes[0][1]
    old=processes[1][1]
    assert Path(f"/proc/{writer.pid}/exe").resolve()==previous
    assert Path(f"/proc/{old.pid}/exe").resolve()==previous
    stable=root/"b"/"shellmcp_identity.json"
    old_hash=hashlib.sha256(stable.read_bytes()).digest()
    routes=(recovery.shell_url,settings.origin+"/mcp","https://localhost:4448/mcp")
    def authority():
        assert writer.poll() is None
        assert validate_authority(nodes[0]["node_id"],(owner(0),owner(1)),auth_state(0),auth_state(1),source)
    authority()
    for i,url in enumerate(routes):
        dt=exact_read_once(url,recovery.bearer,retained,93000+i)
        print("BASELINE",i,round(dt*1000),"ms",flush=True)
    t0=time.monotonic()
    def mark(label):
        print("PHASE",label,round((time.monotonic()-t0)*1000),"ms",flush=True)
    def connected():
        try:
            status,data=http_json("GET","http://192.0.2.2:4300/admin/api/nodes",token=recovery.ctl,timeout=2)
            return status==200 and any(row["name"]=="shell:b" and row.get("outbound_ws") is True
                                      and row.get("routing_ready") is True for row in data["nodes"])
        except (OSError,ValueError,TypeError):
            return False
    gated=False
    errors=[]
    with ThreadPoolExecutor(max_workers=6) as pool:
        try:
            gate("close")
            gated=True
            mark("gate closed")
            cohorts=[pool.submit(exact_read_once,url,recovery.bearer,retained,93100+i) for i,url in enumerate(routes)]
            wait_event("original requests waiting before dispatch",lambda:gate("pending")>=3,5)
            mark("all original reads primed")
            old.terminate()
            assert old.wait(timeout=12)==0
            mark("official old reader exited")
            assert_receipts_still_held(cohorts, "old reader exited")
            authority()
            cohorts += [pool.submit(exact_read_once,url,recovery.bearer,retained,93200+i) for i,url in enumerate(routes)]

            def fresh_reads_primed():
                assert_receipts_still_held(cohorts, "fresh reads waiting without reader")
                return gate("pending") >= 6

            wait_event("fresh requests primed while reader absent", fresh_reads_primed, 5)
            mark("fresh reads waiting without reader")
            new=launch([candidate],root/"b",configs[1],index=1)
            processes[1]=(processes[1][0],new)
            mark("patched reader launched")
            def listener():
                try:
                    status,_=http_json("GET","http://192.0.2.3:4301/healthz",timeout=1)
                    return status==200 and Path(f"/proc/{new.pid}/exe").resolve()==candidate
                except (OSError,ValueError):
                    return False
            wait_event("exact candidate reader listener",listener,15)
            mark("patched reader HTTP healthy")
            wait_event("reader outbound WS authenticated",connected,20)
            mark("patched reader WS routing ready")
            authority()
            gate("open")
            gated=False
            mark("gate open")
            for i,future in enumerate(cohorts):
                try:
                    ms=round(future.result(timeout=5)*1000)
                    print("FIRST-ATTEMPT RESPONSE",i,ms,"ms",flush=True)
                except Exception as error:
                    errors.append((i,type(error).__name__))
            print("STRICT-4S-ERRORS",errors,flush=True)
        finally:
            if gated:
                gate("open")
    authority()
    assert hashlib.sha256(stable.read_bytes()).digest()==old_hash
    recovery.receipt(retained,"post-reader-replacement-original")
    assert retained[2].read_text().splitlines()==[retained[1]]
    print("SAME writer PID, SAME executor stable identity, EXACT original receipt once; strict errors",errors,flush=True)
    assert not errors, errors
    writer_exercise(root, stack, recovery, processes, configs, nodes, candidate, previous,
                    launch, stop, owner, auth_state, source, namespaces, retained, mesh, gate, settings,
                    ingress_started=True)
