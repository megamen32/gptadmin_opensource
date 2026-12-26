"""Signed connection rights on two real Nodes: leader killed, access revoked, older version beside."""
import base64
import hashlib
import http.client
import json
import secrets
import threading
import time
from urllib.error import HTTPError, URLError
from urllib.parse import parse_qs, urlencode, urlsplit
from urllib.request import Request, urlopen


class Refused(Exception):
    """The command was answered with an explicit refusal."""


class Fleet:
    def __init__(self, root, processes, configs, launch, stop, in_node, wait, context, token, password, owner, nodes, ready):
        self.__dict__.update(locals())

    def http(self, method, path, bearer, body=None, port=4443, timeout=15):
        request = Request(f'https://localhost:{port}{path}', None if body is None else json.dumps(body).encode(),
                          headers={'Authorization': 'Bearer ' + bearer, 'Content-Type': 'application/json'}, method=method)
        with urlopen(request, context=self.context, timeout=timeout) as reply:
            return json.load(reply)

    def durable(self, name):
        return self.http('POST', '/admin/api/mcp/issue-token', self.token, dict(client_id=name, role='client', ttl_days=1))['access_token']

    def oauth(self):
        """The ordinary PKCE exchange of a remote client, without a browser."""
        callback, resource = 'https://qa.test/connect/callback', 'https://qa.test/mcp'
        for attempt in range(60):  # A restarted leader first takes its role back.
            try:
                client = self.http('POST', '/register', '', dict(redirect_uris=[callback]))['client_id']
                break
            except HTTPError as error:
                if error.code != 503 or attempt == 59:
                    raise
                time.sleep(.5)
        verifier = secrets.token_urlsafe(48)
        challenge = base64.urlsafe_b64encode(hashlib.sha256(verifier.encode()).digest()).decode().rstrip('=')

        def form(path, **fields):
            link = http.client.HTTPSConnection('localhost', 4443, timeout=15, context=self.context)
            link.request('POST', path, urlencode(fields), {'Content-Type': 'application/x-www-form-urlencoded'})
            reply = link.getresponse()
            return reply.status, reply.getheader('Location') or '', reply.read()

        status, location, body = form('/oauth/authorize', client_id=client, response_type='code', redirect_uri=callback,
                                      resource=resource, scope='gptadmin.read gptadmin.exec', state='s', password=self.password,
                                      code_challenge=challenge, code_challenge_method='S256')
        assert status in (302, 303), (status, body[:300])
        code = parse_qs(urlsplit(location).query)['code'][0]
        status, _, body = form('/oauth/token', grant_type='authorization_code', client_id=client, redirect_uri=callback,
                               resource=resource, code=code, code_verifier=verifier)
        assert status == 200, (status, body[:300])
        return client, json.loads(body)['access_token']

    def command(self, bearer, marker, port=4443):
        """Runs one marker command on b. Returns after its effect or raises with the refusal."""
        path = self.root / 'b' / ('rights-' + marker)
        body = dict(target='shell:b', tool='shell_exec', arguments=dict(
            argv=['/bin/sh', '-c', f'echo run >> {path}'], timeout=5, run_as_user='root'))
        try:
            result = self.http('POST', '/mcp-relay/call', bearer, body, port)
            deadline = time.monotonic() + 20
            while result.get('status') in ('running', 'queued') and time.monotonic() < deadline:
                time.sleep(.1)
                result = self.http('GET', '/mcp-relay/job/' + result['job_id'] + '?detail=full', bearer, port=port)
        except HTTPError as error:
            raise Refused(f'{error.code} {error.read()[:600].decode(errors="replace")}') from error
        text = json.dumps(result)
        runs = path.read_text().count('run') if path.exists() else 0
        assert runs <= 1, (marker, 'executed more than once')
        if runs == 0:
            raise Refused(text[:900])
        return result

    def refuse(self, bearer, marker, reason, port=4443):
        try:
            result = self.command(bearer, marker, port)
        except Refused as error:
            text = str(error)
            assert any(word in text for word in reason), (marker, text)
            assert not (self.root / 'b' / ('rights-' + marker)).exists(), (marker, 'refused but executed')
            return next(word for word in reason if word in text)
        raise AssertionError((marker, 'executed', result))

    def eventually(self, bearer, label, seconds=45):
        """Time until a new command runs. Every attempt is a separate command."""
        started, last = time.monotonic(), None
        for attempt in range(1000):
            if time.monotonic() - started > seconds:
                raise AssertionError((label, last))
            try:
                self.command(bearer, f'{label}-{attempt}')
                return time.monotonic() - started
            except (Refused, URLError, OSError) as error:
                last = str(error)[:500]
                time.sleep(.2)

    def health(self, index):
        with self.in_node(index), urlopen(f'http://127.0.0.1:{4300 + index}/healthz', timeout=5) as reply:
            return json.load(reply).get('connection_rights')

    def revocations(self, name):
        records = json.loads((self.root / name / 'connection_rights.json').read_text())['records']
        return sum(not record['Record']['Allow'] for record in records)

    def checked_with(self, name):
        """Key ids for which this node's executor keeps signed decisions."""
        return {path.name.removeprefix('connection-rights-') for path in (self.root / name).rglob('connection-rights-*')}

    def restart(self, index, binary):
        name = self.nodes[index]['name']
        self.stop(self.processes[index][1])
        self.processes[index] = (self.processes[index][0], self.launch([binary], self.root / name, dict(self.configs[index]), index))

    def settle(self, label):
        self.wait(label, lambda: self.ready() and all(self.owner(i) == self.nodes[0]['node_id'] for i in (0, 1)))


