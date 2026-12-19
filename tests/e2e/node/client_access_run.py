#!/usr/bin/env python3
"""Exercise the shipped admin UI and atomic access API against real local processes.

Run with packaged binaries in a private network namespace. The only simulated
failure is a dropped browser response after the real server commits a request.
No service, credential store, OAuth decision, or executor response is mocked.
"""
import base64
from contextlib import ExitStack
import hashlib
import json
import os
import socket
from pathlib import Path
import tempfile
import time
import sys
from urllib.parse import parse_qs, urlencode, urlsplit

from playwright.sync_api import sync_playwright, expect
from oauth_onboarding_run import relay
from topology_fixture import Hub, secret, wait


def main(node, executor, *, include_jobs=True):
    assert {name for _, name in socket.if_nameindex()} == {"lo"}, "isolated loopback-only network required"
    with tempfile.TemporaryDirectory(prefix="client-access-", dir=node.parent) as tmp, sync_playwright() as pw, ExitStack() as stack:
        root = Path(tmp)
        hub = Hub(stack, root, "access-primary", node)
        ordered_config = hub.path / "ordered.json"
        ordered_config.write_text(json.dumps({"node_id": hub.name}))
        ordered_config.chmod(0o600)
        hub.env.update(GPTADMIN_MESH_MODE="ordered", GPTADMIN_NODE_PEERS="{}",
                       GPTADMIN_ORDERED_CONFIG_FILE=str(ordered_config))
        password = secret()
        hub.env.update(ADMIN_PASSWORD=password, GPTADMIN_AUTH_MODE="writer",
                       GPTADMIN_PUBLIC_DIR=str(node.parent.parent / "public"), SHELLMCP_INSPECT_ROOTS=str(root))
        callback = hub.origin + "/connect/callback"
        legacy = "native-legacy-access"
        (hub.path / "oauth_clients_state.json").write_text(json.dumps({"clients": {
            legacy: {"role": "client", "redirect_uris": [callback], "created_at": int(time.time())}}}))
        hub.start()
        wait("standalone ordered writer", lambda: hub.api("/healthz").get("role") == "writer")
        worker = hub.worker(root, "access-worker", executor)
        private = root / "reviewed"
        private.mkdir()
        inside, outside = private / "proof.txt", root / "outside.txt"
        inside.write_text("native-inside-proof\n")
        outside.write_text("native-outside-proof\n")
        browser = pw.chromium.launch(executable_path=os.environ.get('CHROME_BIN') or None)
        stack.callback(browser.close)
        owner, guest = browser.new_context(), browser.new_context()
        page = owner.new_page()
        page.set_default_timeout(12000)

        def login():
            page.goto(hub.origin + "/admin/login")
            if page.locator("input[name=password]").count():
                page.locator("input[name=password]").fill(password)
                page.locator("button[type=submit]").click()
            assert any(c["name"] == "gptadmin_admin_session" for c in owner.cookies())

        def profile(id, body):
            hub.api("/admin/api/access-profiles/" + id, body, method="PUT", headers={"If-Match": "*"})
            return next(p for p in hub.api("/admin/api/access-profiles")["profiles"] if p["id"] == id)

        common = {"instruction_set_id": "default", "access_mode": "full", "approval_mode": "bounded_autonomous",
                  "allowed_targets": ["*"], "allowed_tools": ["*"]}
        profile("owner-superuser", dict(common, name="Owner"))
        source = profile("native-source", dict(common, name="Native source", allowed_targets=[worker.target],
            allowed_tools=["file_editor"], root_tools=[], read_roots=[str(root)], write_roots=[],
            denied_tools=[worker.target + "/shell_exec"],
            tool_rules=[{"target": worker.target, "tool": "file_editor", "read_only": True}]))
        issued = hub.api("/admin/api/mcp/issue-token", {"client_id": "Native atomic connection", "role": "client",
                                                     "ttl_days": 1, "access_mode": "full"})
        cid, token = issued["token_id"], issued["access_token"]
        access_path = "/admin/api/client-access/" + cid

        def current(id=cid):
            return hub.api("/admin/api/client-access/" + id)["access"]

        def update(id, body, method="PUT", status=200):
            path = "/admin/api/clients/" + id if method == "DELETE" else "/admin/api/client-access/" + id
            actual, result = hub.request(path, body, method=method)
            assert actual == status, (path, actual, status, result.get("error"), result.get("detail"))
            return result

        baseline = update(cid, {"level": "custom", "profile_id": source["id"], "profile_version": source["version"],
                                "binding_revision": current()["binding_revision"], "request_key": "native-initial",
                                "confirm": True})
        login()
        writes = []
        page.on("request", lambda r: writes.append((r.method, urlsplit(r.url).path, r.post_data_json))
                if r.method in ("PUT", "DELETE") and "/admin/api/" in r.url else None)

        def open_connection(id):
            page.goto(hub.origin + "/admin/index.html#clients?client=" + id)
            expect(page.get_by_role("heading", name="Подключения", exact=True)).to_be_visible()
            expect(page.locator(".v2-selected-client code")).to_have_text(id)

        def expect_atomic(action, method="PUT", id=cid, status=200):
            path = "/admin/api/clients/" + id if method == "DELETE" else "/admin/api/client-access/" + id
            with page.expect_response(lambda r: urlsplit(r.url).path == path and r.request.method == method) as saved:
                action()
            response = saved.value
            assert response.status == status, (path, response.status, status)
            return response.json()

        open_connection(cid)
        before_count = len(writes)
        granted = expect_atomic(lambda: page.locator('input[type=radio][value=owner]').click())
        expect(page.locator('input[type=radio][value=owner]')).to_be_checked()
        assert len(writes) == before_count + 1 and current()["role"] == "owner"
        assert granted["access"]["binding_revision"] == baseline["access"]["binding_revision"] + 1
        assert hub.request(access_path, token=token)[0] == 200, "existing credential did not acquire saved owner role"
        reverted = expect_atomic(lambda: page.get_by_role("button", name="Отменить", exact=True).click())
        assert reverted["access"]["role"] == "client" and current()["profile_id"] == source["id"]
        assert hub.request(access_path, token=token)[0] == 403, "undo did not restore existing credential authority"
        print("Native UI: single role/profile commit and conditional undo", flush=True)

        # Commit really reaches the native Node. Lose only its browser response
        # and the first recovery reads; the next page must retain the same key.
        dropped = {}
        def lose_response(route):
            request = route.request
            if request.method == "PUT":
                response = route.fetch()
                assert response.status == 200
                dropped["receipt"] = response.json()
                dropped["request"] = request.post_data_json
                route.abort("failed")
            elif "request_key=" in request.url:
                route.abort("failed")
            else:
                route.continue_()
        pattern = "**/admin/api/client-access/" + cid + "*"
        page.route(pattern, lose_response)
        before_count = len(writes)
        page.locator('input[type=radio][value=owner]').click()
        expect(page.get_by_role("button", name="Проверить результат", exact=True)).to_be_visible()
        assert len(writes) == before_count + 1 and "receipt" in dropped
        page.reload()
        expect(page.get_by_role("button", name="Проверить результат", exact=True)).to_be_visible()
        pending = page.evaluate("(id) => localStorage.getItem('gptadmin.pending-access.' + encodeURIComponent(id))", cid)
        assert dropped["request"]["request_key"] in pending
        page.unroute(pattern, lose_response)
        page.get_by_role("button", name="Проверить результат", exact=True).click()
        expect(page.get_by_text("Результат операции восстановлен", exact=True)).to_be_visible()
        assert len(writes) == before_count + 1, "readback replayed a mutation"
        recovered = hub.api(access_path + "?" + urlencode({"request_key": dropped["request"]["request_key"]}))
        assert recovered["operation_id"] == dropped["receipt"]["operation_id"]
        assert current()["binding_revision"] == dropped["receipt"]["access"]["binding_revision"]
        print("Native UI: lost response and page reload recover the original operation without a second write", flush=True)

        # An independently committed legacy update must prevent undo, and the
        # old API must preserve the newer durable receipt extension.
        hub.api("/admin/api/client-roles/" + cid, {"role": "client"}, method="PUT")
        external_revision = current()["binding_revision"]
        expect_atomic(lambda: page.get_by_role("button", name="Отменить", exact=True).click(), status=412)
        expect(page.get_by_role("button", name="Обновить состояние", exact=True)).to_be_visible()
        assert current()["binding_revision"] == external_revision
        assert hub.api(access_path + "?" + urlencode({"request_key": dropped["request"]["request_key"]}))["operation_id"] == recovered["operation_id"]

        update(cid, {"level": "custom", "profile_id": source["id"], "profile_version": source["version"],
                     "binding_revision": current()["binding_revision"], "request_key": "native-restore-source", "confirm": True})
        open_connection(cid)
        profiles_before = len(hub.api("/admin/api/access-profiles")["profiles"])
        page.get_by_role("button", name="Изменить", exact=True).click()
        page.get_by_role("textbox", name="Папки для чтения", exact=True).fill(str(private))
        scoped = expect_atomic(lambda: page.get_by_role("button", name="Применить", exact=True).click())
        assert len(hub.api("/admin/api/access-profiles")["profiles"]) == profiles_before + 1
        copied = scoped["profile"]
        assert copied["id"] != source["id"] and copied["read_roots"] == [str(private)] and copied["write_roots"] == []
        for field in ("root_tools", "tool_rules", "target_identities", "denied_tools"):
            assert copied.get(field) == source.get(field), ("scoped copy changed opaque policy", field)
        submitted = next(body for method, path, body in reversed(writes) if method == "PUT" and path == access_path)
        repeated = update(cid, submitted)
        assert repeated["replayed"] and repeated["operation_id"] == scoped["operation_id"]
        assert len(hub.api("/admin/api/access-profiles")["profiles"]) == profiles_before + 1
        relay(hub, token, worker.target, "file_editor", {"action": "view", "path": str(inside)}, True, "native-inside-proof")
        relay(hub, token, worker.target, "file_editor", {"action": "view", "path": str(outside)}, False)
        relay(hub, token, worker.target, "file_editor", {"action": "delete", "path": str(inside)}, False)
        assert inside.read_text() == "native-inside-proof\n"
        print("Native scope: one copy, preserved identity and tool policy, executor allows inside read and refuses outside read/write", flush=True)

        # OAuth credentials are issued by the real PKCE flow and browser owner
        # consent. A legacy registration is a pre-existing store fixture only.
        def oauth(id=None, full_owner=False, alias=None, reconnect=False):
            if id is None:
                registered = guest.request.post(hub.origin + "/register", data={"redirect_uris": [callback]})
                assert registered.status == 201
                id = registered.json()["client_id"]
            verifier = secret() + secret()
            challenge = base64.urlsafe_b64encode(hashlib.sha256(verifier.encode()).digest()).decode().rstrip("=")
            query = {"client_id": id, "redirect_uri": callback, "response_type": "code", "resource": hub.origin,
                     "state": secret(), "scope": "gptadmin.read gptadmin.exec offline_access",
                     "code_challenge": challenge, "code_challenge_method": "S256"}
            if id == legacy:
                response = guest.request.post(hub.origin + "/oauth/authorize", form=dict(query, password=password), max_redirects=0)
                assert response.status == 302, ("legacy authorize", response.status)
                location = response.headers["location"]
            else:
                page.goto(hub.origin + "/oauth/authorize?" + urlencode(query))
                if reconnect:
                    page.get_by_text("Выберите существующее подключение", exact=True).click()
                    page.get_by_role("link", name=alias, exact=True).click()
                    expect(page.locator('[name=reconnect_choice][value=keep]')).to_be_checked()
                elif alias is not None:
                    page.locator('[name=connection_alias]').fill(alias)
                if full_owner:
                    page.locator('[name=first_choice][value=profile]').check()
                    page.locator('[name=existing_profile]').select_option('owner-full')
                    page.locator('[name=existing_fleet_ack]').check()
                elif not reconnect:
                    page.locator('[name=first_choice][value=custom]').check()
                page.get_by_role("button", name="Подтвердить и подключить", exact=True).click()
                page.wait_for_url(callback + "?*")
                location = page.url
            response = guest.request.post(hub.origin + "/oauth/token", form={
                "grant_type": "authorization_code", "client_id": id, "redirect_uri": callback,
                "code": parse_qs(urlsplit(location).query)["code"][0], "code_verifier": verifier, "resource": hub.origin})
            assert response.status == 200, ("token exchange", response.status, response.json().get("error"), response.json().get("error_description"))
            return id, response.json()

        def mcp(token, name, arguments):
            call = {"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": {"name": name, "arguments": arguments}}
            status, value = hub.request("/mcp", call, token)
            assert status == 200 and "result" in value, (name, status, value)
            result = value["result"]
            if result.get("isError") and result.get("structuredContent", {}).get("error", {}).get("code") == "instructions_required":
                arguments["context"] = result["structuredContent"]["context"]
                status, value = hub.request("/mcp", call, token)
                assert status == 200 and "result" in value, (name, status, value)
                result = value["result"]
            return result

        def identity(token):
            result = mcp(token, "exec", {"code": "return await mcp.call('hub','access_clients',{action:'whoami'});"})
            return result.get("structuredContent", {}).get("result", {})

        def owner_tools(token):
            result = mcp(token, "schema", {"target": "hub", "detail": "full"})
            assert not result.get("isError"), result
            tools = result.get("structuredContent", {}).get("response", {}).get("tools", [])
            assert tools, result
            return {tool["name"]: tool for tool in tools}

        def validate_owner_tools(token, tools):
            for name, tool in tools.items():
                if name in ("ro", "exec"):
                    result = mcp(token, name, {"code": {}})
                    error = result.get("structuredContent", {}).get("error", {})
                    assert error.get("code") == "invalid_arguments", (name, result)
                    continue
                schema = tool.get("inputSchema", {})
                properties = schema.get("properties", {})
                field = next(iter(properties), "__invalid_argument")
                invalid = {field: [] if properties.get(field, {}).get("type") == "object" else {"__invalid": True}}
                code = ("try { await mcp.call('hub', " + json.dumps(name) + ", " + json.dumps(invalid) + "); "
                        "return {error:'accepted'}; } catch (e) { return {error:e.code || String(e)}; }")
                result = mcp(token, "exec", {"code": code})
                value = result.get("structuredContent", {}).get("result", {})
                assert value.get("error") == "invalid_arguments", (name, value, result)

        reference = owner_tools(hub.owner)
        _, consent_tokens = oauth(full_owner=True)
        assert identity(consent_tokens["access_token"]).get("admin") is True
        assert owner_tools(consent_tokens["access_token"]).keys() == reference.keys()
        validate_owner_tools(consent_tokens["access_token"], reference)
        print("First consent: owner identity, complete owner schema and per-tool validation passed", flush=True)
        def binding_id(tokens):
            claims = json.loads(base64.urlsafe_b64decode(tokens["access_token"].split(".")[1] + "=="))
            return claims["oauth_binding_id"]

        registration, first_tokens = oauth(alias="Рабочее подключение")
        first = binding_id(first_tokens)
        second, second_tokens = oauth(alias="Личное подключение")
        _, legacy_tokens = oauth(legacy)

        def initialize(tokens, expected):
            status, value = hub.request("/mcp", {"jsonrpc": "2.0", "id": 1, "method": "initialize",
                "params": {"protocolVersion": "2025-03-26", "capabilities": {}, "clientInfo": {"name": "native-access-qa", "version": "1"}}},
                tokens["access_token"])
            assert status == expected, ("initialize", status, expected)
            if expected == 200:
                assert "result" in value

        for tokens in (first_tokens, second_tokens, legacy_tokens):
            initialize(tokens, 200)
        page_rows = hub.api("/admin/api/clients?view=connections")["clients"]
        assert all(row["token_kind"] != "oauth_refresh" for row in page_rows)
        assert sum(row["id"] == first for row in page_rows) == 1
        used = next(row for row in page_rows if row["id"] == cid)
        assert used["last_seen_at"] is not None
        raw_rows = json.dumps(page_rows)
        assert all(tokens["access_token"] not in raw_rows and tokens["refresh_token"] not in raw_rows
                   for tokens in (first_tokens, second_tokens, legacy_tokens))
        unused = hub.api("/admin/api/mcp/issue-token", {"client_id": "Unused native connection", "role": "client", "ttl_days": 1})
        unused_row = next(row for row in hub.api("/admin/api/clients?view=connections")["clients"] if row["id"] == unused["token_id"])
        assert unused_row["last_seen_at"] is None, "issuance was mislabeled as last contact"

        moved = "Переименовано в браузере"
        open_connection(first)
        expect(page.get_by_role("heading", name="Рабочее подключение", exact=True)).to_be_visible()
        before = current(first)
        sibling_id = binding_id(second_tokens)
        other_before = current(sibling_id)
        assert before["alias"] == "Рабочее подключение" and other_before["alias"] == "Личное подключение"
        attempted = dict(alias="Чужая правка", expected_alias=before["alias"], confirm=True,
                         binding_revision=before["binding_revision"], request_key=secret())
        denied, _ = hub.request("/admin/api/client-access/" + first, attempted, method="PUT",
                                token=second_tokens["access_token"])
        assert denied in (401, 403), denied
        page.get_by_role("button", name="Переименовать", exact=True).click()
        page.get_by_role("textbox", name="Название подключения", exact=True).fill(moved)
        expect_atomic(lambda: page.get_by_role("button", name="Сохранить имя", exact=True).click(), "PUT", first)
        page.reload()
        expect(page.get_by_role("heading", name=moved, exact=True)).to_be_visible()
        assert current(first) == dict(before, alias=moved)
        assert current(sibling_id) == other_before
        initialize(first_tokens, 200)
        _, first_tokens = oauth(registration, alias=moved, reconnect=True)
        assert binding_id(first_tokens) == first
        print("Native alias: create, owner-only WebUI rename, reload and same-identity OAuth reconnect passed", flush=True)

        first_page = hub.api("/admin/api/clients?view=connections&limit=2")
        cursor = first_page["next_cursor"]
        next_page = hub.api("/admin/api/clients?" + urlencode({"view": "connections", "limit": 2, "cursor": cursor}))
        assert next_page["snapshot"] == first_page["snapshot"]
        assert not {r["id"] for r in next_page["clients"]} & {r["id"] for r in first_page["clients"]}
        open_connection(first)
        modern = hub.api("/admin/api/client-access/" + first)
        assert modern["access"]["profile_id"]
        granted = update(first, {"level": "owner", "profile_id": "owner-superuser", "profile_version": 1,
                                "binding_revision": modern["access"]["binding_revision"],
                                "request_key": "native-modern-owner-granted", "confirm": True})
        assert granted["access"]["role"] == "owner"
        assert current(first)["binding_revision"] == modern["access"]["binding_revision"] + 1
        assert identity(first_tokens["access_token"]).get("admin") is True, "existing OAuth token did not acquire owner access"
        assert owner_tools(first_tokens["access_token"]).keys() == reference.keys()
        validate_owner_tools(first_tokens["access_token"], reference)
        print("Admin raise: pre-existing token has owner identity, complete owner schema and per-tool validation", flush=True)
        page.reload()
        expect(page.locator('input[type=radio][value=owner]')).to_be_checked()
        assert "owner" in hub.api("/admin/api/client-access/" + first)["capabilities"]["allowed_levels"]

        second_binding = json.loads(base64.urlsafe_b64decode(second_tokens["access_token"].split(".")[1] + "=="))["oauth_binding_id"]
        open_connection(second_binding)
        expect(page.locator('input[type=radio][value=owner]')).to_be_enabled()
        ui_grant = expect_atomic(lambda: page.locator('input[type=radio][value=owner]').click(), id=second_binding)
        assert ui_grant["access"]["role"] == "owner"
        assert identity(second_tokens["access_token"]).get("admin") is True
        update(second_binding, {"level": "custom", "profile_id": source["id"], "profile_version": source["version"],
                                "binding_revision": current(second_binding)["binding_revision"], "request_key": "native-modern-restrict", "confirm": True})
        initialize(second_tokens, 200)
        assert hub.request("/admin/api/clients", token=second_tokens["access_token"])[0] == 403
        open_connection(first)

        parent, parent_tokens = oauth()
        parent_binding = json.loads(base64.urlsafe_b64decode(parent_tokens["access_token"].split(".")[1] + "=="))["oauth_binding_id"]
        parent_before = current(parent)
        child_before = current(parent_binding)
        update(parent, {"level": "owner", "profile_id": "owner-superuser", "profile_version": 1,
                        "binding_revision": parent_before["binding_revision"], "request_key": "native-registration-owner", "confirm": True})
        assert current(parent_binding)["binding_revision"] == child_before["binding_revision"] + 1
        assert identity(parent_tokens["access_token"]).get("admin") is True
        open_connection(first)
        with page.expect_response(lambda r: "view=credentials" in r.url) as history:
            page.get_by_role("button", name="История credentials", exact=False).click()
        assert history.value.status == 200 and history.value.json()["total"] >= 1
        expect(page.get_by_text("История доступна только для просмотра.", exact=False)).to_be_visible()
        page.get_by_role("button", name="Отключить подключение", exact=True).click()
        revoked = expect_atomic(lambda: page.get_by_role("button", name="Подтвердить отключение", exact=True).click(), "DELETE", first)
        assert revoked["access"]["state"] == "revoked"
        initialize(first_tokens, 401)
        initialize(second_tokens, 200)
        refresh = guest.request.post(hub.origin + "/oauth/token", form={"grant_type": "refresh_token", "client_id": registration,
                                      "refresh_token": first_tokens["refresh_token"], "resource": hub.origin})
        assert refresh.status == 400 and refresh.json()["error"] == "invalid_grant"
        assert all(row["id"] != first for row in hub.api("/admin/api/clients?view=connections")["clients"])
        assert hub.request("/admin/api/clients?" + urlencode({"view": "connections", "limit": 2, "cursor": cursor}))[0] == 409
        assert hub.request("/admin/api/clients/" + legacy, method="DELETE")[0] == 200
        initialize(legacy_tokens, 401)
        refresh = guest.request.post(hub.origin + "/oauth/token", form={"grant_type": "refresh_token", "client_id": legacy,
                                      "refresh_token": legacy_tokens["refresh_token"], "resource": hub.origin})
        assert refresh.status == 400 and refresh.json()["error"] == "invalid_grant"
        initialize(second_tokens, 200)
        print("Native OAuth: modern and legacy revocation rejects access/refresh, other connection survives, history is separate and paged", flush=True)

        # Other authority writes and restart must not discard the access receipt.
        operation = scoped["operation_id"]
        hub.stop()
        hub.start()
        restored = hub.api(access_path + "?" + urlencode({"request_key": submitted["request_key"]}))
        assert restored["operation_id"] == operation and current()["profile_id"] == copied["id"]
        initialize(first_tokens, 401)
        initialize(second_tokens, 200)
        surviving = guest.request.post(hub.origin + "/oauth/token", form={
            "grant_type": "refresh_token", "client_id": second, "resource": hub.origin,
            "refresh_token": second_tokens["refresh_token"]})
        assert surviving.status == 200 and binding_id(surviving.json()) == sibling_id
        initialize(surviving.json(), 200)
        assert current(sibling_id)["alias"] == "Личное подключение"
        print("Native post-restart isolation: unaffected registration rotated refresh and initialized MCP", flush=True)
        login()
        open_connection(cid)
        page.set_viewport_size({"width": 390, "height": 844})
        expect(page.get_by_role("heading", name="Подключения", exact=True)).to_be_visible()
        assert page.evaluate("document.documentElement.scrollWidth <= window.innerWidth + 1"), "390px horizontal overflow"
        if include_jobs:
            from admin_machines_jobs_run import run as run_machines_jobs
            run_machines_jobs(hub, worker, root, owner, page)
        version = hub.api("/version")
        print(json.dumps({"ok": True, "build_version": version.get("build_version"), "git_commit": version.get("git_commit"),
                          "receipt_survives_restart": True, "mobile_width": 390, "agents_started": 0}), flush=True)


if __name__ == "__main__":
    os.umask(0o077)
    args = sys.argv[1:]
    include_jobs = args[-1:] != ["--oauth-access-only"]
    if not include_jobs:
        args.pop()
    assert len(args) == 2, "usage: client_access_run.py NODE SHELLMCP [--oauth-access-only]"
    main(Path(args[0]).resolve(strict=True), Path(args[1]).resolve(strict=True), include_jobs=include_jobs)
