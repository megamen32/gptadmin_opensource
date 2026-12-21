"""Owner consent and effective bearer access through reader-side nginx."""
import base64
import hashlib
import json
import secrets
import time
from urllib.parse import parse_qs, urlencode, urlsplit

from playwright.sync_api import sync_playwright


def consent_gate(root, password, handoff=None):
    origin = 'https://qa.test'
    ingress = 'https://localhost:4448'
    callback = origin + '/connect/callback'
    resource = origin + '/mcp'
    with sync_playwright() as pw:
        browser = pw.chromium.launch(args=['--disable-gpu', '--disable-dev-shm-usage', '--no-zygote', '--single-process', '--host-resolver-rules=MAP qa.test 127.0.0.1:4448'])
        page = browser.new_page(ignore_https_errors=True)
        page.set_default_timeout(8000)
        guest = browser.new_context(ignore_https_errors=True).request
        page.goto(origin + '/admin/login')
        page.locator('input[name=password]').fill(password)
        page.locator('button[type=submit]').click()
        client = guest.post(ingress + '/register', data={'redirect_uris': [callback]}).json()['client_id']

        def begin(registration):
            verifier = secrets.token_urlsafe(48)
            challenge = base64.urlsafe_b64encode(hashlib.sha256(verifier.encode()).digest()).decode().rstrip('=')
            query = dict(client_id=registration, response_type='code', redirect_uri=callback, resource=resource,
                         state=secrets.token_hex(16), scope='gptadmin.read gptadmin.exec offline_access',
                         code_challenge=challenge, code_challenge_method='S256')
            response = page.goto(origin + '/oauth/authorize?' + urlencode(query))
            return response.status, verifier, query['state']

        def exchange(**form):
            response = guest.post(ingress + '/oauth/token', form=dict(client_id=client, resource=resource, **form))
            assert response.status == 200, response.status
            return response.json()

        def authorize(alias, restricted=False, reconnect=False):
            status, verifier, state = begin(client)
            assert status == 200, status
            if reconnect:
                page.get_by_text('Выберите существующее подключение', exact=True).click()
                page.get_by_role('link', name=alias, exact=True).click()
                assert page.locator('[name=reconnect_choice][value=keep]').is_checked()
            else:
                page.locator('[name=connection_alias]').fill(alias)
            if restricted:
                stage = 'reconnect' if reconnect else 'first'
                page.locator(f'[name={stage}_choice][value=custom]').check()
                assert page.locator('#rights-tree').is_visible()
                if reconnect:
                    page.locator('[name=reconnect_choice][value=profile]').check()
                    page.locator('[name=reconnect_profile]').select_option('ordered-native-access')
                else:
                    page.locator('[name=first_choice][value=profile]').check()
                    page.locator('select[name=existing_profile]').select_option('ordered-native-access')
                assert page.locator('#rights-tree').is_hidden()
            page.get_by_role('button', name='Подтвердить и подключить', exact=True).click()
            page.wait_for_url(callback + '?*')
            result = parse_qs(urlsplit(page.url).query)
            assert result['state'] == [state]
            return exchange(grant_type='authorization_code', redirect_uri=callback, code=result['code'][0], code_verifier=verifier)

        def identity(tokens):
            return json.loads(base64.urlsafe_b64decode(tokens['access_token'].split('.')[1] + '=='))['connection_id']

        def effect(tokens, allowed):
            response = guest.post(ingress + '/mcp-relay/call', headers={'Authorization': 'Bearer ' + tokens['access_token']},
                                  data=dict(target='shell:a', tool='system_resource_summary', arguments={}))
            assert response.status == (200 if allowed else 403), (allowed, response.status)
            if allowed:
                assert response.json()['status'] == 'completed' and 'resource sample for a' in response.text()

        if handoff:
            tokens = authorize('Continuity')
            original = identity(tokens)
            spent = []

            def rotate(phase):
                previous = tokens['refresh_token']
                def read():
                    response = guest.post(ingress + '/mcp', headers={'Authorization': 'Bearer ' + tokens['access_token'],
                        'Accept': 'application/json, text/event-stream'}, data=dict(jsonrpc='2.0', id=41, method='tools/list'))
                    assert response.status == 200, (phase, 'MCP access', response.status)
                    host = phase.split()[0]
                    effect = guest.post(ingress + '/mcp-relay/call', headers={'Authorization': 'Bearer ' + tokens['access_token']},
                        data=dict(target='shell:' + host, tool='system_resource_summary', arguments={}))
                    assert effect.status == 200, (phase, 'read tool', effect.status)
                    receipt = effect.json()
                    task = receipt.get('job_id') or receipt.get('task_id')
                    deadline = time.monotonic() + 25
                    while receipt['status'] in ('running', 'queued', 'pending'):
                        assert task and time.monotonic() < deadline, (phase, 'unfinished read tool')
                        time.sleep(.2)
                        effect = guest.get(ingress + '/mcp-relay/job/' + task + '?detail=full',
                                           headers={'Authorization': 'Bearer ' + tokens['access_token']})
                        assert effect.status == 200, (phase, 'read receipt', effect.status)
                        receipt = effect.json()
                    assert receipt['status'] == 'completed' and 'resource sample for ' + host in effect.text(), (
                        phase, 'read tool', receipt['status'], receipt.get('code'), sorted(receipt))
                    return sorted(t['name'] for t in response.json()['result']['tools'])
                before = read()
                updated = exchange(grant_type='refresh_token', refresh_token=previous)
                spent.append(previous)
                for old in spent:
                    denied = guest.post(ingress + '/oauth/token', form=dict(client_id=client, resource=resource,
                        grant_type='refresh_token', refresh_token=old))
                    assert denied.status == 400 and denied.json()['error'] == 'invalid_grant', (phase, 'spent grant', denied.status)
                assert identity(updated) == original and updated['refresh_token'] != previous, phase
                tokens.update(updated)
                assert before and read() == before, (phase, 'tool access changed')
                print(phase, 'original connection and rotated bearer accepted', flush=True)
                return before, hashlib.sha256(tokens['refresh_token'].encode()).hexdigest()

            handoff(rotate)
            browser.close()
            return
        a = authorize('Work', restricted=True)
        b = authorize('Personal')
        assert identity(a) != identity(b)
        effect(a, False)
        effect(b, True)
        kept = authorize('Work', reconnect=True)
        assert identity(kept) == identity(a)
        assert guest.post(ingress + '/oauth/token', form=dict(grant_type='refresh_token', client_id=client,
                          refresh_token=a['refresh_token'], resource=resource)).status == 400
        for _ in range(2):
            for tokens, allowed in ((kept, False), (b, True)):
                rotated = exchange(grant_type='refresh_token', refresh_token=tokens['refresh_token'])
                assert identity(rotated) == identity(tokens)
                tokens.update(rotated)
                effect(tokens, allowed)

        missing = 'gptadmin-' + secrets.token_hex(16)
        archive = root / 'a' / 'oauth_clients_state.json'
        assert not archive.exists()
        archive.write_text(json.dumps({'clients': {missing: {'created_at': 42, 'role': 'client', 'redirect_uris': [callback]}}}))
        status, _, _ = begin(missing)
        assert status == 200, status
        assert page.get_by_role('heading', name='Регистрация OAuth не найдена').is_visible()
        assert page.locator('#client').inner_text() == missing
        assert page.locator('#callback').inner_text() == callback
        assert page.locator('#restore').is_visible()
        assert guest.get(ingress + '/oauth/authorize?' + urlencode(dict(
            client_id=missing, redirect_uri=callback, resource=resource)),
            headers={'Accept': 'application/json'}).status == 400
        recovery = '/admin/api/oauth/recover-registration'
        body = dict(client_id=missing, redirect_uri=callback)
        assert guest.post(ingress + recovery, data=body, headers={'Origin': origin}).status in (401, 403)
        def recover(payload):
            return page.evaluate('''async ([url, data]) => (await fetch(url, {method:'POST',
                headers:{'Content-Type':'application/json'},body:JSON.stringify(data)})).status''', [recovery, payload])
        assert recover(dict(body, redirect_uri=callback + '/wrong')) == 409
        assert recover(body) == 200
        assert begin(missing)[0] == 200
        assert page.locator('[name=first_choice][value=custom]').is_visible()
        effect(kept, False)
        effect(b, True)
        changed = authorize('Personal', reconnect=True, restricted=True)
        assert identity(changed) == identity(b)
        effect(changed, False)
        effect(b, False)
        final = exchange(grant_type='refresh_token', refresh_token=kept['refresh_token'])
        effect(final, False)
        browser.close()
    log = (root / 'writer.log').read_text()
    for path in ('/oauth/authorize 302', '/oauth/token 200', '/mcp-relay/call 403', '/mcp-relay/call 200'):
        assert '192.0.2.2:4300 ' + path in log, path
    print('Reader nginx: first consent, sibling isolation, reconnect, rotation and registration recovery passed', flush=True)
    return hashlib.sha256(final['refresh_token'].encode()).hexdigest()
