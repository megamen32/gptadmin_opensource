"""Loopback-only site fixture. Real nginx and published Bridge; synthetic peers only."""
from collections import Counter
from concurrent.futures import ThreadPoolExecutor
from contextlib import ExitStack
from http.client import HTTPConnection
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import os
from pathlib import Path
import socket
import subprocess
import sys
import tempfile
import threading
import time

CLIENT_TIMEOUT=4
HOST="qa-ingress.test"
TOKEN="Bearer fixture-only"
# The test caller supplies a bridge extracted from an official, checksum-
# verified baseline package. Never point this disposable fixture at a live proxy.
BRIDGE=Path(sys.argv[1]).resolve() if len(sys.argv)==2 else None
URIS=("/mcp","/bootstrap/read")


def wait(check,timeout=2):
    stop=time.monotonic()+timeout
    while time.monotonic()<stop:
        try:
            if check():
                return
        except (OSError,ValueError):
            pass
        time.sleep(.025)
    raise AssertionError("bounded wait failed")


def configure(root,p,bridge,authority,writer,alternate):
    for name in ("body","proxy","fastcgi","uwsgi","scgi"):
        (root/name).mkdir()
    return f"""
pid {root}/nginx.pid;
master_process off;
error_log {root}/error.log;
events {{ worker_connections 64; }}
http {{
    client_body_temp_path {root}/body;
    proxy_temp_path {root}/proxy;
    fastcgi_temp_path {root}/fastcgi;
    uwsgi_temp_path {root}/uwsgi;
    scgi_temp_path {root}/scgi;
    access_log {root}/access.log;
    map $approved_writer $approved_destination {{
        default 127.0.0.1:1;
        approved-a normal;
    }}
    upstream normal {{
       server 127.0.0.1:{writer};
       server 127.0.0.1:{alternate} backup;
    }}
    server {{
        listen 127.0.0.1:{p};
        server_name {HOST};
        location = /healthz {{ return 200 ordinary; }}
        location @no_writer {{ return 503; }}
        location = /_gptadmin/resolve-writer {{
            internal;
            proxy_method GET;
            proxy_pass_request_body off;
            proxy_pass_request_headers off;
            proxy_set_header Content-Length "";
            proxy_set_header X-GPTAdmin-Original-URI $request_uri;
            proxy_next_upstream off;
            proxy_read_timeout 3s;
            proxy_pass http://127.0.0.1:{bridge}/authority;
        }}
        location / {{
            if (-f {root}/admission-paused) {{ return 503; }}
            auth_request /_gptadmin/resolve-writer;
            auth_request_set $approved_writer $upstream_http_x_gptadmin_writer;
            error_page 403 500 =503 @no_writer;
            proxy_set_header Host $http_host;
            proxy_set_header X-GPTAdmin-Expected-Writer $approved_writer;
            proxy_next_upstream off;
            proxy_buffering off;
            proxy_pass http://$approved_destination;
        }}
    }}
}}
"""


