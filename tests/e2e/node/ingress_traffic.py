"""Disposable namespace only. Test clients never resubmit a request."""
from collections import Counter
import http.client
import itertools
import json
import socket
import subprocess as sp
import threading
import time

import ordered_mesh as mesh


class Traffic:
    hosts = ('192.0.2.9', 'fd00:44::2')

    def __init__(self, stack, ns, in_node, binary, bearer):
        self.stack, self.ns, self.binary = stack, ns, binary
        self.headers = {'Authorization': 'Bearer '+bearer, 'Content-Type': 'application/json',
                        'Accept': 'application/json, text/event-stream'}
        self.phase = 'legacy'
        self.rows, self.workers, self.pending = [], [], []
        self.done = threading.Event()
        self.seq = itertools.count(10000)
        mesh.run('ip','-6','addr','add','fd00:44::1/64','dev','lan','nodad')
        mesh.run(*ns,'ip','-6','addr','add','fd00:44::2/64','dev','peer','nodad')
        mesh.run(*ns,'ip','addr','add','192.0.2.9/32','dev','peer')
        with in_node(0):
            self.listener = stack.enter_context(socket.create_server(('::',4302), family=socket.AF_INET6, dualstack_ipv6=True))
        self.spawn()
        self.control('open')
        stack.callback(self.finish)
        # Track the original flows before changing NAT; never redirect midstream packets.
        mesh.run(*ns,'nft','-f','-',input=b'''table inet qa {
 chain external {
 type nat hook prerouting priority dstnat; policy accept;
 }
}''')
        self.launch('legacy')
        mesh.run(*ns,'nft','-f','-',input=b'''
add rule inet qa external iifname "peer" ip daddr 192.0.2.9 tcp dport 4300 tcp flags & (syn | ack) == syn redirect to :4302
add rule inet qa external iifname "peer" ip6 daddr fd00:44::2 tcp dport 4300 tcp flags & (syn | ack) == syn redirect to :4302
''')
        self.phase = 'baseline'
        self.wait('legacy')
        self.launch('persistent')
        self.launch('new')
        t = threading.Thread(target=self.arrivals, daemon=True)
        t.start()
        self.workers.append(t)

    def arrivals(self):
        # Keep submitting during slow responses, with a bounded isolated load.
        for i in range(400):
            if self.done.wait(.6):
                return
            t = threading.Thread(target=self.worker,
                                 args=(self.hosts[i%2],('read','write')[i//2%2],'arrival'),daemon=True)
            t.start()
            self.pending.append(t)

    def spawn(self):
        self.proc = sp.Popen(self.ns+[str(self.binary),str(self.listener.fileno())], stdin=sp.PIPE, stdout=sp.PIPE,
                             text=True, pass_fds=(self.listener.fileno(),),
                             env={'PATH':'/usr/bin:/usr/sbin:/bin'})
        self.stack.callback(mesh.stop, self.proc)
        assert self.proc.stdout.readline().strip() == 'closed'

    def control(self, cmd):
        print(cmd, file=self.proc.stdin, flush=True)
        assert self.proc.stdout.readline().strip() == cmd

    def launch(self, mode):
        for host in self.hosts:
            for kind in ('read','write'):
                t = threading.Thread(target=self.worker,args=(host,kind,mode),daemon=True)
                t.start()
                self.workers.append(t)
        self.wait(mode)

    def wait(self, mode):
        mesh.wait(self.phase+' '+mode, lambda: len({(r[1],r[2]) for r in self.rows
                  if r[0]==mode and r[3]==self.phase and r[5]=='ok'}) == 4)

    def worker(self, host, kind, mode):
        c = http.client.HTTPConnection(host,4300,timeout=1 if mode=='deadline' else 140)
        while not self.done.is_set():
            serial = next(self.seq)
            write = kind == 'write'
            payload = (dict(target='hub',tool='expose_service',arguments=dict(action='create',target='a',port=serial))
                       if write else dict(jsonrpc='2.0',id=serial,method='tools/list',params={}))
            phase, start = self.phase, time.monotonic()
            status, receipt, outcome = None, None, 'invalid'
            try:
                c.request('POST','/mcp-relay/call' if write else '/mcp',json.dumps(payload),self.headers)
                reply = c.getresponse()
                status = reply.status
                data = json.load(reply)
                if write:
                    receipt = data.get('response',{}).get('id')
                    ok = receipt and data.get('status')=='completed'
                else:
                    ok = data.get('result',{}).get('tools')
                outcome = 'ok' if status==200 and ok else str(data.get('detail') or data.get('error') or data.get('status'))[:120]
            except (OSError,ValueError,http.client.HTTPException) as exc:
                outcome = type(exc).__name__
            self.rows.append((mode,host,kind,phase,status,outcome,serial,receipt,start,time.monotonic(),self.phase))
            if mode in ('arrival','deadline'):
                break
            if mode != 'new' and (c.sock is None or status is None):
                break
            if mode == 'new':
                c.close()
            self.done.wait(.35)
        c.close()

    def finish(self):
        self.done.set()
        for t in self.workers:
            t.join(2)
        until = time.monotonic()+5
        for t in self.pending:
            t.join(max(0,until-time.monotonic()))

    def reconcile(self, path):
        self.finish()
        assert all(not t.is_alive() for t in self.workers+self.pending)
        records = json.loads(path.read_bytes())['records'].values()
        actual = Counter((r['value']['port'],r['key']) for r in records if r['namespace']=='expose_route')
        expected = Counter((r[6],r[7]) for r in self.rows if r[2]=='write' and r[5]=='ok')
        print('SUCCESSES',Counter((r[0],r[3],r[10],r[2]) for r in self.rows if r[5]=='ok'),flush=True)
        print('FAILURES',Counter((r[0],r[1],r[2],r[3],r[10],r[4],r[5]) for r in self.rows if r[5]!='ok'),flush=True)
        print('EFFECTS',len(expected),len(actual),'missing',sum((expected-actual).values()),
              'unexpected',sum((actual-expected).values()),'max_seconds',round(max(r[9]-r[8] for r in self.rows),2),flush=True)
        print('WRITE_OUTCOMES',Counter((r[0],r[4],r[5],sum(n for (port,_),n in actual.items() if port==r[6]))
                                       for r in self.rows if r[2]=='write'),flush=True)
        assert actual == expected and expected
        assert len({r[1] for r in self.rows if r[0]=='deadline' and r[5]=='TimeoutError'}) == 2
        for phase in ('drain','delay','rollback-drain'):
            assert len({(r[1],r[2]) for r in self.rows if r[0]=='arrival' and r[3]==phase})==4,phase
