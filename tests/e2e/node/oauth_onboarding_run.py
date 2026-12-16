#!/usr/bin/env python3
"""Real loopback candidate: browser consent, OAuth, and approved executors.

The rights screen is the rights tree (2026-12-12): other connections, one rule
for every machine, new machines on demand, a separate rule for one machine.
The connection then has to use what the tree granted through the real facade
tools of the Hub ("ro" to read, "exec" for commands, editing and management).
"""
import base64
from concurrent.futures import ThreadPoolExecutor
from contextlib import ExitStack
import hashlib
import json
import os
from pathlib import Path
import tempfile
import sys
import subprocess
import socket
import re
import urllib.error
import urllib.request
from urllib.parse import parse_qs, urlencode, urlsplit

from playwright.sync_api import sync_playwright

from topology_fixture import Hub, Service, secret, wait


def expect(response, status):
    assert response.status == status, (urlsplit(response.url).path, response.status, status)
    return response


def relay(hub, token, target, tool, args, allowed, marker=None):
    status, data = hub.request("/mcp-relay/call", {"target": target, "tool": tool, "arguments": args, "detail": "full"}, token)
    job = data.get("job_id") or data.get("task_id")
    if job and data.get("status") != "completed":
        def finish():
            nonlocal data
            data = hub.api("/mcp-relay/job/" + job, token=token)
            return data.get("status") in ("completed", "failed", "error")
        wait("executor job did not finish", finish)
    result = data.get("response", {}).get("structuredContent", {}).get("result", {})
    if allowed:
        assert status == 200 and data.get("status") == "completed" and not result.get("error"), (tool, status, data)
        assert marker is None or marker in json.dumps(data), (tool, data)
    else:
        assert status >= 400 or data.get("status") in ("failed", "error") or result.get("error"), (tool, status, data)


