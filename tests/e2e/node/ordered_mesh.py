"""Two real GPTAdmin Nodes behind disposable TLS nginx and a signed roster.
Run in a fresh network namespace: sudo unshare -n python3 ordered_mesh.py NODE MESH_BIN_DIR
Add --member-recovery for meshd, native enrollment and same-generation reader recovery.
"""
import argparse
from contextlib import ExitStack, contextmanager
import ctypes
import base64
import http.client
from importlib import import_module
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


def main(root, stack, binary, mesh, member_recovery=False, ws_recovery=False, previous_binary=None, client_access=False, recover_reader=None, routing_writer=None, update=None, reconnect_only=False, writer_crash=False, commit_handoff=False, node_replacement=False, legacy_transition=False, legacy_lifecycle=False, reader_staged=False, third_member=False, expose_recovery=False, fleet=False, connection_rights=False):
    try:
        assert os.stat("/proc/self/ns/net").st_ino != os.stat("/proc/1/ns/net").st_ino
    except PermissionError:
        import socket
        assert {name for _, name in socket.if_nameindex()} == {"lo"}
    if previous_binary is not None:
        assert member_recovery and ws_recovery and previous_binary != binary
    if client_access:
        assert member_recovery and previous_binary is None
    initial_binary = previous_binary or binary
    run("ip", "link", "set", "lo", "up")
    run("ip","link","add","lan","type","bridge")
    run("ip","addr","add","192.0.2.1/24","dev","lan")
    run("ip","link","set","lan","up")
    namespaces = []
    for i in range(3 if third_member else 2):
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
    browser_password = secrets.token_hex(24)
    ca = root / "ca"
    run("openssl","req","-x509","-newkey","rsa:2048","-nodes","-days","1","-subj","/CN=T11","-keyout",str(ca)+".key","-out",str(ca))
    signer = mesh / "mesh-roster"
    def keygen(path):
        run(signer,"keygen","--key",path)
        return Path(str(path)+".pub").read_text().strip()
    domain = keygen(root/"domain.key")
    # A third member is the fleet shape: the writer, a loopback-only member no
    # ingress can route to, and the reader that owns the public ingress.
    names = "abc" if third_member else "ab"
    priorities = (0, 2, 1) if third_member else (0, 1)
    nodes = []
    peers = []
    for i, name in enumerate(names):
        d = root/name
        d.mkdir(mode=0o700)
        node_id = keygen(d/"node.key")
        addr = f"192.0.2.{i+2}"
        nodes.append(dict(name=name,node_id=node_id,priority=priorities[i],roles=["candidate"],addrs_hint=[f"{addr}:{4100+i}"]))
        peers.append(dict(id=node_id,server_name=f"{name}.test",internal_hub_url=f"https://{addr}:{4200+i}"))
        run("openssl","req","-newkey","rsa:2048","-nodes","-subj",f"/CN={name}.test","-keyout",d/"tls.key","-out",d/"req")
        (d/"ext").write_text(f"subjectAltName=DNS:{name}.test\nextendedKeyUsage=serverAuth,clientAuth\n")
        run("openssl","x509","-req","-in",d/"req","-CA",ca,"-CAkey",str(ca)+".key","-CAcreateserial","-days","1","-extfile",d/"ext","-out",d/"tls.crt")
    relays = []
    relay_binary = os.environ.get("GPTADMIN_QA_MESH_COMMANDS")
    if relay_binary:
        from mesh_commands import RELAY_URL, start_relay
        start_relay(root, relay_binary, stack, stop)
        relays = [{"url": RELAY_URL, "class": "own"}]
        for node in nodes:
            node["relay_url"] = RELAY_URL
    now = int(time.time())
    draft = dict(domain_id="t11", format="mesh-roster/2", serial=1, issued_at=now,
                 expires_at=now+86400, max_staleness=86400, revoked_nodes=[], nodes=nodes, relays=relays)
    (root/"draft").write_text(json.dumps(draft))
    (root/"signed").write_bytes(run(signer,"sign",root/"draft","--key",root/"domain.key"))
    if node_replacement or legacy_transition or legacy_lifecycle:
        sys.path.insert(0, str(Path(__file__).resolve().parents[3]/'scripts'))
        from ordered_node_replacement import Settings, activated_command, start_listeners
        settings = Settings()
        listener, gate = start_listeners(stack, in_node, mesh/'ingress', stop, settings)
    def launch(args,d,env,index=None):
        log=stack.enter_context((d/"dev.log").open("ab"))
        fds = ()
        if (node_replacement or legacy_transition or legacy_lifecycle) and d == root/'a' and len(args) == 1 and env.get('GPTADMIN_HUB_PORT') == '4300':
            args, fds = activated_command(args[0], listener.fileno())
        p=sp.Popen(namespaces[i if index is None else index][0]+args,cwd=d,env=env,stdout=log,stderr=log,pass_fds=fds)
        stack.callback(stop,p)
        return p
    planned_reader = node_replacement and os.environ.get("GPTADMIN_QA_OFFICIAL_BRIDGE") == "planned"
    if planned_reader:
        from official_planned_reader import start_member_bridge
        start_member_bridge(root, stack, in_node(1), namespaces[1][0], stop)
    processes = []
    configs = []
    for i, node in enumerate(nodes):
        name=node["name"]
        d=root/name
        env=dict(common, HOME=str(d))
        if client_access and i == 1:
            env['GPTADMIN_ACTION_SYNC_WAIT_MS'] = '1'
        cfg=dict(key_path=str(d/"node.key"),domain_pubkey=domain,roster_file=str(root/"signed"),roster_cache=str(d/"cache"),status_file=str(d/"status"),use_n0_public_relays=False,bind_addr=node["addrs_hint"][0])
        (d/"mesh.json").write_text(json.dumps(cfg))
        if member_recovery:
            daemon = dict(cfg, socket_path=str(d/"core.sock"), load_interval_secs=2)
            (d/"meshd.toml").write_text("\n".join(f"{key} = {json.dumps(value)}" for key, value in daemon.items())
                                         + f'\n[services]\ngptadmin-control = "{d}/control.sock"\n')
            if relay_binary:
                with (d/'meshd.toml').open('a') as f:
                    print(f'\n[stream_services]\ngptadmin-hub = "{d}/hub.sock"', file=f)
            if update and i == 1:
                with (d/'meshd.toml').open('a') as f:
                    print(f'gptadmin-update = "{d}/update.sock"', file=f)
            meshd = launch([mesh/"meshd","--config",d/"meshd.toml"],d,env)
        else:
            meshd = launch([mesh/"mesh-node","--config",d/"mesh.json"],d,env)
        cfg=dict(node_id=node["node_id"],peers=peers,status_file=str(d/"status"),tls_key_file=str(d/"tls.key"),tls_cert_file=str(d/"tls.crt"),tls_ca_file=str(ca))
        # This fixture supervises the observer separately from the Node process.
        cfg['node_config'] = str(d/'mesh.json')
        if member_recovery:
            cfg.update(mesh_socket=str(d/"core.sock"), service_socket=str(d/"control.sock"))
        (d/"ordered.json").write_text(json.dumps(cfg))
        if ws_recovery:
            env.update(SHELL_DEFAULT_HOME=str(d), SHELL_DEFAULT_CWD=str(d),
                       SHELL_DEFAULT_USER="root")
            # Optional short local poll window for comparing exact releases.
            # The normal production-length window is the default.
            if "GPTADMIN_QA_POLL_MAX" in os.environ:
                env["MCP_RELAY_POLL_MAX_TIMEOUT"] = os.environ["GPTADMIN_QA_POLL_MAX"]
            if i == 1:
                from ordered_ws_recovery import child_config
                env["SHELLMCP_MCP_CONFIG"] = str(child_config(d))
        env.update(GPTADMIN_ROOT=str(d),GPTADMIN_CONFIG_DIR=str(d),GPTADMIN_MESH_MODE="ordered",GPTADMIN_HUB_HOST="127.0.0.1" if third_member and i == 2 else "0.0.0.0",GPTADMIN_HUB_PORT=str(4300+i),GPTADMIN_ENV_FILE=str(d/"absent"),SHELL_NAME=name,CTL_TOKEN=token,SHELL_TOKEN=secrets.token_hex(24),OAUTH_CLIENT_SECRET=token, PUBLIC_ORIGIN="https://qa.test",MCP_RESOURCE="https://qa.test/mcp",GPTADMIN_AUTH_MODE="writer" if i == 0 else "reader",GPTADMIN_READER_OFFLINE_SHARED_SIGNER="1",GPTADMIN_EXPOSE_BASE_DOMAIN="dev.test",SHELLMCP_SELF_REPAIR_DISABLE="1",GPTADMIN_INSTRUCTION_CONTEXT_REQUIRED="0")
        if relay_binary and i == 1:
            # A reader learns no route to its writer's executor; this is its HTTPS fallback.
            env["GPTADMIN_NODE_PEERS"] = json.dumps({"shell:a": {"url": "https://localhost:4444", "connect_to": "192.0.2.1"}})
        if planned_reader and i == 1:
            env.update(GPTADMIN_HUB_HOST="127.0.0.1", GPTADMIN_HUB_PORT="4311")
            if os.environ.get("GPTADMIN_QA_TRACE_ENROLLED_CAPABILITY"):
                # Simulate only the systemd invocation environment; the
                # challenge still targets the actual native PID and enrolled peer.
                env["INVOCATION_ID"] = secrets.token_hex(16)
        if os.environ.get("GPTADMIN_QA_TRACE_WRITER_ACK") == "1":
            # The disposable native pair is not run by the host unit manager.
            # Supply distinct fixture InvocationIDs, but use real live PIDs.
            env["INVOCATION_ID"] = secrets.token_hex(16)
        if member_recovery:
            env.update(GPTADMIN_NODE_PUBLIC_URL="https://localhost:4443" if ws_recovery and i == 0 else f"https://localhost:{4444+i}",
                       GPTADMIN_NODE_WRITER_CONNECT_TO="192.0.2.1",
                       GPTADMIN_NODE_HEARTBEAT_INTERVAL_S="1")
        if connection_rights:
            # The older fallback would admit an OAuth client by itself.
            env['GPTADMIN_READER_OFFLINE_SHARED_SIGNER'] = '0'
        if client_access or expose_recovery or connection_rights:
            env.update(ADMIN_PASSWORD=browser_password, GPTADMIN_PUBLIC_DIR=str(binary.parent.parent / 'public'))
        if i:
            env["GPTADMIN_AUTH_SOURCE_ID"] = source
        elif commit_handoff or node_replacement:
            (d/'ordered-control.json.epoch').write_text('1')
            env['GPTADMIN_QA_COMMIT_BIN'] = str(mesh)
        env['GPTADMIN_MESH_ROSTER_BIN'] = str(signer)
        processes.append((meshd, launch([routing_writer if routing_writer and i == 0 else initial_binary],d,env)))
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
    wait("initial signed-roster owner",lambda:all(owner(i)==nodes[0]["node_id"] for i in range(len(nodes))))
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
    ws_location = ""
    if ws_recovery:
        from ordered_ws_recovery import UpgradeLink
        link = UpgradeLink(("127.0.0.1", 4446), ("192.0.2.2", 4300))
        stack.callback(link.close)
        ws_location = "location = /admin/api/nodes/connect { proxy_pass http://127.0.0.1:4446; }"
    # B's heartbeat and auth sync are not public MCP task traffic. The
    # stable writer is reachable during this peer-only handoff.
    peer_maintenance = ("location /admin/api/nodes/ { proxy_pass http://192.0.2.2:4300; } "
                        "location /admin/api/auth-snapshot/ { proxy_pass http://192.0.2.2:4300; } "
                        "location = /version { proxy_pass http://192.0.2.2:4300; }"
                        if planned_reader else "")
    member_ingress_listen = "" if ws_recovery else "listen 192.0.2.1:4443 ssl;"
    writer_port = 4302 if node_replacement or legacy_transition or legacy_lifecycle else 4300
    staged_address = '127.0.0.1:4449' if node_replacement or legacy_transition or legacy_lifecycle else '192.0.2.3:4447'
    fixed_mcp = 'location = /mcp { proxy_pass http://192.0.2.2:4302; }' if node_replacement or legacy_transition or legacy_lifecycle else ''
    successor_origin = ''
    if fleet:
        # Model the pinned tunnel to the loopback-only successor on the isolated LAN.
        launch(['socat', 'TCP4-LISTEN:4312,bind=192.0.2.4,reuseaddr,fork', 'TCP4:127.0.0.1:4302'],
               root/'c', common, index=2)
        successor_origin = f'''server {{ listen 127.0.0.1:4446 ssl; listen 192.0.2.1:4446 ssl;
          ssl_certificate {root}/nginx.crt; ssl_certificate_key {root}/nginx.key;
          location / {{ proxy_pass http://192.0.2.4:4312; }} }}'''
    config = root/"nginx.conf"
    # A root-mapped user namespace has no worker UID to drop to.
    single_uid = os.geteuid() == 0 and Path('/proc/self/uid_map').read_text().split()[2] == '1'
    config.write_text(f'''pid {root}/nginx.pid;
{'user root; master_process off;' if single_uid else ''}
error_log {root}/startup.log info;
events {{ worker_connections 64; }}
http {{
  client_body_temp_path {root}/body;
  proxy_temp_path {root}/proxy;
  fastcgi_temp_path {root}/fastcgi;
  uwsgi_temp_path {root}/uwsgi;
  scgi_temp_path {root}/scgi;
  map $http_upgrade $connection_upgrade {{ default upgrade; '' close; }}
  proxy_http_version 1.1;
  proxy_set_header Host $http_host;
  proxy_set_header Upgrade $http_upgrade;
  proxy_set_header Connection $connection_upgrade;
  log_format qa '$upstream_addr $upstream_status $uri $status $request_time $msec';
  access_log {root}/access.log qa;
  error_log {root}/error.log info;
  upstream nodes {{ server 192.0.2.2:{writer_port}; server 192.0.2.3:4301 backup; }}
  {successor_origin}
  server {{ listen 127.0.0.1:4448 ssl; ssl_certificate {root}/nginx.crt; ssl_certificate_key {root}/nginx.key;
    location / {{ proxy_next_upstream off; proxy_pass http://{staged_address}; }}
  }}
  server {{ listen 127.0.0.1:4443 ssl; {member_ingress_listen} ssl_certificate {root}/nginx.crt; ssl_certificate_key {root}/nginx.key;
    {ws_location}
    {peer_maintenance}
    location / {{ proxy_pass http://nodes; }}
  }}
  server {{ listen 127.0.0.1:4444 ssl; listen 192.0.2.1:4444 ssl; ssl_certificate {root}/nginx.crt; ssl_certificate_key {root}/nginx.key;
    {ws_location}
    {fixed_mcp}
    location / {{ proxy_pass http://192.0.2.2:4300; }}
  }}
  server {{ listen 127.0.0.1:4445 ssl; listen 192.0.2.1:4445 ssl; ssl_certificate {root}/nginx.crt; ssl_certificate_key {root}/nginx.key;
    location / {{ proxy_pass http://192.0.2.3:4301; }}
  }}
}}''')
    nginx=sp.Popen(["nginx","-c",str(config),"-g","daemon off;"],stdout=sp.DEVNULL)
    stack.callback(stop,nginx)
    if ws_recovery:
        # Route the member's real TLS connections at TCP level, like the live
        # failover ingress. The public test client keeps its ordinary route.
        ingress_link = UpgradeLink(("192.0.2.1", 4443), ("127.0.0.1", 4443))
        stack.callback(ingress_link.close)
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
        # The durable writer route is the same failover ingress used by clients.
        # A returning coordinator must recover the member WS without a restart.
        joined = perform_join("https://localhost:4443", grant["grant"],
                              root/"b"/"node-identity.json", "b",
                              ["https://localhost:4445"], "192.0.2.1", None)
        assert joined["writer_id"] == source
        i = 1
        processes[1] = (processes[1][0], launch([binary if legacy_transition or legacy_lifecycle else initial_binary], root/"b", configs[1]))
        def reader_ready():
            state = auth_state(1)
            return state["writer_id"] == source and state["read_only"] and not state["pending"] and state["generation"] > 0
        wait("enrolled ordered reader maintains its own snapshot", reader_ready)
        if fleet:
            stop(processes[2][1])
            status, grant = http_json('POST', 'https://localhost:4444/admin/api/nodes/grant',
                                      token=token, body=dict(name='shell:c', ttl_minutes=5))
            assert status == 200, ('successor grant', status)
            joined = perform_join('https://localhost:4443', grant['grant'], root/'c'/'node-identity.json',
                                  'c', ['https://localhost:4446'], '192.0.2.1', None)
            assert joined['writer_id'] == source
            processes[2] = (processes[2][0], launch([initial_binary], root/'c', configs[2], index=2))
            def synced():
                generation = auth_state(0)['generation']
                return all(s['writer_id'] == source and s['read_only'] and not s['pending'] and
                           s['generation'] == generation for s in (auth_state(1), auth_state(2)))
            wait('both enrolled readers synchronized', synced)
        generation_before = auth_state(0)["generation"]
        assert auth_state(1)["generation"] == generation_before
        if recover_reader:
            stop(processes[1][1])
            return recover_reader(root/'b', configs[1], namespaces[1][1], admins[0],
                                  lambda: reader_ready() and not auth_state(0)['read_only'] and all(owner(j) == nodes[0]['node_id'] for j in (0, 1)),
                                  lambda: ids(0))
        # Use the actual enrolled node credential against the reader's actual
        # TLS endpoint. A replicated membership must never accept this loop.
        identity = json.loads((root/"b"/"node-identity.json").read_text())
        def reader_rejects_member_connection():
            connection = http.client.HTTPSConnection("localhost", 4445, timeout=5,
                             context=ssl.create_default_context(cafile=str(root/"nginx.crt")))
            try:
                connection.request("GET", "/admin/api/nodes/connect", headers={
                    "Authorization": "Bearer " + identity["node_key"],
                    "Connection": "Upgrade", "Upgrade": "websocket",
                    "Sec-WebSocket-Version": "13",
                    "Sec-WebSocket-Key": base64.b64encode(os.urandom(16)).decode()})
                response = connection.getresponse()
                if response.status == 401:
                    return False  # ordered membership replication is still bootstrapping
                assert response.status == 503, ("ordered reader accepted member connection", response.status)
                return True
            finally:
                connection.close()
        if previous_binary is None:
            wait("ordered reader rejects member WebSocket", reader_rejects_member_connection)
            print("Native enrollment and reader WebSocket ownership fence verified", flush=True)
        else:
            print("Native enrollment on previous release verified", flush=True)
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
    if update:
        return update(root, stack, namespaces, nodes, processes, configs, admins[0], in_node, owner, reader_ready)
    if routing_writer and not reconnect_only:
        from ordered_ingress import start_ingress, routed
        start_ingress(root, namespaces[1][0], nodes, stack, stop)
        wait('ordered nginx', lambda: routed('/mcp', 'invalid', dict(jsonrpc='2.0', method='tools/list', id=1))[0] == 401)
        peer = nodes[0]['node_id']
        with in_node(1):
            try:
                with urlopen('http://127.0.0.1:4301/_gptadmin/ingress-readyz?role=coordinator&peer=' + peer, timeout=5) as reply:
                    assert reply.status == 204 and reply.headers['X-GPTAdmin-Writer'] == peer
                    admission = 204
            except HTTPError as exc:
                admission = exc.code
        assert owner(0) == owner(1) == peer and reader_ready() and not auth_state(0)['read_only']
        marker = secrets.token_hex(12)
        probe = dict(target='shell:a', tool='shell_exec', arguments=dict(
            argv=['/bin/sh', '-c', 'printf ' + marker + '; readlink /proc/self/ns/net'], timeout=5, run_as_user='root'))
        status, result = routed('/mcp-relay/call', admins[0], probe)
        line = (root/'writer.log').read_text().splitlines()[-1]
        if routing_writer != binary:
            assert admission == 403 and status == 503 and line == '127.0.0.1:4301 /mcp-relay/call 503', (admission, status, line)
            assert routed('/admin/api/nodes/heartbeat', identity['node_key'], {'state':'ready'})[0] == 503
            assert (root/'writer.log').read_text().splitlines()[-1].startswith('- ')
            print('Mixed writer: admission 403, independent reader rejects shell 503, heartbeat not dispatched')
            return
        assert admission == 204 and status == 200 and line.startswith('192.0.2.2:4300 '), (admission, status, line)
        expected = os.readlink(namespaces[0][1])
        assert expected != os.readlink(namespaces[1][1])
        assert exact_stdout(result) == marker + expected + '\n', result.get('status')
        print('Admission 204, reader nginx -> writer, matching nonce and physical writer netns', expected)
        heartbeat = '/admin/api/nodes/heartbeat'
        body = dict(state='ready', snapshot_revision=auth_state(1)['generation'], storage_ok=True)
        assert routed(heartbeat, identity['node_key'], body)[0] == 200
        mismatch = dict(body, local_name='shell:a', local_id=source)
        assert routed(heartbeat, identity['node_key'], mismatch)[0] == 403
        assert routed('/admin/api/nodes/disable', token, dict(node_id=identity['node_id']))[0] == 200
        assert routed(heartbeat, identity['node_key'], body)[0] == 403
        print('Enrolled heartbeat 200; wrong executor and disabled member both denied 403')
        return
    if client_access:
        from client_access_ordered import AtomicAccess
        from ordered_ingress import start_ingress, routed
        start_ingress(root, namespaces[1][0], nodes, stack, stop)
        def routed_initialize():
            status, response = routed('/mcp', admins[0], dict(jsonrpc='2.0', id=1, method='initialize', params=dict(
                protocolVersion='2025-03-26', capabilities={}, clientInfo=dict(name='writer-ingress', version='1'))))
            return status == 200 and 'result' in response
        def independent(phase):
            assert routed_initialize(), (phase, 'public MCP admission')
            assert routed('/mcp', 'invalid', {'jsonrpc':'2.0','method':'tools/list','id':2})[0] == 401
            probe = dict(target='shell:b', tool='system_resource_summary', arguments={})
            status, result = routed('/mcp-relay/call', admins[0], probe)
            if status == 200 and result['status'] in ('running', 'queued'):
                receipt = '/mcp-relay/job/' + result['job_id']
                assert routed(receipt + '?ack=1', admins[0])[0] == 503
                def finished():
                    nonlocal status, result
                    status, result = routed(receipt + '?detail=full', admins[0])
                    assert status == 200, (phase, 'read local receipt', status)
                    return result['status'] not in ('running', 'queued')
                wait(phase + ' local resource result', finished)
            assert status == 200 and result['status'] == 'completed' and 'resource sample for b' in json.dumps(result), (phase, status, (result or {}).get('status'), list((result or {}).get('response') or {}))
            assert routed('/mcp-relay/call', admins[0], dict(probe, target='shell:a'))[0] == 503
            assert routed('/mcp-relay/call', admins[0], dict(probe, tool='shell_exec'))[0] == 503
            assert routed('/mcp', admins[0], {'jsonrpc':'2.0','method':'tools/call','id':3})[0] == 503
            assert routed(heartbeat, identity['node_key'], heartbeat_body)[0] == 503
            assert auth_state(1)['generation'] == generation_before
            print(phase, 'public MCP and local resource read succeeded; invalid token, remote target and mutations denied', flush=True)
        wait('reader-side nginx selects the writer for MCP', routed_initialize)
        assert '192.0.2.2:4300 /mcp 200' in (root/'writer.log').read_text()
        assert owner(0) == owner(1) == nodes[0]['node_id'] and reader_ready() and not auth_state(0)['read_only']
        heartbeat = '/admin/api/nodes/heartbeat'
        heartbeat_body = {'state':'ready', 'snapshot_revision':auth_state(1)['generation'], 'storage_ok':True}
        status, rejection = http_json('POST', 'https://localhost:4445' + heartbeat, token=identity['node_key'], body=heartbeat_body)
        assert status == 409 and nodes[0]['node_id'] in rejection['detail'], ('reader heartbeat fence', status, rejection.get('detail'))
        status, _ = routed(heartbeat, identity['node_key'], heartbeat_body)
        assert status == 200, ('writer-aware heartbeat', status)
        wait('native heartbeat through writer ingress', lambda: any(
            line.startswith('192.0.2.2:4300 200 ' + heartbeat + ' 200 ') for line in (root/'access.log').read_text().splitlines()))
        initialize()
        print('Agreed writer: native member heartbeat and authenticated MCP initialize verified', flush=True)
        access = AtomicAccess(token, context)
        access.prepare()
        access.browser(browser_password)
        from oauth_ordered import consent_gate
        final_digest = consent_gate(root, browser_password)

        # Registration recovery and the access receipt both predate the last rotation.
        # Equal generations alone can still describe that older snapshot.
        def rotation_replicated():
            slot = auth_state(1)['slot']
            store = root/nodes[1]['name']/'auth-continuity'/f'slot-{slot}'/'mcp_tokens_state.json'
            return any(t.get('token_digest') == final_digest for t in json.loads(store.read_text())['tokens'].values())
        wait("ordered access receipt replicated", access.verify)
        wait("final OAuth refresh rotation replicated", rotation_replicated)
        generation_before = auth_state(0)["generation"]
        wait("ordered access generation replicated", lambda: auth_state(1)["generation"] == generation_before)
        print('OAuth sync checkpoint', generation_before, 'reader', auth_state(1)['generation'], flush=True)
        print('rotation present at checkpoint', rotation_replicated(), flush=True)
    route=ingress(dict(action="create",target="a",port=8100))["id"]
    initialize()
    assert f"192.0.2.2:{writer_port}" in (root/"access.log").read_text().splitlines()[-1]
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
    if member_recovery and not ws_recovery:
        execute_member("before-outage")
    if ws_recovery:
        from ordered_ws_recovery import Recovery
        recovery = Recovery(root, admins[0], token, ingress, lambda: processes[1][1],
                            lambda: processes[0][1], link)
        def local_executor_ready():
            with in_node(1):
                status, inventory = http_json("GET", "http://127.0.0.1:4301/servers",
                                              token=token, timeout=5)
            if status != 200:
                return False
            rows = [row for row in inventory["servers"] if row["server_id"] == "shell:b"]
            return len(rows) == 1 and rows[0]["status"] == "online" and rows[0]["meta"].get("approved") is True
        # Generic Node enrollment intentionally does not approve the shell
        # identity. A fast initial poll can otherwise make this fixture depend
        # on startup ordering. Exercise the normal owner approval explicitly.
        expected_id = json.loads((root/"b"/"shellmcp_identity.json").read_text())["server_id"]
        observed = []
        def observed_executor():
            status, inventory = http_json("GET", "https://localhost:4444/servers", token=token, timeout=5)
            if status != 200:
                return False
            rows = [row for row in inventory["servers"] if row["server_id"] == "shell:b"]
            if not rows or not rows[0].get("meta", {}).get("server_id"):
                return False
            assert len(rows) == 1 and rows[0]["meta"]["server_id"] == expected_id
            observed[:] = rows
            return True
        wait("writer observed the fixture's exact executor identity", observed_executor)
        if observed[0]["status"] == "awaiting_approval":
            ingress({"server_id": "shell:b"}, tool="approve_pending_server")
        try:
            wait("enrolled reader physical executor ready", local_executor_ready)
        except AssertionError:
            for index in (0, 1):
                with in_node(index):
                    status, inventory = http_json("GET", f"http://127.0.0.1:{4300+index}/servers",
                                                  token=token, timeout=5)
                print("inventory", index, "HTTP", status, "rows",
                      [{"server_id": row.get("server_id"), "status": row.get("status"),
                        "approved": row.get("meta", {}).get("approved")}
                       for row in inventory.get("servers", []) if row.get("server_id") == "shell:b"], flush=True)
            print("member queue HTTP observations:", [line for line in (root/"access.log").read_text().splitlines()
                  if "/admin/api/nodes/executor/queue/" in line][-12:], flush=True)
            for index in (0, 1):
                log = root / nodes[index]["name"] / "dev.log"
                print("queue errors", index, [line.split("queue poll failed:", 1)[-1][:300]
                      for line in log.read_text().splitlines() if "queue poll failed:" in line][-8:], flush=True)
            raise
        recovery.bind_child()
        generation_before = auth_state(0)["generation"]
        wait("reader settled after fixture owner setup",
             lambda: auth_state(1)["generation"] == generation_before and reader_ready())
        from ordered_ws_recovery import wait_event
        wait_event("initial authenticated writer WebSocket", recovery.connected, 75)
        if expose_recovery:
            from expose_recovery import exercise
            exercise(root, stack, namespaces, in_node, wait, stop, ingress, context, browser_password)
            return
        if connection_rights:
            from connection_rights_ordered import Fleet, exercise
            exercise(Fleet(root, processes, configs, launch, stop, in_node, wait, context, token, browser_password,
                           owner, nodes, reader_ready), binary, previous_binary)
            return
        # Preserve a real accepted TaskID across both upgrades.
        retained = recovery.start("pre-restart-retained")
        recovery.receipt(retained, "pre-restart")
        if os.environ.get("GPTADMIN_QA_TRANSPORT_ONLY") == "1":
            from ordered_transport_isolation import exercise
            return exercise(root, recovery, namespaces, in_node, run, owner, nodes, retained, mesh_routes=bool(relay_binary))
        if relay_binary:
            from mesh_commands import exercise
            return exercise(root, namespaces, in_node, run, nodes, processes, launch, stop, configs, mesh, token, admins[0])
        if legacy_lifecycle:
            from planned_legacy_handoff import exercise
            exercise(root, stack, recovery, processes, configs, nodes, binary, previous_binary,
                     launch, stop, owner, auth_state, source, namespaces, retained, mesh, gate, settings)
            return
        if legacy_transition:
            from legacy_transition import exercise
            exercise(root, stack, recovery, processes, configs, nodes, binary, previous_binary,
                     launch, stop, owner, auth_state, source, namespaces, retained, mesh, gate, settings)
            return
        if node_replacement:
            exercise = import_module({"1": "official_bridge_probe", "both": "official_combined_bridge_probe", "planned": "official_planned_reader"}.get(os.environ.get("GPTADMIN_QA_OFFICIAL_BRIDGE"), "ordered_node_replacement")).exercise
            exercise(root, stack, recovery, processes, configs, nodes, binary, previous_binary,
                     launch, stop, owner, auth_state, source, namespaces, retained, mesh, gate, settings)
            return
        if writer_crash or commit_handoff:
            from ordered_writer_crash import exercise
            exercise(root, stack, recovery, processes, configs, nodes, binary, previous_binary,
                     launch, stop, owner, reader_ready, reader_rejects_member_connection, namespaces, retained,
                     mesh if commit_handoff else None)
            return
        if reader_staged:
            from ordered_reader_stage import exercise
            exercise(root, recovery, processes, configs, nodes, binary, previous_binary,
                     launch, stop, owner, reader_ready, reader_rejects_member_connection, retained)
            return
        if previous_binary is None:
            recovery.cycle("initial")
        if reconnect_only:
            recovery.sticky_ingress_cycle(ingress_link)
            recovery.receipt(retained, 'retained-after-reconnect')
            assert reader_ready() and all(owner(j)==nodes[0]['node_id'] for j in (0,1))
            assert all(p.poll() is None for pair in processes for p in pair)
            print('PASS stable writer, link cut and sticky reader refusal, original task receipts and fresh shell/child calls exactly once', flush=True)
            return
        # A Node-only restart preserves the signed roster and task ledger.
        # With --upgrade-from the two replacements use the exact candidate
        # binary rather than restarting the same image.
        suffix = "upgrade" if previous_binary is not None else "restart"

        def writer_drain(name, *args):
            from gptadmin_node_manage import drain_begin, drain_cancel, drain_wait_ready
            with in_node(0):
                return {"begin": drain_begin, "wait_ready": drain_wait_ready, "cancel": drain_cancel}[name](
                    "http://127.0.0.1:4300", token, *args)

        for index, phase in ((1, "reader-" + suffix), (0, "writer-" + suffix)):
            prober = None
            if previous_binary is not None:
                from ordered_ws_recovery import UpgradeProber, upgrade_fixture_topology
                prober = UpgradeProber(recovery, retained[0], writer_down=index == 0, writers=3,
                                       phase=phase, topology=lambda: upgrade_fixture_topology(nodes, processes, owner))

            def replace():
                if prober is not None: prober.mark('before_old_hub_stop')
                stop(processes[index][1])
                if prober is not None: prober.mark('old_hub_stopped')
                # The namespace is named explicitly: launch() would otherwise fall back
                # to the index of an earlier loop and start the node in its peer's netns.
                processes[index] = (processes[index][0],
                                    launch([binary], root/nodes[index]["name"], configs[index], index))
                try:
                    wait("exact replacement image " + phase, exact_image)
                except AssertionError:
                    # The node's own log says why a replacement left or never came up.
                    process = processes[index][1]
                    log = root / nodes[index]["name"] / "dev.log"
                    image = Path(f"/proc/{process.pid}/exe").resolve() if process.poll() is None else None
                    print("replacement", phase, "exit", process.poll(), "image", image, flush=True)
                    print("node log tail:", log.read_text().splitlines()[-30:] if log.exists() else "missing", flush=True)
                    raise
                wait("reader authority after " + phase, reader_ready)
                if prober is not None: prober.mark("replacement_ready")

            def exact_image():
                process = processes[index][1]
                return process.poll() is None and Path(f"/proc/{process.pid}/exe").resolve() == binary

            if index == 1 and previous_binary is not None:
                # The supported upgrade fences the legacy reader: the public writer drain
                # is begun and verified before the old reader stops and cancelled only
                # after the reader has recovered under that fence.
                from ordered_ws_recovery import writer_drain_fence
                with writer_drain_fence(writer_drain):
                    replace()
                    wait_event("reader WebSocket under writer fence", recovery.connected, 75)
            else:
                replace()
            if prober is not None:
                wait("writer healthy after " + phase, lambda: http_json("GET", "https://localhost:4444/healthz", timeout=2)[0] == 200)
                prober.healthy_at = time.monotonic()
            if index == 1 and previous_binary is not None:
                wait("upgraded reader rejects member WebSocket", reader_rejects_member_connection)
            # Keep the continuous upgrade probes alive through the deliberate
            # WebSocket cut. The gated task below already has its original ID;
            # concurrent writes may instead lose their first receipt. Only an
            # explicit pre-dispatch refusal can be retried; never replay an
            # unknown outcome to make the rolling-upgrade gate green.
            recovery.cycle(phase)
            recovery.receipt(retained, phase + "-old-task")
            if prober is not None:
                prober.judge(phase, require_refusal=True)
                prober = None
            if client_access:
                wait("access receipt after " + phase, access.verify)
        recovery.sticky_ingress_cycle(ingress_link)
        if client_access:
            wait("access receipt after sticky ingress", access.verify)
    if client_access:
        assert auth_state(0)['generation'] == auth_state(1)['generation'] == generation_before
        stop(processes[0][1])
        access.writer_down()
        assert routed(heartbeat, identity['node_key'], {'state':'ready'})[0] == 503
        assert (root/'writer.log').read_text().splitlines()[-1].startswith('- '), 'request dispatched without agreement'
    for p in processes[0]: stop(p)
    wait("alternate owner",lambda:owner(1)==nodes[1]["node_id"])
    assert [x["id"] for x in ingress(dict(action="list"))["exposures"]].count(route)==1
    initialize()
    assert "192.0.2.3:4301" in (root/"access.log").read_text().splitlines()[-1]
    print("nginx alternate: same consumer sees exactly one route",flush=True)
    if member_recovery:
        execute_member("during-outage")
        wait("native coordinator authority promotion", lambda: not auth_state(1)["read_only"])
        if client_access:
            print('promotion generation', auth_state(1)['generation'], 'expected', generation_before, flush=True)
            assert rotation_replicated()
            independent('peer down')
            access.retry_on_promoted_writer()
            assert auth_state(1)["generation"] == generation_before
        # Observe the embedded executor itself; its per-process queue token is
        # deliberately different from SHELL_TOKEN. Keep the production 55s poll
        # budget, and distinguish pre-promotion requests from new forwarding.
        idle_start = time.time()
        log_offset = (root/"access.log").stat().st_size
        idle_deadline = time.monotonic() + 60
        while time.monotonic() < idle_deadline:
            assert processes[1][1].poll() is None, "promoted Node stopped during idle observation"
            time.sleep(.25)
        with (root/"access.log").open("rb") as log:
            log.seek(log_offset)
            idle_lines = log.read().decode().splitlines()
        forwarded_idle = []
        for line in idle_lines:
            fields = line.split()
            if "/admin/api/nodes/executor/queue/b" not in fields:
                continue
            # nginx records completion epoch after request duration. Ignore a
            # request already sent while this node was still a reader.
            if float(fields[-1]) - float(fields[-2]) >= idle_start:
                forwarded_idle.append(line)
        assert not forwarded_idle, ("promoted coordinator forwarded its idle queue", forwarded_idle)
        execute_member("after-idle-promotion")
        print("Promoted reader: 60s idle window without former-writer forwarding; executor still runs work", flush=True)
    i=0
    d=root/"a"
    observer = [mesh/"meshd", "--config", d/"meshd.toml"] if member_recovery else [mesh/"mesh-node", "--config", d/"mesh.json"]
    if client_access:
        # The old process is reachable before its observer. Its old local
        # writer image must not count as an independent authority decision.
        os.utime(d/'status', (1, 1))
        launch([binary],d,configs[0])
        wait('returning Hub reachable', lambda: http_json('GET', 'https://localhost:4444/healthz', timeout=5)[0] == 200)
        assert routed(heartbeat, identity['node_key'], heartbeat_body)[0] == 503
        assert (root/'writer.log').read_text().splitlines()[-1].startswith('- ')
        assert access.request(4444, access.path, extra={'X-GPTAdmin-Expected-Writer':nodes[0]['node_id']})[0] == 503
        assert auth_state(0)['generation'] == auth_state(1)['generation'] == generation_before
        print('Stale returning writer denied at ingress and destination before dispatch', flush=True)
    launch(observer,d,dict(common, HOME=str(d)))
    if not client_access:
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
        if client_access:
            wait("access receipt after primary return", access.verify)
            wait('restored writer ingress', routed_initialize)
            print('Reader-side nginx: writer heartbeat, MCP admission, no dispatch on lost agreement and verified return', flush=True)
            # Keep both Hubs and nginx reachable while partitioning meshd UDP.
            for direction in ('INPUT', 'OUTPUT'):
                run(*namespaces[1][0], 'iptables', '-I', direction, '-p', 'udp', '-j', 'DROP')
            wait('two isolated local coordinator views', lambda: all(owner(j)==nodes[j]['node_id'] for j in range(2)))
            wait('isolated local snapshot', lambda: not auth_state(1)['read_only'])
            independent('mesh partition')
            assert auth_state(0)['generation'] == generation_before
            print("Native ordered access receipt survived both restarts, failover and primary return", flush=True)


