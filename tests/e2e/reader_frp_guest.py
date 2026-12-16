"""Run inside a disposable Ubuntu reader guest after the public install command."""
import base64
import hashlib
import http.client
import json
from pathlib import Path
import secrets
import socket
import sys
import time
from urllib.parse import parse_qs, quote, urlencode, urlsplit


def request(host, path, status, *, body=None, form=None, headers=None, timeout=25):
    fields = dict(headers or {})
    payload = None
    if body is not None:
        fields['Content-Type'] = 'application/json'
        payload = json.dumps(body)
    if form is not None:
        fields['Content-Type'] = 'application/x-www-form-urlencoded'
        payload = urlencode(form)
    conn = http.client.HTTPSConnection(host, timeout=timeout)
    try:
        conn.request('POST' if payload is not None else 'GET', path, payload, fields)
        response = conn.getresponse()
        if response.status != status:
            if response.status == 400 and path == '/oauth/authorize':
                error = json.loads(response.read(4096))
                if error.get('error') == 'invalid_client':
                    raise RuntimeError('OAuth registration unavailable')
                if error.get('error_description') in ('invalid redirect_uri or resource',
                        'redirect_uri is not registered for client', 'invalid PKCE parameters'):
                    raise RuntimeError(error['error_description'])
            raise RuntimeError(f'{path}: expected {status}, got {response.status}')
        if status == 302:
            return response.getheader('Location')
        return json.loads(response.read(2 ** 20))
    finally:
        conn.close()


def main():
    if socket.gethostname() != 'reader-ubuntu' or not Path('/run/reader-qa').is_file():
        raise RuntimeError('disposable reader guest only')
    settings = Path.home() / '.config/gptadmin'
    env = dict(line.split('=', 1) for line in (settings / 'gptadmin.env').read_text().splitlines() if '=' in line)
    key = bytes.fromhex((settings / 'reader.key').read_text().strip())
    host = 'u-' + hashlib.sha256(key).hexdigest()[:32] + '.t.became.bezrabotnyi.com'
    origin = 'https://' + host
    assert len(key) == 32 and env['HUB_PUBLIC_URL'] == origin
    assert request(host, '/.well-known/oauth-authorization-server', 200)['issuer'] == origin
    metadata = request(host, '/.well-known/oauth-protected-resource', 200)
    assert origin in metadata['authorization_servers']
    resource = metadata['resource']
    assert resource in (origin, origin + '/mcp')
    print('TLS and OAuth discovery OK')
    # The stock reader profile permits registered HTTPS callbacks. Inspect the
    # redirect without sending the authorization code to a third party.
    redirect = origin + '/callback/reader'
    app = request(host, '/register', 201, body={'redirect_uris': [redirect], 'client_name': 'Reader QA'})
    verifier = secrets.token_urlsafe(48)
    challenge = base64.urlsafe_b64encode(hashlib.sha256(verifier.encode()).digest()).decode().rstrip('=')
    state = secrets.token_urlsafe(22)
    location = request(host, '/oauth/authorize', 302, form={
        'response_type': 'code', 'client_id': app['client_id'], 'redirect_uri': redirect,
        'resource': resource, 'scope': 'gptadmin.read gptadmin.exec', 'state': state,
        'password': env['ADMIN_PASSWORD'], 'code_challenge': challenge, 'code_challenge_method': 'S256'})
    assert location.startswith(redirect + '?')
    params = parse_qs(urlsplit(location).query)
    assert params.get('state') == [state]
    basic = base64.b64encode((app['client_id'] + ':' + app['client_secret']).encode()).decode()
    grant = request(host, '/oauth/token', 200, headers={'Authorization': 'Basic ' + basic}, form={
        'grant_type': 'authorization_code', 'code': params['code'][0], 'redirect_uri': redirect,
        'resource': resource, 'code_verifier': verifier})
    auth = {'Authorization': 'Bearer ' + grant['access_token']}
    inventory = request(host, '/mcp-relay/servers?detail=full', 200, headers=auth)
    identity = json.loads((settings / 'shellmcp_identity.json').read_text())
    online = [s for s in inventory['servers'] if s['status'] == 'online']
    matches = [s for s in online if all(identity[name] and (s.get('meta') or {}).get(name) == identity[name]
                                        for name in ('server_id', 'public_key'))]
    if len(matches) != 1:
        raise RuntimeError(f'local matches: {len(matches)}; online: {len(online)} of {len(inventory["servers"])}')
    server = matches[0]
    print('Authenticated inventory matches local executor')
    marker = secrets.token_hex(16)
    expected = hashlib.sha256(marker.encode()).hexdigest()
    call = {'target': server['server_id'], 'tool': 'shell_exec', 'arguments': {'cmd': 'sleep 3; printf %s ' + marker + ' | sha256sum'},
            'background': False}
    if inventory.get('context'):
        call['context'] = inventory['context']
    deadline = time.monotonic() + 45
    result = request(host, '/mcp-relay/call', 200, body=call, headers=auth)
    job = result.get('job_id') or result.get('task_id')
    if job:
        path = '/mcp-relay/job/' + quote(job, safe='')
        while result.get('status') not in ('completed', 'success'):
            if result.get('status') in ('error', 'failed', 'cancelled', 'input_required'):
                raise RuntimeError('executor did not complete the job')
            time.sleep(0.25)
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                raise RuntimeError('execution receipt timeout')
            result = request(host, path, 200, headers=auth, timeout=remaining)
        print('External execution receipt completed')
    if expected not in json.dumps(result):
        fields = sorted(set(result) & {'result', 'content', 'error', 'job_id', 'task_id', 'status', 'ok', 'output', 'detail', 'stdout'})
        raise RuntimeError(f'execution missing calculated digest; response fields: {fields}')
    print('External execution returned exact digest')


if __name__ == '__main__':
    try:
        main()
    except Exception as error:
        # Never log bodies or OAuth data, even on failed assertions.
        import traceback
        print('Failed:', type(error).__name__, 'line', traceback.extract_tb(error.__traceback__)[-1].lineno,
              str(error) if isinstance(error, RuntimeError) else '')
        sys.exit(1)