def main(node, executor, issuance_only=False, permissions_only=False, full_delegation_only=False):
    with tempfile.TemporaryDirectory(prefix="oauth-qa-", dir=node.parent) as tmp, sync_playwright() as pw, ExitStack() as stack:
        root = Path(tmp)
        hub = Hub(stack, root, "primary", node)
        password = secret()
        hub.env.update(ADMIN_PASSWORD=password, SHELLMCP_INSPECT_ROOTS=str(root))
        hub.start()
        browser = pw.chromium.launch(executable_path=os.environ.get('CHROME_BIN') or None)
        stack.callback(browser.close)
        owner = browser.new_context()
        guest = browser.new_context()
        page = owner.new_page()
        page.goto(hub.origin + "/admin/login")
        page.locator('input[name=password]').fill(password)
        page.locator('button[type=submit]').click()
        assert any(c["name"] == "gptadmin_admin_session" for c in owner.cookies())
        callback = hub.origin + "/connect/callback"

        def worker(name):
            worker = Service(stack, root, name, executor)
            worker.env.update(HUB_URL=hub.origin, SHELLMCP_TOKEN=secret(), SHELLMCP_MODE="long_poll",
                              SHELLMCP_QUEUE="1", SHELLMCP_HEARTBEAT="0", SHELLMCP_INSPECT_ROOTS=str(root))
            worker.start()
            wait(name, lambda: hub.registered(name, "awaiting_approval"))
            return worker

        def approve(worker):
            hub.api("/mcp-relay/call", {"target": "hub", "tool": "approve_pending_server", "arguments": {"server_id": worker.target}})
            wait(worker.name, lambda: hub.registered(worker.name, "online"))

        if '--first-owner-bootstrap' not in sys.argv:
            selected = worker("selected")
            approve(selected)
        private = root / "selected-folder"
        private.mkdir()
        inside = private / "proof.txt"
        outside = root / "outside.txt"
        inside.write_text("inside-proof\n")
        outside.write_text("outside-proof\n")

        def register():
            result = expect(guest.request.post(hub.origin + "/register", data={"client_name": "Claude QA", "redirect_uris": [callback], "role": "owner", "manage_connections": True}), 201)
            return result.json()["client_id"]

        def params(client):
            verifier = secret() + secret()
            challenge = base64.urlsafe_b64encode(hashlib.sha256(verifier.encode()).digest()).decode().rstrip("=")
            return verifier, {"client_id": client, "redirect_uri": callback, "response_type": "code", "resource": hub.origin,
                              "state": secret(), "scope": "gptadmin.read gptadmin.exec offline_access",
                              "code_challenge": challenge, "code_challenge_method": "S256"}

        def exchange(client, verifier, location, status=200, redirect=callback):
            code = parse_qs(urlsplit(location).query)["code"][0]
            form = {"grant_type": "authorization_code", "client_id": client, "redirect_uri": redirect, "code": code,
                    "code_verifier": verifier, "resource": hub.origin, "role": "owner", "manage_connections": "on"}
            return expect(guest.request.post(hub.origin + "/oauth/token", form=form), status).json()

        def start(client):
            verifier, query = params(client)
            expect(page.goto(hub.origin + "/oauth/authorize?" + urlencode(dict(query, role="owner", manage_connections="on"))), 200)
            for width in (1200, 390):
                page.set_viewport_size({"width": width, "height": 900})
                assert page.locator('.card').evaluate('(el) => el.getBoundingClientRect().width') <= min(720, width - 24)
                assert page.get_by_text('Что сделать', exact=True).is_visible()
                assert page.get_by_text('Claude QA', exact=True).is_visible()
                assert page.locator('#rights-effect').count() == 1 and page.locator('#rights-effect').is_visible()
                assert 'Итог' in page.locator('#rights-effect').inner_text()
            page.set_viewport_size({"width": 1200, "height": 900})
            return verifier, query

        def configure_access():
            choice = page.locator('[name=first_choice][value=custom], [name=reconnect_choice][value=custom]')
            choice.check()
            assert page.locator('#rights-tree').is_visible()
            assert page.locator('#rights-effect').is_visible() and 'Итог' in page.locator('#rights-effect').inner_text()
            for width in (390, 1200):
                page.set_viewport_size({'width': width, 'height': 900})
                assert page.locator('#rights-effect').is_visible()
                assert page.locator('.card').evaluate('(el) => el.getBoundingClientRect().width') <= min(720, width - 24)

        refresh_tokens = {}
        connections = {}

        def submit(client, verifier, reconnect=False):
            if reconnect:
                assert page.locator('[name=reconnect_choice][value=keep]').is_checked()
            authorize = page.get_by_role("button", name="Подтвердить и подключить", exact=True)
            if authorize.count() != 1:
                raise AssertionError({"consent_buttons": page.get_by_role("button").all_text_contents(),
                                      "consent_body": page.locator("body").inner_text()[:2500]})
            with page.expect_response(lambda response: response.url == hub.origin + "/oauth/authorize" and response.request.method == "POST") as submitted:
                authorize.click()
            response = submitted.value
            assert response.status == 302, (response.status, response.text() if response.status >= 400 else "")
            page.wait_for_url(callback + "?*")
            tokens = exchange(client, verifier, page.url)
            refresh_tokens[client] = tokens["refresh_token"]
            claims = json.loads(base64.urlsafe_b64decode(tokens['access_token'].split('.')[1] + '=='))
            connections[client] = claims['oauth_binding_id']
            assert connections[client] == 'oauth-connection-' + claims['connection_id']
            return tokens["access_token"]

        def refresh(client, status):
            form = {"grant_type": "refresh_token", "client_id": client, "refresh_token": refresh_tokens[client], "resource": hub.origin}
            tokens = expect(guest.request.post(hub.origin + "/oauth/token", form=form), status).json()
            if status == 200:
                refresh_tokens[client] = tokens["refresh_token"]
                return tokens["access_token"]

        # The rights tree of a new connection: the owner opens it with the
        # checkbox; the rule of the tree is the first rule box, a machine is
        # a folded entry under its display name.
        top = page.locator("#rights-tree .box.common .rule")

        def machine(name):
            return page.locator(f"#rights-tree details.machine[data-name='{name}']")

        def customize():
            configure_access()

        def effect():
            return page.locator("#rights-effect").inner_text()

        def pick(rule, commands=None, files=None, where=None, folders=None):
            scope = rule.get_attribute("data-scope")
            for field, value in (("commands", commands), ("files", files), ("where", where)):
                if value is not None:
                    rule.locator(f'label:has(input[name="{scope}{field}"][value="{value}"])').click()
            if folders is not None:
                rule.locator(f'textarea[name="{scope}folders"]').fill(folders)

        def hidden_form(query):
            return dict(query, consent=page.locator('[name=consent]').get_attribute("value"),
                        onboarding_token=page.locator('[name=onboarding_token]').get_attribute("value"))

        def api(status, token, path, method="GET", body=None):
            actual, result = hub.request(path, body, token, method)
            assert actual == status, (path, actual, status)
            return result

        def facade(token, tool, code):
            # The facade tools ask for the instruction context once.
            arguments = {"code": code}
            call = {"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": {"name": tool, "arguments": arguments}}
            result = api(200, token, "/mcp", "POST", call)["result"]
            if result.get("isError"):
                details = result["structuredContent"]
                assert details.get("executed") is False and details["error"]["code"] == "instructions_required", details
                arguments["context"] = details["context"]
                result = api(200, token, "/mcp", "POST", call)["result"]
            return result

        def profile(id, body, etag="*"):
            status, details = hub.request("/admin/api/access-profiles/" + id, body, method="PUT", headers={"If-Match": etag})
            assert status == 200, (status, details)

        def bind_owner(client_id, profile_id):
            path = "/admin/api/client-bindings/" + client_id
            binding, = [row for row in api(200, hub.owner, "/admin/api/clients")["clients"] if row["id"] == client_id]
            chosen = api(200, hub.owner, "/admin/api/access-profiles/" + profile_id)
            return api(200, hub.owner, path, "PUT", {
                "profile_id": profile_id, "profile_version": chosen["version"],
                "binding_revision": binding["binding_revision"], "confirm": True})

        if '--reconnect-app-owner' in sys.argv:
            client = register()
            verifier, _ = start(client)
            submit(client, verifier)
            verifier, query = params(client)
            page.goto(hub.origin + '/oauth/authorize?' + urlencode(dict(query, connection_id=connections[client])))
            page.locator('[name=reconnect_choice][value=profile]').check()
            page.locator('#reconnect-profile-select').select_option('owner-full')
            page.locator('[name=reconnect_fleet_ack]').check()
            summary = page.locator('#rights-effect').inner_text()
            token = submit(client, verifier)
            result = facade(token, 'exec', "return await mcp.call('hub','access_clients',{action:'whoami'});")
            identity = result.get('structuredContent', {}).get('result', {})
            assert identity.get('admin') is True, ('effective owner mismatch', identity)
            result = facade(token, 'exec', "return await mcp.call('hub','access_profiles',{action:'list'});")
            assert not result.get('isError') and 'profiles' in json.dumps(result), result
            result = facade(token, 'exec', f"return await mcp.call({json.dumps(selected.target)}, 'shell_exec', {{cmd:'printf qa-owner-child'}});")
            assert not result.get('isError') and 'qa-owner-child' in json.dumps(result), result
            assert 'владел' in summary.lower(), ('owner absent from consent summary although app is owner', summary)
            print('RECONNECT APP OWNER PASSED', flush=True)
            return

        if '--execution-only' in sys.argv:
            client = register()
            verifier, _ = start(client)
            page.locator('[name=first_choice][value=profile]').check()
            page.locator('[name=existing_profile]').select_option('owner-full')
            page.locator('[name=existing_fleet_ack]').check()
            token = submit(client, verifier)
            schema = api(200, token, '/mcp', 'POST', {'jsonrpc':'2.0', 'id':1, 'method':'tools/call',
                'params':{'name':'schema', 'arguments':{'target':selected.target, 'tool':'shell_exec', 'detail':'full'}}})
            result = schema.get('result', {})
            definitions = result.get('structuredContent', {}).get('response', {}).get('tools', [])
            assert not result.get('isError') and any(t.get('name') == 'shell_exec' and isinstance(t.get('inputSchema'), dict) for t in definitions), schema
            if '--execution-url' in sys.argv:
                url = sys.argv[sys.argv.index('--execution-url') + 1]
                parsed = urlsplit(url)
                if parsed.scheme != 'http' or parsed.hostname not in ('127.0.0.1', 'localhost', '::1') or parsed.username:
                    raise ValueError('fixture must use loopback HTTP')
                request = urllib.request.Request(url, data=json.dumps({'probe':'hostname'}).encode(), headers={'Content-Type':'application/json'})
                try:
                    with urllib.request.urlopen(request, timeout=10):
                        pass
                except urllib.error.HTTPError as error:
                    print(json.dumps({'schema':'passed', 'execution':'failed', 'detail':f'HTTP {error.code}'}))
                    sys.exit(1)
                print(json.dumps({'schema':'passed', 'execution':'failed', 'detail':'fixture cannot prove execution'}))
                sys.exit(1)
            called = facade(token, 'exec', f"return await mcp.call({json.dumps(selected.target)}, 'shell_exec', {{cmd:'hostname'}});")
            outcome = called.get('structuredContent', {})
            command = outcome.get('result', {})
            assert not called.get('isError') and outcome.get('status') == 'completed' and command.get('ok') is True, outcome
            assert command.get('returncode') == 0 and command.get('exit_code') == 0 and command.get('stdout', '').strip() == socket.gethostname(), outcome
            print(json.dumps({'schema':'passed', 'hostname':'passed'}))
            return

        if '--first-owner-bootstrap' in sys.argv:
            client = register()
            verifier, _ = start(client)
            assert page.locator('[name=first_choice][value=default]').is_checked()
            page.locator('[name=first_choice][value=profile]').check()
            page.locator('[name=existing_profile]').select_option('owner-full')
            assert 'Итог' in effect()
            page.locator('[name=existing_fleet_ack]').check()
            token = submit(client, verifier)
            result = facade(token, 'exec', "return await mcp.call('hub','access_profiles',{action:'list'});")
            assert not result.get('isError') and 'profiles' in json.dumps(result), result
            print(json.dumps({'first_owner_oauth_mcp': True, 'explicit_selection': True, 'profile_list_authorized': True}))
            return

        if full_delegation_only:
            profile('full-delegation', {'name': 'Full selected profile', 'access_mode': 'full',
                    'allowed_targets': [selected.target], 'allowed_tools': ['shell_exec']})
            profile('owner-superuser', {'name': 'Full owner profile', 'access_mode': 'full',
                    'allowed_targets': ['*'], 'allowed_tools': ['*']})
            delegate = register()
            verifier, _ = start(delegate)
            submit(delegate, verifier)
            verifier, query = params(delegate)
            page.goto(hub.origin + '/oauth/authorize?' + urlencode(dict(query, connection_id=connections[delegate])))
            assert page.locator('[name=reconnect_choice][value=keep]').is_checked()
            page.locator('[name=reconnect_choice][value=profile]').check()
            assert page.locator('#reconnect-profile-select option[value="owner-full"]').count() == 1
            assert page.locator('#reconnect-profile-select option[value="owner-superuser"]').count() == 1
            customize()
            page.locator('[name=rights_manage]').check()
            assert page.locator('#rights_delegate option[value="owner-superuser:1"]').count() == 1
            assert page.locator('#rights_delegate option[value="full-delegation:1"]').count() == 1, 'full profile missing from delegation'
            assert page.locator('#rights_delegate').input_value() == '', 'delegation selected automatically'
            page.locator('#rights_delegate').select_option('full-delegation:1')
            assert 'Full selected profile' in effect()
            manager = submit(delegate, verifier)
            issued = api(200, manager, '/admin/api/mcp/issue-token', 'POST',
                         {'client_id': 'full-delegated-child', 'profile_id': 'full-delegation'})
            assert issued['access_mode'] == 'full' and issued['role'] == 'client'
            records = api(200, hub.owner, '/admin/api/clients')['clients']
            child, = [r for r in records if r['id'] == issued['token_id']]
            assert child['profile_id'] == 'full-delegation' and child['profile_version'] == 1
            api(403, manager, '/admin/api/mcp/issue-token', 'POST', {'client_id': 'bad-role', 'profile_id': 'full-delegation', 'role': 'owner'})
            api(403, manager, '/admin/api/mcp/issue-token', 'POST', {'client_id': 'bad-profile', 'profile_id': 'owner-superuser'})
            old = api(200, hub.owner, '/admin/api/access-profiles/full-delegation')
            profile('full-delegation', {'name': 'Changed full profile', 'access_mode': 'full',
                    'allowed_targets': [selected.target], 'allowed_tools': ['shell_exec']}, etag='"'+str(old['version'])+'"')
            api(403, manager, '/admin/api/mcp/issue-token', 'POST', {'client_id': 'stale-full', 'profile_id': 'full-delegation'})
            api(200, hub.owner, '/admin/api/clients/' + connections[delegate], 'DELETE')
            api(401, manager, '/admin/api/clients')
            print(json.dumps({'full_delegation': True, 'explicit': True, 'readback': True, 'role_escalation_denied': True}))
            return

        if '--owner-boundary-red' in sys.argv:
            profile('read-ceiling', {'name': 'Read ceiling', 'access_mode': 'full', 'approval_mode':'read_only',
                    'allowed_targets': ['*'], 'allowed_tools': ['*']})
            profile('owner-superuser', {'name': 'Full owner profile', 'access_mode': 'full',
                    'allowed_targets': ['*'], 'allowed_tools': ['*']})
            delegate = register()
            verifier, _ = start(delegate)
            customize()
            page.locator('[name=rights_manage]').check()
            page.locator('#rights_delegate').select_option('read-ceiling:1')
            assert page.locator('#rights_delegate_owner').is_disabled(), 'read-only approval cannot delegate owner'
            forged = page.locator('form:has(#rights_delegate)').evaluate('f => Object.fromEntries(new FormData(f))')
            forged['rights_delegate_owner'] = 'on'
            expect(owner.request.post(hub.origin + '/oauth/authorize', form=forged, headers={'Origin': hub.origin}), 403)
            page.locator('#rights_delegate').select_option('owner-superuser:1')
            assert not page.locator('#rights_delegate_owner').is_checked()
            page.locator('#rights_delegate_owner').check()
            for width in (390, 1200):
                page.set_viewport_size({'width': width, 'height': 900})
                assert page.locator('#rights-effect:visible').count() == 1
                assert 'роль владельца' in effect() and 'привилегированными подключениями' in effect()
            manager = submit(delegate, verifier)
            issue = '/admin/api/mcp/issue-token'
            api(403, manager, '/admin/api/access-profiles')
            ordinary = api(200, manager, issue, 'POST', {'client_id':'ordinary-full', 'profile_id':'owner-superuser'})
            assert ordinary['role'] == 'client'
            api(403, ordinary['access_token'], '/admin/api/access-profiles')
            api(403, manager, issue, 'POST', {'client_id':'wrong-profile', 'role':'owner'})
            issued = api(200, manager, '/admin/api/mcp/issue-token', 'POST',
                         {'client_id': 'owner-boundary-child', 'profile_id': 'owner-superuser', 'role': 'owner'})
            status, _ = hub.request('/admin/api/access-profiles', token=issued['access_token'])
            assert status == 200, f'owner-only profile administration denied: HTTP {status}'
            status, _ = hub.request('/admin/api/access-profiles/owner-boundary-created',
                {'name':'Owner proof','access_mode':'readonly','allowed_targets':['hub'],'allowed_tools':['schema']},
                token=issued['access_token'], method='PUT', headers={'If-Match':'*'})
            assert status == 200
            child = issued['access_token']
            assert api(200, hub.owner, '/admin/api/access-profiles/owner-boundary-created')['name'] == 'Owner proof'
            plain = api(200, hub.owner, issue, 'POST', {'client_id':'binding-proof'})
            inventory = api(200, child, '/admin/api/clients')['clients']
            row, = [r for r in inventory if r['id'] == plain['token_id']]
            api(200, child, '/admin/api/client-bindings/' + row['id'], 'PUT', {
                'profile_id':'owner-boundary-created', 'profile_version':1,
                'binding_revision':row['binding_revision'], 'confirm':True})
            assert any(r['id'] == row['id'] and r['profile_id'] == 'owner-boundary-created'
                       for r in api(200, hub.owner, '/admin/api/clients')['clients'])
            target = api(200, hub.owner, issue, 'POST', {'client_id':'privileged-proof','role':'admin'})
            api(200, child, '/admin/api/client-roles/' + target['token_id'], 'PUT', {'role':'owner'})
            api(200, child, '/admin/api/clients/' + target['token_id'], 'DELETE')
            api(401, target['access_token'], '/admin/api/clients')
            profile('owner-superuser', {'name':'Revised', 'access_mode':'full', 'allowed_targets':['*'], 'allowed_tools':['*']}, '"1"')
            api(401, child, '/admin/api/access-profiles')
            api(403, manager, issue, 'POST', {'client_id':'stale-owner', 'profile_id':'owner-superuser', 'role':'owner'})
            print('owner profile write, privileged role change, revoke, ordinary full denial and stale denial passed')
            return

        if '--owner-reconnect' in sys.argv:
            app = register()
            verifier, _ = start(app)
            submit(app, verifier)
            verifier, query = params(app)
            page.goto(hub.origin + '/oauth/authorize?' + urlencode(dict(query, connection_id=connections[app])))
            customize()
            page.locator('[name=rights_manage]').check()
            page.locator('#rights_delegate').select_option('owner-full')
            ack = page.locator('#rights_delegate_owner')
            assert not ack.is_checked() and ack.evaluate('e => e.required')
            page.locator('[name=reconnect_choice][value=keep]').check()
            assert ack.is_disabled() and 'роль владельца' not in effect()
            customize()
            form = page.locator('form:has(#rights_delegate)').evaluate('f => Object.fromEntries(new FormData(f))')
            expect(owner.request.post(hub.origin + '/oauth/authorize', form=form, headers={'Origin': hub.origin}), 403)
            ack.check()
            assert 'роль владельца' in effect() and 'выдача прав недоступна' not in effect()
            manager = submit(app, verifier)
            issue = '/admin/api/mcp/issue-token'
            api(403, manager, issue, 'POST', {'client_id':'no-role'})
            issued = api(200, manager, issue, 'POST', {'client_id':'synthetic-owner', 'role':'owner'})
            child = issued['access_token']
            result = facade(child, 'exec', "return await mcp.call('hub','access_profiles',{action:'list'});")
            assert not result.get('isError') and 'profiles' in json.dumps(result), result
            api(200, hub.owner, '/admin/api/clients/' + connections[app], 'DELETE')
            api(401, child, '/admin/api/access-profiles')
            print('reconnect without stored profile, missing confirmation denial, MCP owner operation and parent revocation passed')
            return

        if issuance_only:
            issue = "/admin/api/mcp/issue-token"
            read_profile = {"name": "Exact folder read", "access_mode": "readonly", "allowed_targets": [selected.target],
                            "allowed_tools": ["file_editor"], "read_roots": [str(private)]}
            profile("reader", read_profile)
            profile("broader", dict(read_profile, name="Broader reader", read_roots=[str(root)]))
            owner_issued = api(200, hub.owner, issue, "POST", {"client_id": "owner-created-admin", "role": "admin"})
            assert owner_issued["role"] == "admin" and owner_issued["access_mode"] == "full"
            delegate = register()
            verifier, _ = start(delegate)
            customize()
            assert page.locator("#rights_delegate").is_disabled()
            page.locator('input[name=rights_manage]').check()
            assert page.locator("#rights_delegate").is_enabled()
            assert page.locator('#rights_delegate option:checked').get_attribute('value') == ''
            assert "не шире профиля" not in effect()
            page.locator("#rights_delegate").select_option(label="Exact folder read (версия 1)")
            assert "выдача только на чтение" in effect() and "Exact folder read (версия 1)»" in effect()
            manager = submit(delegate, verifier)
            valid = {"client_id": "delegated-reader", "profile_id": "reader", "ttl_days": 2}
            denied_ids = set()
            for changes in ({"role": None}, {"role": "client"}, {"role": "owner"}, {"access_mode": "full"},
                            {"profile_id": ""}, {"profile_id": "broader"}, {"client_id": delegate},
                            {"client_id": "owner-created-admin"}, {"client_id": owner_issued["token_id"]}):
                # Use distinct IDs so a failed assertion cannot be explained by a previous duplicate.
                attempt = dict(valid, client_id="denied-" + secret()[:8])
                attempt.update(changes)
                api(403, manager, issue, "POST", attempt)
                if attempt["client_id"].startswith("denied-"):
                    denied_ids.add(attempt["client_id"])

            with ThreadPoolExecutor(max_workers=2) as pool:
                results = list(pool.map(lambda _: hub.request(issue, valid, manager, "POST"), range(2)))
            assert sorted(status for status, _ in results) == [200, 403]
            created = next(record for status, record in results if status == 200)
            assert created["role"] == "client" and created["access_mode"] == "readonly" and created["expires_in"] == 172800
            child, token_id = created["access_token"], created["token_id"]
            denied_ids.add("stale-revision")

            tool_args = {"code": "const issued = await mcp.call('hub', 'access_clients', {action: 'issue', client_id: 'mcp-reader', profile_id: 'reader'}); return {ok: issued.ok, role: issued.role};"}
            call = {"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": {"name": "exec", "arguments": tool_args}}
            result = api(200, manager, "/mcp", "POST", call)["result"]
            if result.get("isError"):
                detail = result["structuredContent"]
                assert detail.get("executed") is False and detail["error"]["code"] == "instructions_required"
                tool_args["context"] = detail["context"]
                result = api(200, manager, "/mcp", "POST", call)["result"]
            assert not result.get("isError") and '"client"' in json.dumps(result["structuredContent"])

            def inventory():
                return api(200, hub.owner, "/admin/api/clients")["clients"]

            records = inventory()
            current, = [record for record in records if record["client_id"] == valid["client_id"]]
            assert current["id"] == token_id and current["profile_id"] == "reader" and current["profile_version"] == 1
            assert any(r["client_id"] == "mcp-reader" and r["profile_version"] == 1 and r["role"] == "client" for r in records)
            api(403, manager, "/admin/api/mcp/tokens/" + token_id + "/value")
            api(403, manager, "/admin/api/mcp/tokens/" + owner_issued["token_id"] + "/value")
            api(403, child, issue, "POST", dict(valid, client_id="nested"))
            pinned, = [row for row in api(200, hub.owner, "/admin/api/clients")["clients"] if row["id"] == token_id]
            api(409, hub.owner, "/admin/api/client-bindings/" + token_id, "DELETE",
                {"binding_revision": pinned["binding_revision"], "confirm": True})

            hub.stop()
            hub.start()
            relay(hub, child, selected.target, "file_editor", {"action": "view", "path": str(inside)}, True, "inside-proof")
            relay(hub, child, selected.target, "file_editor", {"action": "view", "path": str(outside)}, False)
            relay(hub, child, selected.target, "file_editor", {"action": "delete", "path": str(inside)}, False)
            assert inside.read_text() == "inside-proof\n"
            profile("reader", dict(read_profile, read_roots=[str(root)]), etag='"1"')
            api(403, manager, issue, "POST", dict(valid, client_id="stale-revision"))
            api(401, child, "/mcp-relay/call", "POST", {"target": selected.target, "tool": "file_editor",
                "arguments": {"action": "view", "path": str(outside)}})
            assert denied_ids.isdisjoint(record["client_id"] for record in inventory())
            print(json.dumps({"version": hub.api("/version"), "owner_issuance_preserved": True,
                              "delegated_http_and_mcp_issuance": True, "one_commit_for_duplicate_id": True,
                              "readonly_profile_revision_persisted": True, "stale_revision_denied": True,
                              "no_role_self_privileged_or_credential_retrieval": True}))
            return

        default = register()
        verifier, query = start(default)
        configure_access()
        assert page.locator('#rights-tree').is_visible()
        page.locator('[name=first_choice][value=default]').check()
        assert "Может запускать команды и изменять разрешённые файлы. Не может управлять доступом." in page.locator("body").inner_text()
        assert "Действуют правила сервера и машин." in page.locator("body").inner_text()
        assert page.locator("#rights-tree").is_hidden() and machine("Shell: selected").count() == 1
        if not __import__("re").match(r"^\d+ (машина|машины|машин), отдельно: 0$", page.locator("#rights-machine-count").text_content()):
            raise AssertionError({"machine_count": page.locator("#rights-machine-count").text_content()})
        forged = dict(hidden_form(query), customize_access="on", rights_manage="on", rights_files="none")
        expect(owner.request.post(hub.origin + "/oauth/authorize", form=forged, headers={"Origin": "https://foreign.invalid"}), 403)
        expect(guest.request.post(hub.origin + "/oauth/authorize", form=dict(forged, password=password), headers={"Origin": hub.origin}), 403)
        normal = guest.new_page()
        expect(normal.goto(page.url), 200)
        # A visitor without the owner session gets neither the tree nor its fields.
        assert normal.locator("#customize").count() == 0 and normal.locator("#rights-tree").count() == 0
        login_page = browser.new_context().new_page()
        expect(login_page.goto(page.url), 200)
        assert login_page.get_by_role("heading", name="Вход в BezHands", exact=True).is_visible()
        login_page.locator('input[name=password]').fill(password)
        with login_page.expect_response(lambda response: response.url == hub.origin + "/oauth/authorize" and response.request.method == "POST") as signed_in:
            login_page.get_by_role("button", name="Продолжить", exact=True).click()
        assert signed_in.value.status == 303
        assert urlsplit(login_page.url).path == "/oauth/authorize"
        assert login_page.locator('[name=first_choice][value=custom]').is_visible()
        assert login_page.get_by_role("button", name="Подтвердить и подключить", exact=True).is_visible()
        login_page.context.close()
        normal.close()
        default_token = submit(default, verifier)
        api(403, default_token, "/admin/api/clients")
        owner_app = register()
        owner_verifier, owner_query = start(owner_app)
        stale_forged = dict(hidden_form(owner_query), customize_access='on', existing_profile='no-such-profile', existing_fleet_ack='on')
        expect(owner.request.post(hub.origin + '/oauth/authorize', form=stale_forged, headers={'Origin': hub.origin}), 403)
        page.locator('[name=first_choice][value=profile]').check()
        page.locator('[name=existing_profile]').select_option('owner-full')
        assert page.locator('[name=existing_fleet_ack]').is_visible()
        owner_forged = dict(hidden_form(owner_query), customize_access='on', existing_profile='owner-full')
        expect(owner.request.post(hub.origin + '/oauth/authorize', form=owner_forged, headers={'Origin': hub.origin}), 403)
        page.locator('[name=existing_fleet_ack]').check()
        full_token = submit(owner_app, owner_verifier)
        api(200, full_token, '/admin/api/clients')
        expect(owner.request.post(hub.origin + "/oauth/authorize", form=forged, headers={"Origin": hub.origin}), 403)
        verifier, query = params(default)
        page.goto(hub.origin + '/oauth/authorize?' + urlencode(dict(query, connection_id=connections[default])))
        for width in (1200, 390):
            page.set_viewport_size({"width": width, "height": 900})
            assert page.locator('.card').evaluate('(el) => el.getBoundingClientRect().width') <= min(720, width - 24)
            assert page.get_by_text('Сейчас у этого подключения', exact=True).is_visible()
            assert page.locator('#rights-effect').is_visible() and 'Итог' in effect()
        page.set_viewport_size({"width": 1200, "height": 900})
        assert page.locator('[name=reconnect_choice][value=keep]').is_checked()
        assert page.locator("#reconnect-custom").is_hidden()
        page.locator('[name=reconnect_choice][value=profile]').check()
        assert page.locator('#reconnect-profile-select option[value="owner-full"]').count() == 1
        assert 'выберите профиль' in effect()
        configure_access()

        # Reconnect only the selected binding, deny direct files and commands.
        isolated = register()
        verifier, _ = start(isolated)
        original = submit(isolated, verifier)
        relay(hub, original, selected.target, 'file_editor', {'action': 'view', 'path': str(inside)}, True, 'inside-proof')
        verifier, query = params(isolated)
        binding = connections[isolated]
        page.goto(hub.origin + '/oauth/authorize?' + urlencode(dict(query, connection_id=binding)))
        configure_access()
        page.locator('[name=rights_manage]').check()
        assert page.locator('#rights_delegate option:checked').get_attribute('value') == ''
        assert 'Нет подходящих профилей' in page.locator('#rights-delegate').inner_text()
        assert 'выдача прав недоступна' in effect()
        page.locator('[name=rights_manage]').uncheck()
        pick(top, commands='off', files='none')
        for width in (390, 1200):
            page.set_viewport_size({'width': width, 'height': 900})
            assert page.locator('#rights-effect').is_visible() and 'команды: нет' in effect() and 'файлы: нет' in effect()
        restricted = submit(isolated, verifier)
        assert connections[isolated] == binding
        claims = json.loads(base64.urlsafe_b64decode(restricted.split('.')[1] + '=='))
        effective = api(200, hub.owner, '/admin/api/access-profiles/' + claims['profile_id'])
        assert 'shell_exec' not in effective['allowed_tools'] and 'file_editor' not in effective['allowed_tools'], effective
        assert 'access_clients' not in effective['allowed_tools'], effective
        for bearer in (original, restricted, refresh(isolated, 200)):
            relay(hub, bearer, selected.target, 'file_editor', {'action': 'view', 'path': str(inside)}, False)
            relay(hub, bearer, selected.target, 'shell_exec', {'cmd': 'printf not-allowed'}, False)
        if permissions_only:
            print(json.dumps({'restricted_reconnect_actual_readback': True, 'preview_390_1200': True,
                              'empty_delegation': True, 'owner_profile_separate': True}))
            return

        legacy = register()
        verifier, _ = start(legacy)
        submit(legacy, verifier)
        profile("legacy-profile", {"name": "Legacy admin profile", "access_mode": "full", "allowed_targets": ["hub"], "allowed_tools": ["access_clients"]})
        bind_owner(connections[legacy], "legacy-profile")
        api(200, hub.owner, "/admin/api/client-roles/" + connections[legacy], "PUT", {"role": "admin"})
        verifier, query = params(legacy)
        page.goto(hub.origin + '/oauth/authorize?' + urlencode(dict(query, connection_id=connections[legacy])))
        current = page.locator("table.rights").first.inner_text()
        assert "Legacy admin profile" in current and "Другие подключения" in current, current
        assert page.locator('[name=reconnect_choice][value=keep]').is_checked()
        assert page.locator("#reconnect-custom").is_hidden()
        legacy_token = submit(legacy, verifier, reconnect=True)
        api(200, legacy_token, "/admin/api/clients")


        # A connection limited by the tree: no commands, editing inside one
        # folder of one machine.
        scoped = register()
        verifier, query = start(scoped)
        customize()
        pick(top, commands="off", files="edit", where="folders", folders=str(private))
        assert top.locator("textarea").is_visible()
        folder_rule = "команды: нет · файлы: читать и изменять (" + str(private) + ")"
        inherited = machine("Shell: selected").locator(".inherited").text_content()
        summary = effect()
        assert inherited == "Права сверху: " + folder_rule, (inherited, summary)
        assert folder_rule in summary and "Итог" in summary and "Shell: selected" in summary, summary
        identity = machine("Shell: selected").get_attribute("data-identity")
        invalid = dict(hidden_form(query), customize_access="on", rights_files="edit", rights_where="folders", rights_folders=str(private))
        # Commands cannot be limited to folders, and a delegated profile needs the right to manage.
        expect(owner.request.post(hub.origin + "/oauth/authorize", form=dict(invalid, rights_commands="on"), headers={"Origin": hub.origin}), 403)
        expect(owner.request.post(hub.origin + "/oauth/authorize", form=dict(invalid, rights_commands="off", rights_delegate="legacy-profile:1"), headers={"Origin": hub.origin}), 403)
        scoped_token = submit(scoped, verifier)
        # The owner's inspection outside the executor roots must not pass to the new client.
        with tempfile.TemporaryDirectory(dir=node.parent) as other:
            report = Path(other) / "report.txt"
            report.write_text("owner-inspection-proof")
            inspect = {"action": "read_file", "path": str(report)}
            issued = api(200, hub.owner, "/admin/api/mcp/issue-token", "POST",
                         {"client_id": "inspection-owner", "role": "owner", "access_mode": "full"})
            relay(hub, issued["access_token"], "file:" + selected.name, "system_inspect", inspect, True, "owner-inspection-proof")
            relay(hub, scoped_token, "file:" + selected.name, "system_inspect", inspect, False)

        profile("delegable", {"name": "Selected-machine folder read", "access_mode": "readonly",
                              "allowed_targets": [selected.target], "allowed_tools": ["file_editor"], "read_roots": [str(private)]})

        # A connection that manages other connections within the profile the
        # owner named, and reads the machine itself.
        delegated = register()
        verifier, query = start(delegated)
        customize()
        page.locator('input[name=rights_manage]').check()
        pick(top, commands="off", files="read")
        page.locator("#rights_delegate").select_option(label="Selected-machine folder read (версия 1)")
        assert "выдача только на чтение" in effect() and "Selected-machine folder read (версия 1)»" in effect()
        posted = dict(hidden_form(query), customize_access="on", rights_manage="on", rights_commands="off", rights_files="none", **{"machine_" + identity: "on"})
        expect(owner.request.post(hub.origin + "/oauth/authorize", form=dict(posted, client_id=legacy), headers={"Origin": hub.origin}), 403)
        pending = expect(owner.request.post(hub.origin + "/oauth/authorize", form=posted, headers={"Origin": hub.origin}, max_redirects=0), 302)
        exchange(delegated, "bad", pending.headers["location"], 400)
        delegated_token = submit(delegated, verifier)
        ordinary = api(200, hub.owner, "/admin/api/mcp/issue-token", "POST", {"client_id": "fixture-ordinary", "role": "client", "ttl_days": 1})
        revoked = api(200, hub.owner, "/admin/api/mcp/issue-token", "POST", {"client_id": "fixture-revoked", "role": "client", "ttl_days": 1})
        api(200, hub.owner, "/admin/api/clients/" + revoked["token_id"], "DELETE")
        profile("fixture-profile-a", {"name": "Fixture profile A", "access_mode": "readonly", "allowed_targets": [], "allowed_tools": []})
        profile("fixture-profile-b", {"name": "Fixture profile B", "access_mode": "readonly", "allowed_targets": [], "allowed_tools": []})
        admin = api(200, hub.owner, "/admin/api/mcp/issue-token", "POST", {"client_id": "fixture-profile-admin", "role": "admin", "ttl_days": 1})
        for label, credential in (("owner", hub.owner), ("admin", admin["access_token"])):
            profiles = api(200, credential, "/admin/api/access-profiles")["profiles"]
            actual = facade(credential, "exec", "return await mcp.call('hub', 'access_profiles', {action: 'list'});")
            assert not actual.get("isError")
            body = actual["structuredContent"]["result"]
            if "response" in body:
                body = body["response"]
            assert profiles == body["profiles"]
            ids = [row["id"] for row in profiles]
            assert ids == sorted(ids)
            expected = {"fixture-profile-a": "Fixture profile A", "fixture-profile-b": "Fixture profile B"}
            assert {row["id"]: row["name"] for row in profiles if row["id"] in expected} == expected
            assert all(ordinary["access_token"] not in json.dumps(row) and admin["access_token"] not in json.dumps(row) for row in profiles)
        for label, credential in (("delegated", delegated_token), ("ordinary", ordinary["access_token"])):
            status, _ = hub.request("/admin/api/access-profiles", token=credential)
            assert status == 403, (label, status)
            status, _ = hub.request("/admin/api/access-profiles?tool_tree=1", token=credential)
            assert status == 403, (label, status)
            denied = facade(credential, "exec", "return await mcp.call('hub', 'access_profiles', {action: 'list'});")
            assert denied["structuredContent"]["status"] == "failed" and denied["structuredContent"]["error"]["code"] == "forbidden", label
        print("Profile list: owner/admin same sorted Web/MCP rows; delegated/ordinary denied; tool tree denied", flush=True)
        for label, credential in (("owner", hub.owner), ("admin", admin["access_token"])):
            for profile_id, name in (("fixture-profile-a", "Fixture profile A"), ("fixture-profile-b", "Fixture profile B")):
                path = "/admin/api/access-profiles/" + profile_id
                response = owner.request.get(hub.origin + path, headers={"Authorization": "Bearer " + credential})
                assert response.status == 200
                web, etag = response.json(), response.headers.get("etag")
                mcp = facade(credential, "exec", "return await mcp.call('hub','access_profiles',{action:'get',id:" + json.dumps(profile_id) + "});")
                actual = mcp["structuredContent"]["result"]
                if "response" in actual:
                    actual = actual["response"]
                assert actual.pop("etag") == etag and actual == web and web["id"] == profile_id and web["name"] == name, label
                assert ordinary["access_token"] not in json.dumps(actual) and admin["access_token"] not in json.dumps(actual)
            assert hub.request("/admin/api/access-profiles/fixture-missing", token=credential)[0] == 404
        for label, credential in (("delegated", delegated_token), ("ordinary", ordinary["access_token"])):
            assert hub.request("/admin/api/access-profiles/fixture-profile-a", token=credential)[0] == 403, label
            denied = facade(credential, "exec", "return await mcp.call('hub','access_profiles',{action:'get',id:'fixture-profile-a'});")
            assert denied["structuredContent"]["status"] == "failed" and denied["structuredContent"]["error"]["code"] == "forbidden", label
        print("Profile get: owner/admin exact Web/MCP fields and ETag; missing 404; delegated/ordinary denied", flush=True)
        for credential, visible, hidden in ((hub.owner, [ordinary["token_id"], revoked["token_id"]], []),
                                            (delegated_token, [ordinary["token_id"], connections[default]], [revoked["token_id"], connections[delegated], connections[legacy]])):
            web = api(200, credential, "/admin/api/clients")["clients"]
            mcp = facade(credential, "exec", "return await mcp.call('hub', 'access_clients', {action: 'list'});")
            assert not mcp.get("isError"), "list denied"
            result = mcp["structuredContent"]["result"]
            if "response" in result:
                result = result["response"]
            actual = result["clients"]
            assert sorted(json.dumps(row, sort_keys=True) for row in web) == sorted(json.dumps(row, sort_keys=True) for row in actual)
            for rows in (web, actual):
                ids = {row["id"] for row in rows}
                assert set(visible) <= ids and not set(hidden) & ids
                assert all(ordinary["access_token"] not in json.dumps(row) and revoked["access_token"] not in json.dumps(row) for row in rows)
        status, _ = hub.request("/admin/api/clients", token=ordinary["access_token"])
        assert status == 403
        denied = facade(ordinary["access_token"], "exec", "return await mcp.call('hub', 'access_clients', {action: 'list'});")
        assert denied["structuredContent"]["status"] == "failed" and denied["structuredContent"]["error"]["code"] == "forbidden"
        listing = api(200, delegated_token, "/admin/api/clients")["clients"]
        assert connections[default] in [item["id"] for item in listing] and connections[delegated] not in [item["id"] for item in listing]
        assert connections[legacy] not in [item["id"] for item in listing]
        mcp = facade(delegated_token, "exec", "return await mcp.call('hub', 'access_clients', {action: 'list'});")
        assert not mcp.get("isError") and connections[default] in json.dumps(mcp), mcp.get("structuredContent", {}).get("error")
        api(403, delegated_token, "/admin/api/clients/" + connections[delegated], "DELETE")
        api(403, delegated_token, "/admin/api/client-roles/" + connections[default], "PUT", {"role": "owner"})
        api(403, delegated_token, "/admin/api/client-bindings/" + connections[default], "PUT", {"profile_id": "anything"})
        api(403, delegated_token, "/admin/api/client-bindings/" + connections[legacy], "PUT", {"profile_id": "delegable"})
        api(403, delegated_token, "/admin/api/client-bindings/" + connections[default], "PUT", {"profile_id": "delegable"})
        bind_owner(connections[default], "delegable")
        api(403, delegated_token, "/admin/api/settings")
        api(403, delegated_token, "/admin/api/mcp/issue-token", "POST", {})

        # The rule of the tree also for machines approved later.
        fleet = register()
        verifier, query = start(fleet)
        customize()
        assert not page.locator('input[name=rights_new_machines]').is_checked()
        page.locator('input[name=rights_new_machines]').check()
        assert page.locator('input[name=future_machines_ack]').is_visible()
        no_future_ack = dict(hidden_form(query), customize_access='on', rights_new_machines='on', rights_files='read')
        expect(owner.request.post(hub.origin + '/oauth/authorize', form=no_future_ack, headers={'Origin': hub.origin}), 403)
        page.locator('input[name=future_machines_ack]').check()
        assert "Новые машины флота" in effect()
        fleet_token = submit(fleet, verifier)
        fleet_claims = json.loads(base64.urlsafe_b64decode(fleet_token.split('.')[1] + '=='))
        another = register()
        verifier, query = start(another)
        page.locator('[name=first_choice][value=profile]').check()
        page.locator('[name=existing_profile]').select_option(fleet_claims['profile_id'])
        assert page.locator('[name=existing_fleet_ack]').is_visible()
        without_ack = dict(hidden_form(query), customize_access='on', existing_profile=fleet_claims['profile_id'])
        expect(owner.request.post(hub.origin + '/oauth/authorize', form=without_ack, headers={'Origin': hub.origin}), 403)
        page.locator('[name=existing_fleet_ack]').check()
        another_token = submit(another, verifier)

        def view(token, target, path, allowed, marker=None):
            relay(hub, token, target, "file_editor", {"action": "view", "path": str(path)}, allowed, marker)

        view(scoped_token, selected.target, inside, True, "inside-proof")
        view(scoped_token, selected.target, outside, False)
        view(delegated_token, selected.target, outside, True, "outside-proof")
        relay(hub, delegated_token, selected.target, "file_editor", {"action": "delete", "path": str(outside)}, False)
        view(default_token, selected.target, inside, True, "inside-proof")
        view(default_token, selected.target, outside, False)
        relay(hub, default_token, selected.target, "file_editor", {"action": "delete", "path": str(inside)}, False)
        relay(hub, scoped_token, selected.target, "file_editor", {"action": "str_replace", "path": str(inside), "old_text": "inside-proof", "new_text": "edited-proof"}, True)
        assert "edited-proof" in inside.read_text()
        relay(hub, scoped_token, selected.target, "shell_exec", {"cmd": "printf should-not-run"}, False)
        # The same rights through the facade tools a client really uses.
        read = facade(scoped_token, "exec", f"return await mcp.call({json.dumps(selected.target)}, 'file_editor', {{action: 'view', path: {json.dumps(str(inside))}}});")
        assert "edited-proof" in json.dumps(read), read
        edited = facade(scoped_token, "exec", f"return await mcp.call({json.dumps(selected.target)}, 'file_editor', {{action: 'str_replace', path: {json.dumps(str(inside))}, old_text: 'edited-proof', new_text: 'facade-proof'}});")
        assert "facade-proof" in inside.read_text(), edited
        refused = facade(scoped_token, "exec", f"return await mcp.call({json.dumps(selected.target)}, 'file_editor', {{action: 'view', path: {json.dumps(str(outside))}}});")
        assert "outside-proof" not in json.dumps(refused), refused
        ran = facade(fleet_token, "exec", f"return await mcp.call({json.dumps(selected.target)}, 'shell_exec', {{cmd: 'printf facade-command-proof'}});")
        assert "facade-command-proof" in json.dumps(ran), ran
        newcomer = worker("newcomer")
        fresh = root / "new-host.txt"
        pending_denial = api(403, fleet_token, "/mcp-relay/call", "POST", {
            "target": newcomer.target, "tool": "file_editor", "arguments": {"action": "create", "path": str(fresh), "content": "fleet-write"},
        })
        assert not pending_denial.get("job_id") and not pending_denial.get("task_id")
        approve(newcomer)
        assert not fresh.exists()
        view(scoped_token, newcomer.target, inside, False)
        view(fleet_token, newcomer.target, outside, True, "outside-proof")
        view(another_token, newcomer.target, outside, True, "outside-proof")
        relay(hub, fleet_token, newcomer.target, "file_editor", {"action": "create", "path": str(fresh), "content": "fleet-write"}, True)
        assert fresh.read_text() == "fleet-write"
        relay(hub, fleet_token, newcomer.target, "shell_exec", {"cmd": "printf fleet-command-proof"}, True, "fleet-command-proof")
        later = facade(fleet_token, "exec", f"return await mcp.call({json.dumps(newcomer.target)}, 'shell_exec', {{cmd: 'printf new-machine-facade-proof'}});")
        assert "new-machine-facade-proof" in json.dumps(later), later

        hub.stop()
        hub.start()
        api(200, delegated_token, "/admin/api/clients")
        delegated_token = refresh(delegated, 200)
        api(200, delegated_token, "/admin/api/clients")
        view(scoped_token, selected.target, inside, True, "facade-proof")
        api(200, delegated_token, "/admin/api/clients/" + connections[default], "DELETE")
        api(401, default_token, "/admin/api/clients")
        api(200, hub.owner, "/admin/api/clients/" + connections[delegated], "DELETE")
        api(401, delegated_token, "/admin/api/clients")
        refresh(delegated, 400)
        version = hub.api("/version")
        print(json.dumps({"version": version, "browser_default_and_owner_controls": True, "forged_consent_and_pkce_denied": True,
                          "file_read_edit_outside_denial": True, "command_on_and_off": True, "pending_and_new_host": True,
                          "delegation_binding_ceiling_reload_revocation": True, "existing_profile_and_role_unchanged_on_reauth": True,
                          "rights_tree_runs_through_the_facade": True}))


