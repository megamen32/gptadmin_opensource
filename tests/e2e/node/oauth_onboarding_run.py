#!/usr/bin/env python3
"""Real loopback candidate: browser consent, OAuth, and approved executors."""
import base64
from concurrent.futures import ThreadPoolExecutor
from contextlib import ExitStack
import hashlib
import json
from pathlib import Path
import tempfile
import sys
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


def main(node, executor, issuance_only=False):
    with tempfile.TemporaryDirectory(prefix="oauth-qa-", dir=node.parent) as tmp, sync_playwright() as pw, ExitStack() as stack:
        root = Path(tmp)
        hub = Hub(stack, root, "primary", node)
        password = secret()
        hub.env.update(ADMIN_PASSWORD=password, SHELLMCP_INSPECT_ROOTS=str(root))
        hub.start()
        browser = pw.chromium.launch()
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

        selected = worker("selected")
        approve(selected)
        private = root / "selected-folder"
        private.mkdir()
        inside = private / "proof.txt"
        outside = root / "outside.txt"
        inside.write_text("inside-proof\n")
        outside.write_text("outside-proof\n")

        def register():
            result = expect(guest.request.post(hub.origin + "/register", data={"redirect_uris": [callback], "role": "owner", "manage_connections": True}), 201)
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
            return verifier, query

        refresh_tokens = {}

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
            return tokens["access_token"]

        def refresh(client, status):
            form = {"grant_type": "refresh_token", "client_id": client, "refresh_token": refresh_tokens[client], "resource": hub.origin}
            tokens = expect(guest.request.post(hub.origin + "/oauth/token", form=form), status).json()
            if status == 200:
                refresh_tokens[client] = tokens["refresh_token"]
                return tokens["access_token"]

        def customize():
            page.get_by_text("Что может это подключение", exact=True).click()
            page.locator("#customize").check()

        def hidden_form(query):
            return dict(query, consent=page.locator('[name=consent]').get_attribute("value"),
                        onboarding_token=page.locator('[name=onboarding_token]').get_attribute("value"))

        def api(status, token, path, method="GET", body=None):
            actual, result = hub.request(path, body, token, method)
            assert actual == status, (path, actual, status)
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
            page.locator("#manage").check()
            assert "выдавать новые подключения только для чтения" not in page.locator("#access-effect").inner_text()
            page.locator("#delegated-profile").select_option(label="Exact folder read")
            assert "выдавать новые подключения только для чтения в рамках этой редакции" in page.locator("#access-effect").inner_text()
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
        assert "Может запускать команды и изменять разрешённые файлы. Не может управлять доступом." in page.locator("body").inner_text()
        assert "Действуют правила сервера и машин." in page.locator("body").inner_text()
        forged = dict(hidden_form(query), customize_access="on", manage_connections="on", file_access="none")
        expect(owner.request.post(hub.origin + "/oauth/authorize", form=forged, headers={"Origin": "https://foreign.invalid"}), 403)
        expect(guest.request.post(hub.origin + "/oauth/authorize", form=dict(forged, password=password), headers={"Origin": hub.origin}), 403)
        normal = guest.new_page()
        expect(normal.goto(page.url), 200)
        assert normal.locator('[name=manage_connections]').count() == 0
        login_page = browser.new_context().new_page()
        expect(login_page.goto(page.url), 200)
        assert login_page.get_by_role("heading", name="Вход в GPTAdmin", exact=True).is_visible()
        login_page.locator('input[name=password]').fill(password)
        with login_page.expect_response(lambda response: response.url == hub.origin + "/oauth/authorize" and response.request.method == "POST") as signed_in:
            login_page.get_by_role("button", name="Продолжить", exact=True).click()
        assert signed_in.value.status == 303
        assert urlsplit(login_page.url).path == "/oauth/authorize"
        assert login_page.get_by_text("Что может это подключение", exact=True).is_visible()
        assert login_page.get_by_role("button", name="Подтвердить и подключить", exact=True).is_visible()
        login_page.context.close()
        normal.close()
        default_token = submit(default, verifier)
        api(403, default_token, "/admin/api/clients")
        expect(owner.request.post(hub.origin + "/oauth/authorize", form=forged, headers={"Origin": hub.origin}), 403)
        start(default)
        assert page.locator('[name=reconnect_choice][value=keep]').is_checked()
        assert page.locator("#reconnect-custom").is_hidden()

        legacy = register()
        verifier, _ = start(legacy)
        submit(legacy, verifier)
        profile("legacy-profile", {"name": "Legacy admin profile", "access_mode": "full", "allowed_targets": ["hub"], "allowed_tools": ["access_clients"]})
        bind_owner(legacy, "legacy-profile")
        api(200, hub.owner, "/admin/api/client-roles/" + legacy, "PUT", {"role": "admin"})
        verifier, _ = start(legacy)
        assert "Где действует: Legacy admin profile" in page.locator("#access-effect").inner_text()
        assert page.locator('[name=reconnect_choice][value=keep]').is_checked()
        assert page.locator("#reconnect-custom").is_hidden()
        legacy_token = submit(legacy, verifier, reconnect=True)
        api(200, legacy_token, "/admin/api/clients")

        scoped = register()
        verifier, query = start(scoped)
        customize()
        page.locator("#file-access").select_option("edit")
        assert page.get_by_text("Доступ к файлам", exact=True).is_visible()
        assert page.get_by_text("На каких машинах", exact=True).is_visible()
        assert page.locator("#selected-machines").is_checked() and page.locator("#fleet").is_disabled()
        assert page.locator("#future-machines-warning").is_hidden()
        page.get_by_label("Shell: selected", exact=True).check()
        page.locator(".machine-folders textarea:visible").fill(str(private))
        assert "Только в выбранных папках" in page.locator("#access-effect").inner_text()
        invalid = dict(hidden_form(query), customize_access="on", file_access="edit", file_scope="folders", folders=str(private))
        expect(owner.request.post(hub.origin + "/oauth/authorize", form=dict(invalid, machine_scope="fleet"), headers={"Origin": hub.origin}), 403)
        expect(owner.request.post(hub.origin + "/oauth/authorize", form=dict(invalid, machine_scope="selected", run_commands="on"), headers={"Origin": hub.origin}), 403)
        scoped_token = submit(scoped, verifier)

        profile("delegable", {"name": "Selected-machine folder read", "access_mode": "readonly",
                              "allowed_targets": [selected.target], "allowed_tools": ["file_editor"], "read_roots": [str(private)]})

        delegated = register()
        verifier, query = start(delegated)
        customize()
        page.locator("#manage").check()
        page.locator("#file-access").select_option("read")
        page.locator("#file-scope").select_option("all")
        page.get_by_label("Shell: selected", exact=True).check()
        page.locator("#delegated-profile").select_option(label="Selected-machine folder read")
        assert "Может видеть и отзывать другие обычные подключения" in page.locator("#access-effect").inner_text()
        posted = dict(hidden_form(query), customize_access="on", manage_connections="on", file_access="none")
        expect(owner.request.post(hub.origin + "/oauth/authorize", form=dict(posted, client_id=legacy), headers={"Origin": hub.origin}), 403)
        pending = expect(owner.request.post(hub.origin + "/oauth/authorize", form=posted, headers={"Origin": hub.origin}, max_redirects=0), 302)
        exchange(delegated, "bad", pending.headers["location"], 400)
        delegated_token = submit(delegated, verifier)
        listing = api(200, delegated_token, "/admin/api/clients")["clients"]
        assert default in [item["id"] for item in listing] and delegated not in [item["id"] for item in listing]
        assert legacy not in [item["id"] for item in listing]
        arguments = {"code": "return await mcp.call('hub', 'access_clients', {action: 'list'});"}
        call = {"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": {"name": "exec", "arguments": arguments}}
        mcp = api(200, delegated_token, "/mcp", "POST", call)["result"]
        if mcp.get("isError"):
            details = mcp["structuredContent"]
            assert details.get("executed") is False and details["error"]["code"] == "instructions_required"
            arguments["context"] = details["context"]
            mcp = api(200, delegated_token, "/mcp", "POST", call)["result"]
        assert not mcp.get("isError") and default in json.dumps(mcp), mcp.get("structuredContent", {}).get("error")
        api(403, delegated_token, "/admin/api/clients/" + delegated, "DELETE")
        api(403, delegated_token, "/admin/api/client-roles/" + default, "PUT", {"role": "owner"})
        api(403, delegated_token, "/admin/api/client-bindings/" + default, "PUT", {"profile_id": "anything"})
        api(403, delegated_token, "/admin/api/client-bindings/" + legacy, "PUT", {"profile_id": "delegable"})
        api(403, delegated_token, "/admin/api/client-bindings/" + default, "PUT", {"profile_id": "delegable"})
        bind_owner(default, "delegable")
        api(403, delegated_token, "/admin/api/settings")
        api(403, delegated_token, "/admin/api/mcp/issue-token", "POST", {})

        fleet = register()
        verifier, query = start(fleet)
        customize()
        page.locator("#file-access").select_option("edit")
        page.locator("#file-scope").select_option("all")
        page.locator("#fleet").check()
        page.locator("#run-commands").check()
        assert page.locator("#future-machines-warning").is_visible()
        assert "включая новые" in page.locator("#access-effect").inner_text()
        unconfirmed = dict(hidden_form(query), customize_access="on", file_access="edit", file_scope="all", machine_scope="fleet")
        expect(owner.request.post(hub.origin + "/oauth/authorize", form=unconfirmed, headers={"Origin": hub.origin}), 403)
        page.locator("#future-machines-ack").check()
        fleet_token = submit(fleet, verifier)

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
        relay(hub, fleet_token, newcomer.target, "file_editor", {"action": "create", "path": str(fresh), "content": "fleet-write"}, True)
        assert fresh.read_text() == "fleet-write"
        relay(hub, fleet_token, newcomer.target, "shell_exec", {"cmd": "printf fleet-command-proof"}, True, "fleet-command-proof")

        hub.stop()
        hub.start()
        api(200, delegated_token, "/admin/api/clients")
        delegated_token = refresh(delegated, 200)
        api(200, delegated_token, "/admin/api/clients")
        view(scoped_token, selected.target, inside, True, "edited-proof")
        api(200, delegated_token, "/admin/api/clients/" + default, "DELETE")
        api(401, default_token, "/admin/api/clients")
        api(200, hub.owner, "/admin/api/clients/" + delegated, "DELETE")
        api(401, delegated_token, "/admin/api/clients")
        refresh(delegated, 400)
        version = hub.api("/version")
        print(json.dumps({"version": version, "browser_default_and_owner_controls": True, "forged_consent_and_pkce_denied": True,
                          "file_read_edit_outside_denial": True, "command_on_and_off": True, "pending_and_new_host": True,
                          "delegation_binding_ceiling_reload_revocation": True, "existing_profile_and_role_unchanged_on_reauth": True}))


if __name__ == "__main__":
    main(Path(sys.argv[1]).resolve(), Path(sys.argv[2]).resolve(), "--issuance-only" in sys.argv[3:])
