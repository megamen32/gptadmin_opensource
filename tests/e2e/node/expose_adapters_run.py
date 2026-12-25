"""One real Node: the per-connection switch and every link adapter, end to end.

usage: python3 -B tests/e2e/node/expose_adapters_run.py <bin dir> [cloudflared]

<bin dir> holds gptadmin-node and, for the second form, cloudflared, which
opens account-free links on the public internet. Everything lives in a fresh
temporary directory and on free loopback ports.
"""
import http.cookiejar
import http.server
import json
import os
import signal
import socket
import subprocess
import sys
import tempfile
import threading
import time
from urllib.error import HTTPError
from urllib.parse import urlsplit
from urllib.request import (HTTPCookieProcessor, HTTPRedirectHandler, ProxyHandler, Request, build_opener)

BIN = os.path.abspath(sys.argv[1])
TARGET = 'shell:stand'
failed = []
seen = []


class App(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        seen.append(dict(self.headers))
        body = b'app says ' + self.path.encode()
        self.send_response(200)
        self.send_header('Content-Length', str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *_):
        pass


class NoRedirect(HTTPRedirectHandler):
    def redirect_request(self, *_):
        return None


def check(name, ok, detail=''):
    print('PASS' if ok else 'FAIL', name, '' if ok else detail, flush=True)
    if not ok:
        failed.append(name)
    return ok


def free_port():
    with socket.socket() as s:
        s.bind(('127.0.0.1', 0))
        return s.getsockname()[1]


app = http.server.ThreadingHTTPServer(('127.0.0.1', 0), App)
threading.Thread(target=app.serve_forever, daemon=True).start()
root = tempfile.mkdtemp(prefix='expose-adapters-')
port = free_port()
url = f'http://127.0.0.1:{port}'
env = {k: v for k, v in os.environ.items() if not k.startswith(('GPTADMIN', 'MCP_', 'HUB_', 'SHELL'))}
env.update(
    HOME=root, GPTADMIN_ROOT=root, GPTADMIN_CONFIG_DIR=root, GPTADMIN_ENV_FILE=root + '/absent',
    GPTADMIN_HUB_HOST='127.0.0.1', GPTADMIN_HUB_PORT=str(port), SHELL_NAME='stand', CTL_TOKEN='ctl',
    SHELL_TOKEN='shell-stand', ADMIN_PASSWORD='pw', PUBLIC_ORIGIN=url, HUB_PUBLIC_URL=url, MCP_RESOURCE=url,
    GPTADMIN_INSTRUCTION_CONTEXT_REQUIRED='0', GPTADMIN_EXPOSE_BASE_DOMAIN='stand.test',
    GPTADMIN_EXPOSE_SCHEME='http', SHELLMCP_SELF_REPAIR_DISABLE='1', PATH=BIN + ':' + os.environ['PATH'])
local = build_opener(ProxyHandler({}))
local_once = build_opener(ProxyHandler({}), NoRedirect)
internet = build_opener(NoRedirect)
browser = build_opener(ProxyHandler({}), HTTPCookieProcessor(http.cookiejar.CookieJar()), NoRedirect)


def start():
    with open(root + '/log', 'a') as log:
        node = subprocess.Popen([BIN + '/gptadmin-node'], env=env, cwd=root, stdout=log, stderr=log, start_new_session=True)
    for _ in range(300):
        try:
            local.open(url + '/version', timeout=1).close()
            return node
        except OSError:
            time.sleep(.2)
    raise SystemExit('the Node did not start: ' + root + '/log')


def stop(node, sig=signal.SIGTERM):
    os.killpg(node.pid, sig)
    node.wait(30)


def api(method, path, body=None, token='ctl'):
    request = Request(url + path, method=method, data=None if body is None else json.dumps(body).encode(), headers={
        'Authorization': 'Bearer ' + token, 'Content-Type': 'application/json',
        'Accept': 'application/json, text/event-stream'})
    try:
        with local.open(request, timeout=90) as reply:
            return reply.status, json.loads(reply.read() or b'{}')
    except HTTPError as e:
        return e.code, {'detail': e.read().decode()}


def rpc(method, params, token):
    return api('POST', '/mcp', {'jsonrpc': '2.0', 'id': 1, 'method': method, 'params': params}, token)[1]


def expose(token, **args):
    result = rpc('tools/call', {'name': 'expose_service', 'arguments': args}, token).get('result', {})
    return result.get('structuredContent') or json.loads(result['content'][0]['text'])


def offered(token):
    return 'expose_service' in {tool['name'] for tool in rpc('tools/list', {}, token)['result']['tools']}


def connection(name):
    record = api('POST', '/admin/api/mcp/issue-token', {'client_id': name, 'ttl_days': 1})[1]
    assert api('PUT', '/admin/api/client-roles/' + record['token_id'], {'role': 'owner'})[0] == 200
    return record['token_id'], record['access_token']


def visit(link, remote, cookie='', tries=1):
    """Our own gateway has no DNS here, so its links go to the Node with their Host."""
    parts = urlsplit(link)
    headers = {'User-Agent': 'Mozilla/5.0', **({'Cookie': cookie} if cookie else {}), **({} if remote else {'Host': parts.netloc})}
    where = link if remote else url + parts.path + ('?' + parts.query if parts.query else '')
    result = 0, '', {}
    for attempt in range(tries):
        if attempt:
            time.sleep(2)
        try:
            with (internet if remote else local_once).open(Request(where, headers=headers), timeout=20) as reply:
                return reply.status, reply.read().decode()[:200], dict(reply.headers)
        except HTTPError as e:
            result = e.code, e.read().decode(errors='replace')[:200], dict(e.headers)
            if e.code not in (502, 530):
                return result
        except OSError as e:
            result = 0, str(e), {}
    return result


def set_slot(value):
    revision = api('GET', '/admin/api/settings')[1].get('revision')
    status, body = api('POST', '/admin/api/settings', {'settings': {'preferred_slots': {TARGET: {'publish': value}}}, 'expected_revision': revision})
    check('slot ' + value + ' is saved', status == 200, body)


def switch_flow(node, ident, token, other):
    check('the tool is offered by default', offered(token) and offered(other))
    check('the switch turns it off', api('PUT', '/admin/api/client-tools/' + ident, {'tool': 'expose_service', 'enabled': False})[0] == 200)
    check('only that connection loses it', not offered(token) and offered(other))
    refusal = expose(token, action='list')
    check('a call is refused with the reason', 'turned off' in str(refusal), refusal)
    rows = [c for c in api('GET', '/admin/api/clients?view=connections')[1]['clients'] if c['id'] == ident]
    check('the panel sees the choice', rows and rows[0].get('disabled_tools') == ['expose_service'], rows)
    stop(node)
    node = start()
    check('the choice survives a restart', not offered(token))
    api('PUT', '/admin/api/client-tools/' + ident, {'tool': 'expose_service', 'enabled': True})
    check('the switch turns it on again', offered(token))
    return node


def link_flow(name, token, remote):
    create = dict(action='create', target=TARGET, port=app.server_port)
    public = expose(token, **create, private=False, ttl_seconds=600)
    if not check(name + ': a public link is created', public.get('url'), public):
        return
    got = visit(public['url'] + '/hi', remote, tries=20)
    check(name + ': it opens the app', got[:2] == (200, 'app says /hi'), got)
    private = expose(token, **create, ttl_seconds=600)
    check(name + ': private is the default', private.get('private') is True, private)
    before = len(seen)
    got = visit(private['url'] + '/secret', remote, tries=20)
    login = got[2].get('Location', '')
    if not check(name + ': a private link asks for sign-in', login.startswith(url + '/admin/expose-auth'), got):
        return
    check(name + ': nothing reaches the app before it', len(seen) == before)
    try:
        browser.open(login, timeout=10)
        back = ''
    except HTTPError as e:
        back = e.headers['Location']
    cookie = visit(back, remote, tries=5)[2].get('Set-Cookie', '').split(';')[0]
    got = visit(private['url'] + '/secret', remote, cookie, tries=3)
    check(name + ': a signed-in visitor gets the app', got[:2] == (200, 'app says /secret'), got)
    check(name + ': the app never sees the cookie', 'Cookie' not in seen[-1])
    got = visit(back, remote)
    check(name + ': the sign-in code works once', got[0] != 200 and 'Set-Cookie' not in got[2], got)
    listed = json.dumps(expose(token, action='list'))
    check(name + ': both links are listed', public['id'] in listed and private['id'] in listed, listed)
    for link in (public, private):
        expose(token, action='revoke', id=link['id'])
    got = visit(public['url'] + '/hi', remote), visit(private['url'] + '/secret', remote, cookie)
    check(name + ': revoked links are closed', all(g[0] != 200 for g in got), got)
    short = expose(token, **create, private=False, ttl_seconds=30)
    got = visit(short['url'] + '/x', remote, tries=10)
    check(name + ': a short link opens', got[0] == 200, got)
    time.sleep(31)
    got = visit(short['url'] + '/x', remote)
    check(name + ': it closes on time', got[0] != 200, got)


def providers():
    found = subprocess.run(['pgrep', '-f', BIN + '/cloudflared'], capture_output=True, text=True)
    return found.stdout.split()


def main():
    node = start()
    try:
        ident, first = connection('first')
        token = connection('second')[1]
        node = switch_flow(node, ident, first, token)
        try:
            browser.open(Request(url + '/admin/login', data=b'password=pw', headers={'Origin': url}), timeout=10)
        except HTTPError:
            pass
        create = dict(action='create', target=TARGET, port=app.server_port, private=False)
        link_flow('bezhook', token, False)
        set_slot('disabled')
        refusal = expose(token, **create)
        check('disabled: refused with the reason', not refusal.get('url') and 'publish' in str(refusal), refusal)
        if 'cloudflared' in sys.argv[2:]:
            set_slot('cloudflared')
            link_flow('cloudflared', token, True)
            time.sleep(2)
            check('cloudflared: nothing keeps running after revoke and expiry', not providers(), providers())
            link = expose(token, **create)
            check('cloudflared: one program per link', len(providers()) == 1, providers())
            stop(node, signal.SIGKILL)
            time.sleep(1)
            check('cloudflared: a killed Node leaves no program behind', not providers(), providers())
            node = start()
            check('cloudflared: its link is not listed as open', link['id'] not in json.dumps(expose(token, action='list')))
    finally:
        if node.poll() is None:
            stop(node)
    print('failed: ' + ', '.join(failed) if failed else 'all checks passed')
    return 1 if failed else 0


if __name__ == '__main__':
    sys.exit(main())