def acceptance_report(node, executor, execution_url=None):
    rows = {name: 'not_run' for name in ('first_owner_login', 'reconnect', 'delegation', 'execution')}
    for name, flag in (('first_owner_login', '--first-owner-bootstrap'), ('reconnect', '--owner-reconnect'),
                       ('delegation', '--owner-boundary-red'), ('execution', '--execution-only')):
        try:
            args = [sys.executable, __file__, str(node), str(executor), flag]
            if name == 'execution' and execution_url:
                args += ['--execution-url', execution_url]
            result = subprocess.run(args,
                                    capture_output=True, text=True, timeout=180)
            rows[name] = 'passed' if result.returncode == 0 else 'failed'
            if name == 'execution' and result.returncode and not execution_url:
                match = re.search(r"AssertionError: \('/mcp', (\d{3}), 200\)", result.stderr)
                if match:
                    rows['execution_detail'] = 'HTTP ' + match.group(1)
            if name == 'execution' and execution_url and result.returncode:
                try:
                    detail = json.loads(result.stdout)
                    if detail.get('schema') == 'passed' and detail.get('execution') == 'failed':
                        rows['execution_detail'] = detail['detail']
                        rows['execution_schema'] = 'passed'
                except (ValueError, KeyError):
                    pass
        except (OSError, subprocess.TimeoutExpired):
            rows[name] = 'failed'
    return rows


if __name__ == "__main__":
    node, executor = Path(sys.argv[1]).resolve(), Path(sys.argv[2]).resolve()
    if '--acceptance-report' in sys.argv[3:]:
        fixture = sys.argv[sys.argv.index('--execution-url') + 1] if '--execution-url' in sys.argv else None
        report = acceptance_report(node, executor, fixture)
        print(json.dumps(report))
        sys.exit(0 if all(report[key] == 'passed' for key in ('first_owner_login', 'reconnect', 'delegation', 'execution')) else 1)
    main(node, executor, "--issuance-only" in sys.argv[3:], "--permissions-only" in sys.argv[3:], "--full-delegation-only" in sys.argv[3:])
