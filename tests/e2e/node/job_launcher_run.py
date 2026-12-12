"""Loopback-only: verify actual OAuth submissions and archived browser attribution."""
import base64
import hashlib
import json
import os
from pathlib import Path
import sys
from urllib.parse import parse_qs, urlsplit

from admin_machines_jobs_run import main, expect, secret, wait


def run(hub, worker, root, owner, page):
    api = owner.request
    callback = "https://chatgpt.com/connector_platform_oauth_redirect"
    for profile in ("qa-alpha", "qa-beta"):
        hub.api("/admin/api/instruction-sets/" + profile, dict(content="QA instructions for " + profile),
                method="PUT", headers={"If-Match": "*"})
        hub.api("/admin/api/access-profiles/" + profile, dict(id=profile, name="Launch " + profile,
                instruction_set_id=profile, access_mode="full", approval_mode="unrestricted", allowed_targets=["*"], allowed_tools=["*"]),
                method="PUT", headers={"If-Match": "*"})

    def connect(profile):
        registered = api.post(hub.origin + "/register", data=dict(client_name="Same QA app", redirect_uris=[callback]))
        assert registered.status == 201, registered.status
        cid = registered.json()["client_id"]
        hub.api("/admin/api/client-bindings/" + cid, dict(profile_id=profile, profile_version=1,
                binding_revision=0, confirm=True), method="PUT")
        verifier = secret()
        challenge = base64.urlsafe_b64encode(hashlib.sha256(verifier.encode()).digest()).decode().rstrip("=")
        auth = api.post(hub.origin + "/authorize", max_redirects=0, form=dict(client_id=cid, redirect_uri=callback,
            response_type="code", scope="gptadmin.read gptadmin.exec", password=hub.env["ADMIN_PASSWORD"],
            resource=hub.origin, state=secret(), code_challenge=challenge, code_challenge_method="S256"))
        assert auth.status == 302, ("authorize", auth.status)
        code = parse_qs(urlsplit(auth.headers["location"]).query)["code"][0]
        grant = api.post(hub.origin + "/token", form=dict(client_id=cid, grant_type="authorization_code",
            redirect_uri=callback, resource=hub.origin, code=code, code_verifier=verifier))
        assert grant.status == 200, ("token", grant.status)
        return cid, grant.json()["access_token"]

    previous = None
    for profile in ("qa-alpha", "qa-alpha", "qa-beta"):
        cid, token = connect(profile)
        instructions = hub.api("/mcp", dict(jsonrpc="2.0", id=1, method="resources/read",
            params=dict(uri="gptadmin://startup-instructions")), token)["result"]["contents"][0]["text"]
        assert instructions.startswith("QA instructions for " + profile + "\n")
        marker = root / (cid + ".pid")
        gate = root / (cid + ".gate")
        os.mkfifo(gate)
        script = f"import os;open({str(marker)!r},'w').write(str(os.getpid()))"
        script += f";open({str(gate)!r}).read()"
        response = hub.api("/mcp-relay/call", dict(target=worker.target, tool="shell_exec", background=True,
            arguments=dict(argv=["python3", "-c", script], timeout=15)), token)
        job = response["job_id"]
        def row():
            return hub.api("/admin/api/jobs?view=compact&task_id=" + job)["tasks"][0]
        with gate.open('w'):
            page.goto(hub.origin + "/admin/index.html#jobs?target=" + worker.target + "&pid=" + marker.read_text())
            page.get_by_role("button", name="Открыть задачу " + job).click()
            expect(page.get_by_text("PID " + marker.read_text(), exact=False)).to_be_visible()
            expect(page.get_by_text(worker.target, exact=True).first).to_be_visible()
            expect(page.get_by_text("OAuth · chatgpt.com · " + cid, exact=True)).to_be_visible()
            expect(page.get_by_text("Launch " + profile + " · v1", exact=True)).to_be_visible()
            assert row()["status"] == "running"
            print("PASS blocked running PID, host, connection and profile before release", flush=True)
        wait("real process completion", lambda: row()["status"] in ("completed", "failed"))
        item = row()
        assert item["status"] == "completed" and marker.exists(), item["status"]
        caller = item["caller"]
        assert caller["connection_id"] == cid and caller["profile_id"] == profile
        assert caller["pid"] == int(marker.read_text()) and caller["process_started_at_ms"] > 0
        assert caller["native_session_status"] == "not_supplied"
        assert script not in json.dumps(item) and token not in json.dumps(item)
        assert hub.api("/admin/api/tasks/" + job)["launcher"]["connection_id"] == cid
        assert hub.request("/admin/api/jobs?view=compact", token=token)[0] in (401,403)
        if previous:
            assert previous[0] != cid
            assert hub.request("/admin/api/tasks/" + previous[1], token=token)[0] in (401,403,404)
        previous = cid, job
        page.goto(hub.origin + "/admin/index.html#jobs?task_id=" + job)
        page.get_by_role("button", name="Открыть задачу " + job).click()
        expect(page.get_by_text("PID " + marker.read_text(), exact=False)).to_be_visible()
        expect(page.get_by_text("OAuth · chatgpt.com · " + cid, exact=True)).to_be_visible()
        print("PASS authenticated launch, profile, child PID, receipt, browser and scoped denial:", profile, flush=True)

    revision = hub.api("/admin/api/client-access/" + cid)["access"]["binding_revision"]
    hub.api("/admin/api/clients/" + cid, dict(binding_revision=revision, request_key=secret(), confirm=True), method="DELETE")
    hub.api("/admin/api/access-profiles/" + profile, dict(id=profile, name="Renamed QA", instruction_set_id=profile, access_mode="full",
            approval_mode="unrestricted", allowed_targets=["*"], allowed_tools=["*"]), method="PUT", headers={"If-Match": '"1"'})
    assert row()["caller"] == caller
    page.reload()
    page.get_by_role("button", name="Открыть задачу " + job).click()
    expect(page.get_by_text("OAuth · chatgpt.com · " + cid, exact=True)).to_be_visible()
    expect(page.get_by_text("Launch qa-beta · v1", exact=True)).to_be_visible()
    events = hub.api("/admin/api/audit?name=shell_result&limit=20")["events"]
    event = next(e["fields"] for e in events if e["fields"].get("job_id") == job)
    assert event["connection_id"] == cid and event["pid"] == caller["pid"] and event["profile_name"] == "Launch qa-beta"
    print("PASS audit and archived browser view after OAuth revocation and profile rename", flush=True)


if __name__ == "__main__":
    os.umask(0o077)
    main(Path(sys.argv[1]).resolve(strict=True), Path(sys.argv[2]).resolve(strict=True), run)
