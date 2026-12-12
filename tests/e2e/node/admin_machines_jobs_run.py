#!/usr/bin/env python3
"""Real-process acceptance of canonical machines and durable task UI.

No executor, queue, task result, or browser HTTP response is mocked. Run only
with packaged binaries in a private loopback-only network namespace.
"""
from concurrent.futures import ThreadPoolExecutor
from contextlib import ExitStack
import hashlib
import json
import os
from pathlib import Path
import socket
import sys
import tempfile
import time
from urllib.parse import urlencode, urlsplit

from playwright.sync_api import sync_playwright, expect
from topology_fixture import Hub, secret, wait


def run(hub, worker, root, owner, page):
    def jobs(**filters):
        return hub.api("/admin/api/jobs?" + urlencode(dict(view="compact", **filters)))

    response = owner.request.get(hub.origin + "/admin/api/machines")
    assert response.status == 200 and "application/json" in response.headers.get("content-type",""), ("canonical machines API is absent", response.status, response.headers.get("content-type"))
    machines = response.json()
    assert machines.get("schema") == "gptadmin.machines/v1", "canonical machine schema missing"
    machine_id = machines["target_to_machine"][worker.target]
    machine = next(m for m in machines["machines"] if m["machine_id"] == machine_id)
    assert machine["identity_verified"] and machine["primary_available"]
    assert machine["counts"]["registered"] == 0
    if machine["catalog"]["complete"]:
        assert machine["counts"]["configured"] == 0
    else:
        assert machine["counts"]["configured"] is None and machine["counts"]["enabled"] is None, "unknown legacy catalog was mislabeled as empty"

    issued = hub.api("/admin/api/mcp/issue-token", {"client_id": "Native task acceptance", "role": "owner",
                                                   "ttl_days": 1, "access_mode": "full"})
    client_id, token = issued["client_id"], issued["access_token"]

    def submit(script):
        response = hub.api("/mcp-relay/call", {"target": worker.target, "tool": "shell_exec", "background": True,
                                              "arguments": {"argv": ["python3", "-c", script], "timeout": 90}}, token)
        task_id = response.get("job_id") or response.get("task_id")
        assert task_id, ("accepted task lost identity", response.get("status"))
        return task_id

    def task(task_id):
        rows = jobs(task_id=task_id, limit=1)["tasks"]
        return rows[0] if rows else {}

    pid_file = root / "cancellation-process.pid"
    running = submit("import os,signal;from pathlib import Path;Path(" + repr(str(pid_file)) +
                     ").write_text(str(os.getpid()));signal.pause()")
    wait("actual cancellable process", lambda: pid_file.exists() and task(running).get("status") == "running")
    pid = int(pid_file.read_text())
    running_row = task(running)
    assert running_row["caller"]["client_id"] == client_id
    assert running_row["machine_id"] == machine_id
    assert "completed_at" not in running_row and running_row["cancel"]["supported"]

    writes = []
    def record(request):
        if request.method == "POST" and "/admin/api/" in request.url:
            writes.append((urlsplit(request.url).path, request.post_data_json))
    page.on("request", record)
    page.set_viewport_size({"width": 1280, "height": 900})
    page.goto(hub.origin + "/admin/index.html#jobs?" + urlencode({"task_id": running}))
    expect(page.get_by_role("heading", name="Задачи", exact=True)).to_be_visible()
    expect(page.get_by_role("button", name="Остановить задачу " + running, exact=True)).to_be_enabled()
    cancel_path = "/admin/api/tasks/" + running + "/cancel"
    requested = time.time()
    with page.expect_response(lambda r: urlsplit(r.url).path == cancel_path) as cancellation:
        page.get_by_role("button", name="Остановить задачу " + running, exact=True).click()
    assert cancellation.value.status in (200, 202)
    assert cancellation.value.json()["status"] in ("cancel_requested", "cancelled")
    wait("executor cancellation acknowledgement", lambda: task(running).get("status") == "cancelled")
    stopped = task(running)
    assert stopped["completed_at"] >= requested
    assert len([w for w in writes if w[0] == cancel_path]) == 1
    try:
        os.kill(pid, 0)
    except ProcessLookupError:
        pass
    else:
        raise AssertionError("cancelled task still has a live process")
    status, _ = hub.request(cancel_path, {"confirm": True, "expected_revision": running_row["revision"]})
    assert status == 412, ("stale cancellation revision", status)
    print("Native tasks: original caller, machine identity, one cancellation, executor acknowledgement and dead process", flush=True)

    payload = b"NATIVE-LARGE-OUTPUT-BEGIN\n" + b"x" * (2 * 1024 * 1024 + 19) + b"\nNATIVE-LARGE-OUTPUT-END\n"
    output = submit("import sys;sys.stdout.buffer.write(b'NATIVE-LARGE-OUTPUT-BEGIN\\n'+b'x'*(2*1024*1024+19)+b'\\nNATIVE-LARGE-OUTPUT-END\\n')")
    wait("large output complete", lambda: task(output).get("status") == "completed")
    receipt_before = hub.api("/admin/api/tasks/" + output)
    assert "_spilled" in json.dumps(receipt_before) and "stdout_path" in json.dumps(receipt_before)

    # Real accepted commands put the original output beyond the default page.
    with ThreadPoolExecutor(max_workers=4) as pool:
        recent = list(pool.map(lambda _: submit("pass"), range(52)))
    wait("real history commands complete", lambda: all(task(id).get("status") == "completed" for id in recent))
    first = jobs(machine_id=machine_id, client_id=client_id, bucket="history", limit=2)
    second = jobs(machine_id=machine_id, client_id=client_id, bucket="history", limit=2, cursor=first["next_cursor"])
    assert first["total"] >= 54 and first["coverage"]["history"]["total"] == first["total"]
    assert not {x["task_id"] for x in first["tasks"]} & {x["task_id"] for x in second["tasks"]}
    default = jobs(machine_id=machine_id, client_id=client_id, limit=50)
    assert output not in {x["task_id"] for x in default["tasks"]}
    compact = json.dumps(default)
    assert len(compact.encode()) < 100000 and all(key not in compact for key in ('"stdout"', '"arguments"', '"data_base64"'))

    hub.stop()
    hub.start()
    wait("worker after hub restart", lambda: hub.registered(worker.name, "online"))
    assert hub.api("/admin/api/tasks/" + output) == receipt_before, "original durable output receipt changed on restart"
    assert task(running)["completed_at"] == stopped["completed_at"]
    print("Native history: real commands, keyset paging, independent totals, compact payload and durable original receipts", flush=True)

    page.goto(hub.origin + "/admin/login")
    if page.locator("input[name=password]").count():
        page.locator("input[name=password]").fill(hub.env["ADMIN_PASSWORD"])
        page.locator("button[type=submit]").click()
    wait("restored admin session", lambda: any(c["name"] == "gptadmin_admin_session" for c in owner.cookies()))

    # Same key material and identity directory, new human-readable route.
    old_target = worker.target
    worker.stop()
    worker.name += "-renamed"
    worker.target = "shell:" + worker.name
    worker.env["SHELL_NAME"] = worker.name
    # SHELL_NAME changes only the display hostname once a durable identity
    # exists. An explicit address rename changes its stored name while keeping
    # the physical ID/key; the new address still follows normal enrollment.
    identity_path = worker.path / "shellmcp_identity.json"
    identity = json.loads(identity_path.read_text())
    physical_pin = (identity["server_id"], identity["fingerprint"], identity["public_key"])
    identity["name"] = worker.name
    identity_path.write_text(json.dumps(identity))
    identity_path.chmod(0o600)
    worker.start()
    restored_identity = json.loads(identity_path.read_text())
    assert (restored_identity["server_id"], restored_identity["fingerprint"], restored_identity["public_key"]) == physical_pin
    wait("renamed registration", lambda: hub.registered(worker.name, "online") or hub.registered(worker.name, "awaiting_approval"))
    if hub.registered(worker.name, "awaiting_approval"):
        hub.api("/mcp-relay/call", {"target": "hub", "tool": "approve_pending_server", "arguments": {"server_id": worker.target}})
    wait("renamed worker online", lambda: hub.registered(worker.name, "online"))
    machines = hub.api("/admin/api/machines")
    assert machines["target_to_machine"][worker.target] == machine_id
    renamed = next(m for m in machines["machines"] if m["machine_id"] == machine_id)
    assert {old_target, worker.target} <= {a["target"] for a in renamed["aliases"]}
    assert task(output)["machine_id"] == machine_id and task(output)["target"] == old_target

    page.goto(hub.origin + "/admin/index.html#agents?" + urlencode({"machine_id": machine_id}))
    expect(page.get_by_role("heading", name="Машины и MCP", exact=True)).to_be_visible()
    expect(page.get_by_role("tab", selected=True)).to_contain_text(worker.name)
    assert page.get_by_role("link", name="Все задачи", exact=True).get_attribute("href") == "#jobs?machine_id=" + machine_id
    assert not any(path in ("/admin/api/mcp/discover", "/admin/api/mcp/tools") for path, _ in writes)

    page.goto(hub.origin + "/admin/index.html#jobs?" + urlencode({"task_id": output, "machine_id": machine_id}))
    expect(page.get_by_role("heading", name=output, exact=True)).to_be_visible()
    expect(page.get_by_role("button", name="Показать Raw", exact=True)).to_have_attribute("aria-expanded", "false")
    expect(page.get_by_role("button", name="Открыть полный stdout", exact=True)).to_be_visible()
    output_path = "/admin/api/tasks/" + output + "/output"
    assert not any(path == output_path for path, _ in writes), "output file eagerly read before opening"
    page.get_by_role("button", name="Открыть полный stdout", exact=True).click()
    file_view = page.get_by_role("region", name="Полный вывод stdout", exact=True)
    expect(file_view.locator("pre")).to_contain_text("NATIVE-LARGE-OUTPUT-BEGIN")
    page.get_by_role("button", name="Следующая часть stdout", exact=True).click()
    expect(file_view.get_by_text("Байты 32768–65536 из " + str(len(payload)), exact=True)).to_be_visible()
    with page.expect_download(timeout=90000) as downloaded:
        page.get_by_role("button", name="Скачать полный stdout", exact=True).click()
    downloaded_path = downloaded.value.path()
    assert downloaded_path and hashlib.sha256(Path(downloaded_path).read_bytes()).digest() == hashlib.sha256(payload).digest()
    output_writes = [body for path, body in writes if path == output_path]
    assert sum(body["action"] == "download_begin" for body in output_writes) == 1
    assert all("path" not in body and "target" not in body for body in output_writes)
    print("Native output: old task outside first page, renamed physical machine, bounded chunks and exact SHA-256 download", flush=True)

    page.set_viewport_size({"width": 390, "height": 844})
    assert page.evaluate("document.documentElement.scrollWidth <= window.innerWidth + 1"), "390px task detail overflow"
    page.goto(hub.origin + "/admin/index.html#agents?" + urlencode({"machine_id": machine_id}))
    expect(page.get_by_role("heading", name="Машины и MCP", exact=True)).to_be_visible()
    machine_layout = page.evaluate("""() => ({width:innerWidth,scroll:document.documentElement.scrollWidth,nodes:[...document.querySelectorAll('body *')].map(e=>{const r=e.getBoundingClientRect(),s=getComputedStyle(e);return {tag:e.tagName,cls:e.className,id:e.id,width:r.width,right:r.right,left:r.left,min:s.minWidth,overflow:s.overflowX,display:s.display,text:e.childElementCount===0?e.textContent?.slice(0,100):null}}).filter(x=>x.right>innerWidth+1||x.width>innerWidth).slice(0,35)})""")
    assert machine_layout["scroll"] <= machine_layout["width"] + 1, ("390px machine overflow", machine_layout)
    page.remove_listener("request", record)
    print(json.dumps({"machines_jobs_native": True, "history_commands": len(recent), "output_bytes": len(payload),
                      "machine_rename": True, "mobile_width": 390, "agents_started": 0}), flush=True)


