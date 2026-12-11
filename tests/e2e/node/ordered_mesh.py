"""Two real GPTAdmin Nodes behind disposable TLS nginx and a signed roster.
Run in a fresh network namespace: sudo unshare -n python3 ordered_mesh.py NODE MESH_BIN_DIR
Add --member-recovery for meshd, native enrollment and same-generation reader recovery.
"""
from contextlib import ExitStack, contextmanager
import ctypes
import json
import ssl
import os
from pathlib import Path
import secrets
import subprocess as sp
import sys
from tempfile import TemporaryDirectory
import time
from urllib.request import Request, urlopen
from urllib.error import HTTPError, URLError


def run(*args, **kw):
    return sp.run(args, check=True, capture_output=True, **kw).stdout


def wait(label, predicate):
    end = time.monotonic() + 45
    while time.monotonic() < end:
        try:
            if predicate():
                return
        except HTTPError as e:
            raise AssertionError((e.code, e.read()[:500])) from e
        except (FileNotFoundError, URLError):
            pass
        time.sleep(.25)
    raise AssertionError(label)


def stop(proc):
    proc.terminate()
    try:
        proc.wait(timeout=8)
    except sp.TimeoutExpired:
        proc.kill()
        proc.wait()


def main(root, stack, binary, mesh, member_recovery=False):
    assert os.stat("/proc/self/ns/net").st_ino != os.stat("/proc/1/ns/net").st_ino
    run("ip", "link", "set", "lo", "up")
    run("ip","link","add","lan","type","bridge")
    run("ip","addr","add","192.0.2.1/24","dev","lan")
    run("ip","link","set","lan","up")
    namespaces = []
    for i in range(2):
        keeper = sp.Popen(["unshare","-n","sleep","infinity"])
        stack.callback(stop, keeper)
        path = f"/proc/{keeper.pid}/ns/net"
        wait("private node namespace",lambda:os.stat(path).st_ino!=os.stat("/proc/self/ns/net").st_ino)
        ns = ["nsenter","-t",str(keeper.pid),"-n"]
        host = f"lan{i}"
        run("ip","link","add",host,"type","veth","peer","name","peer")
        run("ip","link","set","peer","netns",str(keeper.pid))
        run("ip","link","set",host,"master","lan")
        run("ip","link","set",host,"up")
        run(*ns,"ip","link","set","lo","up")
        run(*ns,"ip","addr","add",f"192.0.2.{i+2}/24","dev","peer")
        run(*ns,"ip","link","set","peer","up")
        namespaces.append((ns,path))
    @contextmanager
    def in_node(i):
        setns = ctypes.CDLL(None,use_errno=True).setns
        with open("/proc/self/ns/net","rb",buffering=0) as original, open(namespaces[i][1],"rb",buffering=0) as target:
            if setns(target.fileno(),0)!=0: raise OSError(ctypes.get_errno(),"enter node netns")
            try: yield
            finally:
                if setns(original.fileno(),0)!=0: raise OSError(ctypes.get_errno(),"leave node netns")
    run("openssl","req","-x509","-newkey","rsa:2048","-nodes","-days","1","-subj","/CN=localhost","-addext","subjectAltName=DNS:localhost","-keyout",root/"nginx.key","-out",root/"nginx.crt")
    common = dict(PATH=os.environ["PATH"], NO_PROXY="*", GOMAXPROCS="1", SSL_CERT_FILE=str(root/"nginx.crt"))
    token = secrets.token_hex(24)
    ca = root / "ca"
    run("openssl","req","-x509","-newkey","rsa:2048","-nodes","-days","1","-subj","/CN=T11","-keyout",str(ca)+".key","-out",str(ca))
    signer = mesh / "mesh-roster"
    def keygen(path):
        run(signer,"keygen","--key",path)
        return Path(str(path)+".pub").read_text().strip()
    domain = keygen(root/"domain.key")
    nodes = []
    peers = []
    for i, name in enumerate("ab"):
        d = root/name
        d.mkdir(mode=0o700)
        node_id = keygen(d/"node.key")
        addr = f"192.0.2.{i+2}"
        nodes.append(dict(name=name,node_id=node_id,priority=i,roles=["candidate"],addrs_hint=[f"{addr}:{4100+i}"]))
        peers.append(dict(id=node_id,server_name=f"{name}.test",internal_hub_url=f"https://{addr}:{4200+i}"))
        run("openssl","req","-newkey","rsa:2048","-nodes","-subj",f"/CN={name}.test","-keyout",d/"tls.key","-out",d/"req")
        (d/"ext").write_text(f"subjectAltName=DNS:{name}.test\nextendedKeyUsage=serverAuth,clientAuth\n")
        run("openssl","x509","-req","-in",d/"req","-CA",ca,"-CAkey",str(ca)+".key","-CAcreateserial","-days","1","-extfile",d/"ext","-out",d/"tls.crt")
    (root/"draft").write_text(json.dumps(dict(domain_id="t11",version=1,issued_at_hlc=dict(physical_ms=1,logical=0),nodes=nodes,relays=[])))
    (root/"signed").write_bytes(run(signer,"sign",root/"draft","--key",root/"domain.key"))
    def launch(args,d,env):
        log=stack.enter_context((d/"dev.log").open("ab"))
        p=sp.Popen(namespaces[i][0]+args,cwd=d,env=env,stdout=log,stderr=log)
        stack.callback(stop,p)
        return p
    processes = []
    configs = []
    for i, node in enumerate(nodes):
        name=node["name"]
        d=root/name
        env=dict(common, HOME=str(d))
        cfg=dict(key_path=str(d/"node.key"),domain_pubkey=domain,roster_file=str(root/"signed"),roster_cache=str(d/"cache"),status_file=str(d/"status"),use_n0_public_relays=False,bind_addr=node["addrs_hint"][0])
        (d/"mesh.json").write_text(json.dumps(cfg))
        if member_recovery:
            daemon = dict(cfg, socket_path=str(d/"core.sock"), load_interval_secs=2)
            (d/"meshd.toml").write_text("\n".join(f"{key} = {json.dumps(value)}" for key, value in daemon.items())
                                         + f'\n[services]\ngptadmin-control = "{d}/control.sock"\n')
            meshd = launch([mesh/"meshd","--config",d/"meshd.toml"],d,env)
        else:
            meshd = launch([mesh/"mesh-node","--config",d/"mesh.json"],d,env)
        cfg=dict(node_id=node["node_id"],peers=peers,status_file=str(d/"status"),tls_key_file=str(d/"tls.key"),tls_cert_file=str(d/"tls.crt"),tls_ca_file=str(ca))
        if member_recovery:
            cfg.update(mesh_socket=str(d/"core.sock"), service_socket=str(d/"control.sock"))
        (d/"ordered.json").write_text(json.dumps(cfg))
        env.update(GPTADMIN_ROOT=str(d),GPTADMIN_CONFIG_DIR=str(d),GPTADMIN_MESH_MODE="ordered",GPTADMIN_HUB_HOST="0.0.0.0",GPTADMIN_HUB_PORT=str(4300+i),GPTADMIN_ENV_FILE=str(d/"absent"),SHELL_NAME=name,CTL_TOKEN=token,SHELL_TOKEN=secrets.token_hex(24),OAUTH_CLIENT_SECRET=token, PUBLIC_ORIGIN="https://qa.test",MCP_RESOURCE="https://qa.test/mcp",GPTADMIN_AUTH_MODE="writer" if i == 0 else "reader",GPTADMIN_READER_OFFLINE_SHARED_SIGNER="1",GPTADMIN_EXPOSE_BASE_DOMAIN="dev.test",SHELLMCP_SELF_REPAIR_DISABLE="1",GPTADMIN_INSTRUCTION_CONTEXT_REQUIRED="0")
        if member_recovery:
            env.update(GPTADMIN_NODE_PUBLIC_URL=f"https://localhost:{4444+i}",
                       GPTADMIN_NODE_WRITER_CONNECT_TO="192.0.2.1",
                       GPTADMIN_NODE_HEARTBEAT_INTERVAL_S="1")
        if i:
            env["GPTADMIN_AUTH_SOURCE_ID"] = source
        processes.append((meshd, launch([binary],d,env)))
        configs.append(env)
        if i == 0:
            identity = d / "shellmcp_identity.json"
            wait("writer identity", identity.exists)
            source = json.loads(identity.read_text())["server_id"]
    def owner(i):
        return json.loads((root/nodes[i]["name"]/"status").read_text())["roles"]["coordinator"]["owner_node_id"]
    def issue_admin(i):
        req=Request(f"http://127.0.0.1:{4300+i}/admin/api/mcp/issue-token",json.dumps(dict(client_id="ordered-fixture",role="admin",ttl_days=1)).encode(),headers={"Authorization":"Bearer "+token,"Content-Type":"application/json"})
        with in_node(i), urlopen(req,timeout=5) as resp:
            return json.load(resp)["access_token"]
    wait("initial signed-roster owner",lambda:all(owner(i)==nodes[0]["node_id"] for i in range(2)))
    admins = []
    def provision():
        admins.append(issue_admin(0))
        return True
    wait("administrator provisioning", provision)
    admins *= 2
    def call(i, args):
        req=Request(f"http://127.0.0.1:{4300+i}/mcp-relay/call",json.dumps(dict(target="hub",tool="expose_service",arguments=args)).encode(),headers={"Authorization":"Bearer "+admins[i],"Content-Type":"application/json"})
        try:
            with in_node(i), urlopen(req,timeout=5) as resp:
                data=json.load(resp)
        except HTTPError as e:
            raise AssertionError((i,args["action"],e.code,e.read()[:300])) from e
        assert data["status"] == "completed", (args["action"],data.get("error"))
        return data["response"]
    def ids(i):
        return [x["id"] for x in call(i,dict(action="list"))["exposures"]]
    config = root/"nginx.conf"
    config.write_text(f'''pid {root}/nginx.pid;
events {{ worker_connections 64; }}
http {{
  map $http_upgrade $connection_upgrade {{ default upgrade; '' close; }}
  proxy_http_version 1.1;
  proxy_set_header Upgrade $http_upgrade;
  proxy_set_header Connection $connection_upgrade;
  log_format qa '$upstream_addr $upstream_status';
  access_log {root}/access.log qa;
  error_log {root}/error.log info;
  upstream nodes {{ server 192.0.2.2:4300; server 192.0.2.3:4301 backup; }}
  server {{ listen 127.0.0.1:4443 ssl; ssl_certificate {root}/nginx.crt; ssl_certificate_key {root}/nginx.key;
    location / {{ proxy_pass http://nodes; }}
  }}
  server {{ listen 127.0.0.1:4444 ssl; listen 192.0.2.1:4444 ssl; ssl_certificate {root}/nginx.crt; ssl_certificate_key {root}/nginx.key;
    location / {{ proxy_pass http://192.0.2.2:4300; }}
  }}
  server {{ listen 127.0.0.1:4445 ssl; listen 192.0.2.1:4445 ssl; ssl_certificate {root}/nginx.crt; ssl_certificate_key {root}/nginx.key;
    location / {{ proxy_pass http://192.0.2.3:4301; }}
  }}
}}''')
    nginx=sp.Popen(["nginx","-c",str(config),"-g","daemon off;"],stdout=sp.DEVNULL,stderr=sp.DEVNULL)
    stack.callback(stop,nginx)
    def auth_state(i):
        return json.loads((root/nodes[i]["name"]/"auth-continuity"/"state.json").read_text())
    if member_recovery:
        # Owner enrollment through the shipped management helper and real TLS.
        # The reader must maintain itself; no snapshot exporter or cron is used.
        sys.path.insert(0, str(Path(__file__).resolve().parents[3]/"scripts"))
        from gptadmin_node_manage import http_json, perform_join
        from live_canary_native import exact_stdout, metadata, native_rpc
        os.environ["SSL_CERT_FILE"] = str(root/"nginx.crt")
        wait("enrollment ingress", lambda: http_json("GET", "https://localhost:4444/healthz", timeout=2)[0] == 200)
        stop(processes[1][1])
        status, grant = http_json("POST", "https://localhost:4444/admin/api/nodes/grant",
                                 token=token, body=dict(name="shell:b", ttl_minutes=5))
        assert status == 200, ("owner grant", status)
        joined = perform_join("https://localhost:4444", grant["grant"],
                              root/"b"/"node-identity.json", "b",
                              ["https://localhost:4445"], "192.0.2.1", None)
        assert joined["writer_id"] == source
        i = 1
        processes[1] = (processes[1][0], launch([binary], root/"b", configs[1]))
        def reader_ready():
            state = auth_state(1)
            return state["writer_id"] == source and state["read_only"] and not state["pending"] and state["generation"] > 0
        wait("enrolled ordered reader maintains its own snapshot", reader_ready)
        generation_before = auth_state(0)["generation"]
        assert auth_state(1)["generation"] == generation_before
        print("Native enrollment: authenticated heartbeat bootstrapped the ordered reader", flush=True)
    else:
        sync_script=Path(__file__).resolve().parents[3]/"scripts/gptadmin_auth_sync.py"
        sync_env=dict(common, GPTADMIN_AUTH_SYNC_WRITER_TOKEN=token, CTL_TOKEN=token, SSL_CERT_FILE=str(root/"nginx.crt"))
        options=["--writer-url","https://localhost:4444","--writer-connect-to","192.0.2.1","--reader-url","http://127.0.0.1:4301","--source-id",source,"--status-file",str(root/"sync-status"),"--interval","1","--max-age","30","--timeout","5","--allow-loopback-http"]
        def sync():
            result=sp.run(namespaces[1][0]+[sys.executable,str(sync_script),"once"]+options,env=sync_env,capture_output=True,text=True)
            if result.returncode:
                raise AssertionError("native sync failed: "+result.stdout+result.stderr)
            return True
        wait("native snapshot sync",sync)
        state=json.loads((root/"sync-status").read_text())
        assert state["writer_id"] == source and state["generation"] > 0 and state["last_success"]
        print("Native authenticated sync acknowledged and read back",flush=True)
    context=ssl.create_default_context(cafile=str(root/"nginx.crt"))
    def ingress(args, target="hub", tool="expose_service"):
        req=Request("https://localhost:4443/mcp-relay/call",json.dumps(dict(target=target,tool=tool,arguments=args)).encode(),headers={"Authorization":"Bearer "+admins[0],"Content-Type":"application/json"})
        try:
            with urlopen(req,context=context,timeout=10) as response:
                data=json.load(response)
        except HTTPError as e:
            body = e.read()
            if target != "hub" and e.code == 503:
                try:
                    receipt = json.loads(body)
                except ValueError:
                    receipt = {}
                # Retry only an explicit pre-execution rejection, never an unknown delivery.
                if receipt.get("executed") is False and receipt.get("retryable") is True:
                    raise URLError("executor has not accepted the request") from e
            raise AssertionError(f"nginx HTTP {e.code}: {body[:2000]!r}; {(root/'error.log').read_text()}") from e
        if target == "hub":
            assert data["status"] == "completed", data.get("error")
            return data["response"]
        return data
    def initialize():
        body=dict(jsonrpc="2.0",id=1,method="initialize",params=dict(protocolVersion="2025-03-26",capabilities={},clientInfo=dict(name="isolated-qa",version="1")))
        req=Request("https://localhost:4443/mcp",json.dumps(body).encode(),headers={"Authorization":"Bearer "+admins[0],"Content-Type":"application/json","Accept":"application/json, text/event-stream"})
        with urlopen(req,context=context,timeout=10) as response:
            result=json.load(response)
        assert "result" in result, "MCP initialize failed"
    wait("nginx ready",lambda: ingress(dict(action="list"))["exposures"] == [])
    route=ingress(dict(action="create",target="a",port=8100))["id"]
    initialize()
    assert "192.0.2.2:4300" in (root/"access.log").read_text().splitlines()[-1]
    wait("route replicated",lambda:route in ids(1))
    print("nginx primary: created one route",flush=True)
    def execute_member(phase):
        marker = "ordered-member-" + phase + "-" + secrets.token_hex(8)
        accepted = None
        def completed():
            nonlocal accepted
            if accepted is None:
                result = ingress(dict(argv=["/usr/bin/printf", marker], timeout=5, run_as_user="root"),
                                 target="shell:b", tool="shell_exec")
                if exact_stdout(result) is not None:
                    assert exact_stdout(result) == marker, (phase, result)
                    return True
                # A returned task is already accepted. Read that exact task;
                # polling must never submit the command again.
                assert result.get("status") in ("running", "queued"), (phase, result)
                accepted = result.get("job_id")
                assert isinstance(accepted, str) and accepted, (phase, result)
            task = native_rpc("https://localhost:4443/mcp", admins[0], "tasks/get",
                              {"taskId": accepted, "_meta": metadata()}, 10)
            assert task.get("taskId") == accepted, (phase, task)
            if task.get("status") == "working":
                return False
            assert task.get("status") == "completed", (phase, task)
            assert exact_stdout(task) == marker, (phase, task)
            return True
        wait("member shell operation: " + phase, completed)
        print("Native member shell operation: " + phase, flush=True)
    if member_recovery:
        execute_member("before-outage")
    for p in processes[0]: stop(p)
    wait("alternate owner",lambda:owner(1)==nodes[1]["node_id"])
    assert [x["id"] for x in ingress(dict(action="list"))["exposures"]].count(route)==1
    initialize()
    assert "192.0.2.3:4301" in (root/"access.log").read_text().splitlines()[-1]
    print("nginx alternate: same consumer sees exactly one route",flush=True)
    if member_recovery:
        execute_member("during-outage")
        wait("native coordinator authority promotion", lambda: not auth_state(1)["read_only"])
    i=0
    d=root/"a"
    observer = [mesh/"meshd", "--config", d/"meshd.toml"] if member_recovery else [mesh/"mesh-node", "--config", d/"mesh.json"]
    launch(observer,d,dict(common, HOME=str(d)))
    launch([binary],d,configs[0])
    wait("primary restored",lambda:owner(0)==nodes[0]["node_id"] and owner(1)==nodes[0]["node_id"])
    wait("restored ingress",lambda:[x["id"] for x in ingress(dict(action="list"))["exposures"]].count(route)==1 and "192.0.2.2:4300" in (root/"access.log").read_text().splitlines()[-1])
    initialize()
    print("nginx primary restored; route remains unique; both upstreams observed",flush=True)
    if member_recovery:
        wait("reader authority restored without restart or newer snapshot", reader_ready)
        assert auth_state(1)["generation"] == generation_before == auth_state(0)["generation"]
        execute_member("after-return")
        request = Request("https://localhost:4445/mcp",
                          json.dumps(dict(jsonrpc="2.0", id=2, method="initialize",
                                          params=dict(protocolVersion="2025-03-26", capabilities={},
                                                      clientInfo=dict(name="member-recovery", version="1")))).encode(),
                          headers={"Authorization": "Bearer " + admins[0], "Content-Type": "application/json",
                                   "Accept": "application/json, text/event-stream"})
        with urlopen(request, context=context, timeout=10) as response:
            assert "result" in json.load(response)
        print("Same-generation reader recovery and original MCP caller verified", flush=True)


if __name__ == "__main__":
    os.umask(0o077)
    with TemporaryDirectory(prefix="gptadmin-t11-") as tmp, ExitStack() as resources:
        main(Path(tmp),resources,Path(sys.argv[1]).resolve(),Path(sys.argv[2]).resolve(),
             member_recovery="--member-recovery" in sys.argv[3:])