class Load:
    """One permitted connection that never stops sending commands."""

    def __init__(self, fleet, bearer):
        self.fleet, self.bearer = fleet, bearer
        self.ran, self.refused, self.lost, self.stopped = 0, [], 0, threading.Event()
        self.thread = threading.Thread(target=self.run, daemon=True)

    def run(self):
        for attempt in range(100000):
            if self.stopped.is_set():
                return
            try:
                self.fleet.command(self.bearer, f'load-{attempt}')
                self.ran += 1
            except (Refused, URLError, OSError, http.client.HTTPException) as error:
                # A node that restarts drops a request. A decision about access is
                # another matter: this connection was allowed all the time.
                text = str(error)
                if 'access_' in text or 'unauthorized' in text:
                    self.refused.append(text[:600])
                self.lost += 1
                time.sleep(.1)

    def more(self, count):
        goal = self.ran + count
        return lambda: self.ran >= goal

    def __enter__(self):
        self.thread.start()
        return self

    def __exit__(self, *_):
        self.stopped.set()
        self.thread.join(60)


def change_secret(fleet, binary, allowed):
    """OAUTH_CLIENT_SECRET is replaced on one node after the other under load.

    A key pinned by hand for an earlier release is still in the environment.
    """
    pinned = b'a key pinned for an old release!'
    for config in fleet.configs[:2]:
        config['SHELLMCP_CONNECTION_RIGHTS_KEY'] = base64.urlsafe_b64encode(pinned).decode().rstrip('=')
    former, secret = fleet.health(1)['key_id'], secrets.token_urlsafe(48)
    with Load(fleet, allowed) as load:
        fleet.wait('commands before the change', load.more(5))
        fleet.configs[0]['OAUTH_CLIENT_SECRET'] = secret
        fleet.restart(0, binary)
        fleet.wait('the other node took the new key', lambda: (fleet.health(1) or {}).get('key_id') not in (None, former))
        current = fleet.health(1)['key_id']
        fleet.wait('commands with the new key, former secret beside', load.more(5))
        assert current in fleet.checked_with('b'), fleet.checked_with('b')
        fleet.configs[1]['OAUTH_CLIENT_SECRET'] = secret
        fleet.restart(1, binary)
        fleet.settle('one secret on both nodes')
        fleet.wait('commands after the change', load.more(5))
    assert fleet.health(0)['key_id'] == fleet.health(1)['key_id'] == current != former
    assert not load.refused, load.refused[:3]
    unused = hashlib.sha256(pinned).hexdigest()[:16]
    assert unused not in fleet.checked_with('a') | fleet.checked_with('b'), 'the pinned key is still used'
    print(f'Secret changed on both nodes under load: {load.ran} commands ran, {load.lost} met a restart, none was refused', flush=True)