def main():
    assert os.readlink("/proc/self/ns/net")!=os.readlink("/proc/1/ns/net"),"must run in isolated netns"
    assert BRIDGE is not None and BRIDGE.is_file(), "send the exact baseline bridge script path"
    assert os.readlink("/proc/self/ns/net") != os.readlink("/proc/1/ns/net"), "use a fresh network namespace"
    assert [name for _,name in socket.if_nameindex()]==["lo"],"no ordinary interfaces allowed"
    lock=threading.Lock()
    observations=[]
    effects=[]
    accepted_origins=[]
    context={"proof":"authorized"}
    class Base(BaseHTTPRequestHandler):
        def log_message(self,*a): pass
        def respond(self,status,payload=b"",headers=()):
            self.send_response(status)
            for k,v in headers:self.send_header(k,v)
            self.send_header("Content-Length",str(len(payload)))
            self.end_headers(); self.wfile.write(payload)
    class Authority(Base):
        def do_GET(self):
            assert self.path=="/authority",self.path
            with lock:
                observations.append((self.command,self.headers.get("X-GPTAdmin-Original-URI"),
                                     self.headers.get("Authorization"),self.headers.get("Cookie"),
                                     self.headers.get("X-User-Forged-Writer"),self.headers.get("Content-Length")))
                proof=context["proof"]
            if proof in ("stale","unauthenticated"):
                self.respond(403)
                return
            self.respond(204,headers=(("X-GPTAdmin-Writer","approved-a" if proof=="authorized" else "unmapped"),))
        def do_POST(self): self.respond(405)
    def handler(which):
        class Physical(Base):
            def do_POST(self):
                assert self.path in URIS
                if self.headers.get("Host")!=HOST or self.headers.get("Authorization")!=TOKEN or self.headers.get("X-GPTAdmin-Expected-Writer")!="approved-a":
                    self.respond(401); return
                body=json.loads(self.rfile.read(int(self.headers["Content-Length"])))
                nonce=body["nonce"]
                with lock:
                    effects.append((which,nonce))
                    accepted_origins.append((which,self.headers.get("Host"),self.path))
                if nonce=="after-write-loss":
                    self.close_connection=True
                    return
                self.respond(200,json.dumps({"nonce":nonce,"taskId":"fixture-original-id"}).encode())
        return Physical

    def stop(proc):
        if proc.poll() is None: proc.terminate()
        try: proc.wait(timeout=4)
        except subprocess.TimeoutExpired: proc.kill();proc.wait()
    def server(handler):
        srv=ThreadingHTTPServer(("127.0.0.1",0),handler)
        thread=threading.Thread(target=srv.serve_forever,daemon=True);thread.start()
        stack.callback(srv.server_close);stack.callback(srv.shutdown)
        return srv.server_address[1]
    def spare():
        with socket.socket() as sock:
            sock.bind(("127.0.0.1",0));return sock.getsockname()[1]
    with tempfile.TemporaryDirectory(prefix="native-nginx-hold-") as work, ExitStack() as stack:
        root=Path(work)/"nginx"; root.mkdir()
        authority=server(Authority); primary=server(handler("primary")); alternate=server(handler("alternate"))
        p,bridge=spare(),spare()
        assert p!=bridge
        control=root/"bridge.sock"
        bridge_proc=subprocess.Popen([sys.executable,str(BRIDGE),"bridge-serve","--listen",f"127.0.0.1:{bridge}","--upstream",f"127.0.0.1:{authority}","--control",str(control),"--max-connections","16","--max-buffer","32768","--per-connection-buffer","4096"],stderr=None,stdout=subprocess.DEVNULL)
        stack.callback(stop,bridge_proc)
        def ctl(command):
            with socket.socket(socket.AF_UNIX) as s:
                s.settimeout(1);s.connect(str(control));s.sendall(command.encode()+b"\n")
                with s.makefile("rb") as f:return json.loads(f.readline())
        wait(lambda:ctl("status")["mode"]=="forward")
        conf=root/"nginx.conf";conf.write_text(configure(root,p,bridge,authority,primary,alternate))
        subprocess.run(["nginx","-t","-c",str(conf)],check=True)
        nginx=subprocess.Popen(["nginx","-c",str(conf),"-g","daemon off;"])
        stack.callback(stop,nginx)
        def read(method,path,nonce=None):
            data=json.dumps({"nonce":nonce}).encode() if nonce is not None else None
            client=HTTPConnection("127.0.0.1",p,timeout=CLIENT_TIMEOUT)
            before=time.monotonic()
            try:
                client.request(method,path,body=data,headers={"Host":HOST,"Authorization":TOKEN,
                   "Cookie":"fixture=1","X-User-Forged-Writer":"second","Content-Type":"application/json"})
                res=client.getresponse(); payload=res.read()
                return res.status,payload,time.monotonic()-before
            finally:client.close()
        def counts():
            with lock:return len(observations),len(effects)
        wait(lambda:read("GET","/healthz")[0]==200)
        # RED control: exact deployed pause behavior refuses without reaching either peer.
        marker=root/"admission-paused"; marker.touch()
        assert read("POST","/mcp","pause-red")[0]==503
        assert counts()==(0,0)
        marker.unlink();print("DEPLOYED PAUSE CONTROL: 503 before dispatch; not continuity",flush=True)
        # HOLD: original requests are blocked before authority resolution, so a failed/
        # stale prior resolver cannot be used. Change proof only in synthetic model.
        assert ctl("hold")["mode"]=="hold"
        context["proof"]="stale"
        with ThreadPoolExecutor(max_workers=2) as pool:
            jobs=[pool.submit(read,"POST",path,nonce) for path,nonce in zip(URIS,("write-once","known-read"))]
            try:
                wait(lambda:ctl("status")["held"]==2)
                assert counts()==(0,0) and all(not job.done() for job in jobs)
                assert read("GET","/healthz")[0]==200, "ordinary route changed in HOLD"
                assert not any(job.done() for job in jobs)
                context["proof"]="authorized"
            finally:
                assert ctl("release")["mode"]=="forward"
            for nonce,job in zip(("write-once","known-read"),jobs):
                status,payload,elapsed=job.result(timeout=CLIENT_TIMEOUT)
                assert status==200 and elapsed<CLIENT_TIMEOUT and json.loads(payload)=={"nonce":nonce,"taskId":"fixture-original-id"}
                print("FIRST-ATTEMPT",nonce,"200",round(elapsed*1000),"ms",flush=True)
        assert Counter(effects)==Counter({("primary","write-once"):1,("primary","known-read"):1})
        assert Counter(accepted_origins)==Counter({("primary",HOST,"/mcp"):1,("primary",HOST,"/bootstrap/read"):1})
        assert len(observations)==2 and Counter(x[1] for x in observations)==Counter(URIS)
        for proof in ("stale","unauthenticated","unmapped"):
            before=counts();context["proof"]=proof
            status,_,_=read("POST","/mcp","must-not-dispatch-"+proof)
            assert status==(502 if proof=="unmapped" else 503),(proof,status)
            assert counts()==(before[0]+1,before[1]),(proof,counts())
            print("FAIL CLOSED",proof,status,"without effect",flush=True)
        assert all(m=="GET" and auth is None and cookie is None and injected is None and length is None
                   for m,uri,auth,cookie,injected,length in observations), "resolver received body/credentials"
        context["proof"]="authorized"
        # An expiry in the original nginx resolver must not forward a
        # canceled mutation even if the bodyless auth probe later drains.
        assert ctl("hold")["mode"]=="hold"
        before=counts()
        try:
            status,_,elapsed=read("POST","/mcp","abandoned-before-dispatch")
            assert status==503 and elapsed<CLIENT_TIMEOUT,(status,elapsed)
            assert counts()==before
        finally:
            assert ctl("release")["mode"]=="forward"
        wait(lambda:ctl("status")["active"]==0)
        assert counts()[1]==before[1],"expired original request reached physical destination"
        print("EXPIRED HOLD: nginx failed closed in",round(elapsed*1000),"ms; no dispatch after release",flush=True)
        before=counts()
        assert read("POST","/mcp","after-write-loss")[0]==502
        assert counts()==(before[0]+1,before[1]+1)
        assert effects[-1]==("primary","after-write-loss") and not any(which=="alternate" for which,_ in effects)
        assert read("GET","/healthz")[0]==200
        assert ctl("status")["partial_write_errors"]==0
        print("PASS bodyless authority probe; original Host; at-most-once after loss; no second upstream",flush=True)

if __name__=="__main__":main()