if __name__ == "__main__":
    os.umask(0o077)
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("binary", type=Path)
    parser.add_argument("mesh", type=Path)
    parser.add_argument("--member-recovery", action="store_true")
    parser.add_argument("--expose-recovery", action="store_true")
    parser.add_argument("--ws-recovery", action="store_true")
    parser.add_argument('--reconnect-only', action='store_true', help='Exercise enrolled client redial without Node replacement or role changes')
    scenario = parser.add_mutually_exclusive_group()
    scenario.add_argument('--writer-crash', action='store_true', help='Rehearse writer crash, candidate and rollback without request replay')
    scenario.add_argument('--commit-handoff', action='store_true', help='Isolated stagedcommit build only')
    scenario.add_argument('--node-replacement', action='store_true', help='Replace and restore the whole staged writer Node')
    scenario.add_argument('--legacy-transition', action='store_true', help='Find the first unsupported 1238 writer transition step')
    scenario.add_argument('--legacy-lifecycle', action='store_true', help='Test full-drain same-host legacy handoff')
    scenario.add_argument('--reader-staged', action='store_true', help='Upgrade and roll back only the reader under native MCP traffic')
    scenario.add_argument('--connection-rights', action='store_true', help='Leader killed and access revoked with the executor check on; add --upgrade-from for an older version beside')
    parser.add_argument("--upgrade-from", type=Path)
    parser.add_argument("--client-access", action="store_true")
    parser.add_argument("--routing-writer", type=Path, help='Run only shared ingress with this writer binary')
    args = parser.parse_args()
    if args.legacy_lifecycle and (not args.member_recovery or not args.ws_recovery or not args.upgrade_from or args.legacy_transition or args.writer_crash or args.node_replacement or args.commit_handoff or args.reconnect_only or args.routing_writer or args.client_access):
        parser.error('--legacy-lifecycle requires --upgrade-from --member-recovery --ws-recovery')
    if args.legacy_transition and (not args.member_recovery or not args.ws_recovery or not args.upgrade_from or args.writer_crash or args.node_replacement or args.commit_handoff or args.reconnect_only or args.routing_writer or args.client_access):
        parser.error('--legacy-transition requires --upgrade-from --member-recovery --ws-recovery')
    if args.node_replacement and (not args.member_recovery or not args.ws_recovery or not args.upgrade_from or args.writer_crash or args.commit_handoff or args.reconnect_only or args.routing_writer or args.client_access):
        parser.error('--node-replacement requires --upgrade-from --member-recovery --ws-recovery')
    if args.commit_handoff and (not args.member_recovery or not args.ws_recovery or args.upgrade_from or args.reconnect_only or args.routing_writer or args.client_access):
        parser.error('--commit-handoff requires only --member-recovery --ws-recovery')
    if args.reconnect_only and (not args.ws_recovery or args.upgrade_from or args.client_access):
        parser.error('--reconnect-only requires --ws-recovery without upgrade or client-access')
    if args.routing_writer and (not args.member_recovery or (args.ws_recovery and not args.reconnect_only) or args.client_access):
        parser.error('--routing-writer requires only --member-recovery')
    if args.ws_recovery and not args.member_recovery:
        parser.error("--ws-recovery requires --member-recovery")
    if args.expose_recovery and not args.ws_recovery:
        parser.error("--expose-recovery requires --ws-recovery and --member-recovery")
    if args.expose_recovery and (args.upgrade_from or args.writer_crash or args.commit_handoff or args.node_replacement or args.legacy_transition or args.legacy_lifecycle or args.reader_staged or args.reconnect_only or args.routing_writer or args.client_access):
        parser.error("--expose-recovery cannot be combined with other scenario flags")
    if args.upgrade_from and not args.ws_recovery:
        parser.error("--upgrade-from requires --ws-recovery")
    if args.writer_crash and (not args.upgrade_from or not args.member_recovery or not args.ws_recovery or args.reconnect_only or args.routing_writer or args.client_access):
        parser.error('--writer-crash requires --upgrade-from --member-recovery --ws-recovery')
    if args.reader_staged and (not args.upgrade_from or not args.member_recovery or not args.ws_recovery or args.reconnect_only or args.routing_writer or args.client_access):
        parser.error('--reader-staged requires --upgrade-from --member-recovery --ws-recovery')
    if args.connection_rights and (not args.member_recovery or not args.ws_recovery or args.client_access or args.routing_writer):
        parser.error('--connection-rights requires --member-recovery --ws-recovery')
    if args.client_access and (not args.member_recovery or args.upgrade_from):
        parser.error("--client-access requires --member-recovery and both upgraded nodes")
    with TemporaryDirectory(prefix="gptadmin-t11-") as tmp, ExitStack() as resources:
        main(Path(tmp), resources, args.binary.resolve(strict=True), args.mesh.resolve(strict=True),
             member_recovery=args.member_recovery, ws_recovery=args.ws_recovery,
             previous_binary=args.upgrade_from.resolve(strict=True) if args.upgrade_from else None,
             client_access=args.client_access, routing_writer=args.routing_writer.resolve(strict=True) if args.routing_writer else None,
             reconnect_only=args.reconnect_only, writer_crash=args.writer_crash, commit_handoff=args.commit_handoff,
             node_replacement=args.node_replacement, legacy_transition=args.legacy_transition, legacy_lifecycle=args.legacy_lifecycle,
             reader_staged=args.reader_staged, expose_recovery=args.expose_recovery, connection_rights=args.connection_rights)