def exercise(fleet, binary, previous):
    allowed, revoked = fleet.durable('rights-allowed'), fleet.durable('rights-revoked')
    client, oauth = fleet.oauth()
    kept_client, kept = fleet.oauth()
    if previous:
        fleet.eventually(allowed, 'old-both')
        fleet.restart(1, binary)
        fleet.settle('new reader beside an older leader')
        fleet.eventually(allowed, 'new-reader-old-leader')
        fleet.eventually(kept, 'new-reader-old-leader-oauth')
        print('1277 reader beside an older leader: commands run as before', flush=True)
        fleet.restart(0, binary)
        fleet.settle('leader updated')
        fleet.eventually(kept, 'token-from-older-leader')
        print('Access token issued by the older leader is still accepted', flush=True)
        kept_client, kept = fleet.oauth()
        client, oauth = fleet.oauth()

    fleet.wait('both nodes publish one key', lambda: (fleet.health(0) or {}).get('key') and
               fleet.health(0)['key'] == (fleet.health(1) or {}).get('key'))
    leader, reader = fleet.health(0), fleet.health(1)
    assert leader['signer'] and not reader['signer'], (leader, reader)
    for name, bearer in (('allowed', allowed), ('revoked', revoked), ('oauth', oauth), ('oauth-kept', kept)):
        fleet.eventually(bearer, 'live-' + name)
    assert fleet.checked_with('b') == {leader['key_id']}, fleet.checked_with('b')
    print('Executor check on without any setting: durable and OAuth connections run commands', flush=True)

    change_secret(fleet, binary, allowed)
    (client, oauth), (kept_client, kept) = fleet.oauth(), fleet.oauth()
    for name, bearer in (('oauth', oauth), ('oauth-kept', kept), ('revoked', revoked)):
        fleet.eventually(bearer, 'new-secret-' + name)

    before = fleet.revocations('b')
    token_id = revoked.split('_')[1]
    for identity in (token_id, client):
        fleet.http('DELETE', '/admin/api/clients/' + identity, fleet.token)
    asked = time.monotonic()
    denied = ['401', 'unauthorized', 'access_revoked']
    fleet.refuse(revoked, 'revoked-now', denied)
    fleet.refuse(oauth, 'oauth-revoked-now', denied)
    fleet.wait('the other node received both revocations', lambda: fleet.revocations('b') == before + 2)
    print(f'Revocation reached the other node in {time.monotonic() - asked:.1f}s', flush=True)

    for process in fleet.processes[0]:
        process.kill()
        process.wait()
    took = fleet.eventually(kept, 'leader-killed-oauth')
    fleet.eventually(allowed, 'leader-killed-durable')
    print(f'Leader killed: an allowed command ran {took:.2f}s later', flush=True)
    for name, bearer in (('durable', revoked), ('oauth', oauth)):
        print(f'Leader killed: revoked {name} connection refused:',
              fleet.refuse(bearer, 'leader-killed-revoked-' + name, denied), flush=True)

    fleet.restart(1, binary)
    fleet.eventually(kept, 'restarted-alone')
    fleet.refuse(oauth, 'restarted-alone-revoked', denied)
    print('Remaining node restarted without the leader: allowed runs, revoked is refused', flush=True)
