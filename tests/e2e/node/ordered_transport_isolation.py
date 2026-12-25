"""Diagnose real task transports in the disposable ordered-mesh fixture."""
from socket import create_connection

from ordered_ws_recovery import UpgradeReadFailure, wait_event


def exercise(root, recovery, namespaces, in_node, run, owner, nodes, retained, mesh_routes=False):
    # The caller asserts it is not in PID 1's network namespace before creating
    # either of these test-only peers. Scope every firewall change to a peer namespace.
    link = recovery.link
    if mesh_routes:
        ack = recovery.ingress({"settings": {"mesh_command_routes": {"shell:b": nodes[1]["node_id"]}}}, target="hub", tool="settings_set")
        assert ack.get("ok") is True, ack
    rules={0:[("192.0.2.3",4201),("192.0.2.3",4301),("192.0.2.1",4445)],
           1:[("192.0.2.2",4200),("192.0.2.2",4300)]}
    def port_open(address):
        try:
            with create_connection(address, timeout=1):
                return True
        except OSError:
            return False
    for index, routes in rules.items():
        with in_node(index):
            initial=[(ip, port, port_open((ip,port))) for ip,port in routes]
        assert any(is_open for _,_,is_open in initial), ("no pre-cut reachable peer direct ports", index, initial)
        for ip,port in routes:
            run(*namespaces[index][0], "iptables", "-I", "OUTPUT", "-p", "tcp", "-d", ip,
                "--dport", str(port), "-j", "REJECT", "--reject-with", "tcp-reset")
        with in_node(index):
            assert all(not port_open(address) for address in routes), ("peer TCP unexpectedly reachable", index)
        print("PEER DIRECT BLOCKED", index, initial, flush=True)
    assert all(owner(index)==nodes[0]["node_id"] for index in range(2))
    assert recovery.connected(), 'fixture outbound WebSocket must be active before the cut'
    retained_id=retained[0]
    direct_read=recovery.upgrade_read(retained_id)
    assert direct_read.get("taskId")==retained_id and direct_read.get("status")=="completed"
    recovery.receipt(retained, "ws-only-retained")
    accepted=recovery.start("ws-only-submit")
    print("WS-ONLY command accepted; verifying original receipt and one execution", flush=True)
    recovery.receipt(accepted, "ws-only-submit")
    try:
        link.cut()
        wait_event("writer no longer has the outbound WS", lambda: not recovery.connected(), 20)
        assert all(owner(index)==nodes[0]["node_id"] for index in range(2))
        print("MESH CONTROL STILL ACTIVE; TASK WS DISCONNECTED", flush=True)
        nonce="mesh-only-never-replay"
        try:
            isolated=recovery.start("mesh-only-submit", nonce=nonce)
        except AssertionError as error:
            assert not mesh_routes, ("the mesh command route was refused", error.args)
            result=error.args[0]
            failure=result[2] if isinstance(result,tuple) and len(result)>2 else None
            assert isinstance(failure,dict), type(failure).__name__
            body=failure.get("receipt") or {}
            print("MESH-ONLY command refusal", {k:body.get(k) for k in ("http_status","detail","executed","retryable","outcome")}, flush=True)
            assert body.get("http_status")==503 and body.get("executed") is False
            assert not (root/"b"/(nonce+".invocations")).exists(), "refused command executed"
        else:
            print("MESH-ONLY command accepted; verifying its receipt and one execution", flush=True)
            recovery.receipt(isolated,"mesh-only-submit")
        try:
            mesh_read=recovery.upgrade_read(retained_id)
        except UpgradeReadFailure as error:
            assert not mesh_routes, ("the mesh receipt route was refused", error.receipt)
            body=getattr(error,"receipt",None)
            print("MESH-ONLY receipt unavailable", type(error).__name__,
                  {k:body.get(k) for k in ("code","retryable","outcome","detail")} if isinstance(body,dict) else getattr(error,"code",None), flush=True)
            assert isinstance(body,dict) and body.get("code")=="owner_unavailable" and body.get("retryable") is True
        else:
            assert mesh_read.get("taskId")==retained_id and mesh_read.get("status")=="completed"
            print("MESH-ONLY original receipt verified", flush=True)
        assert accepted[2].read_text().splitlines()==[accepted[1]]
        assert retained[2].read_text().splitlines()==[retained[1]]
    finally:
        link.restore()
    wait_event("WS restored after mesh-only probe", recovery.connected, 75)
    recovery.receipt(retained, "post-cut original")
    recovery.receipt(accepted, "post-cut WS accepted")