def main(node, executor, scenario=run):
    assert {name for _, name in socket.if_nameindex()} == {"lo"}, "isolated loopback-only network required"
    with tempfile.TemporaryDirectory(prefix="machines-jobs-", dir=node.parent) as tmp, sync_playwright() as pw, ExitStack() as stack:
        root = Path(tmp)
        hub = Hub(stack, root, "jobs-primary", node)
        config = hub.path / "ordered.json"
        config.write_text(json.dumps({"node_id": hub.name}))
        config.chmod(0o600)
        password = secret()
        hub.env.update(GPTADMIN_MESH_MODE="ordered", GPTADMIN_NODE_PEERS="{}", GPTADMIN_ORDERED_CONFIG_FILE=str(config),
                       ADMIN_PASSWORD=password, GPTADMIN_AUTH_MODE="writer",
                       GPTADMIN_PUBLIC_DIR=str(node.parent.parent / "public"), SHELLMCP_INSPECT_ROOTS=str(root))
        hub.start()
        wait("standalone ordered writer", lambda: hub.api("/healthz").get("role") == "writer")
        worker = hub.worker(root, "jobs-worker", executor)
        browser = pw.chromium.launch(executable_path=os.environ.get("QA_CHROMIUM"))
        stack.callback(browser.close)
        owner = browser.new_context(accept_downloads=True)
        page = owner.new_page()
        page.set_default_timeout(15000)
        page.goto(hub.origin + "/admin/login")
        page.locator("input[name=password]").fill(password)
        page.locator("button[type=submit]").click()
        wait("admin session", lambda: any(c["name"] == "gptadmin_admin_session" for c in owner.cookies()))
        scenario(hub, worker, root, owner, page)


if __name__ == "__main__":
    os.umask(0o077)
    assert len(sys.argv) == 3, "usage: admin_machines_jobs_run.py NODE SHELLMCP"
    main(Path(sys.argv[1]).resolve(strict=True), Path(sys.argv[2]).resolve(strict=True))
