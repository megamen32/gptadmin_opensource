#!/usr/bin/env python3
"""A server written only for MCP 2026-07-28, used by clients that are older.

Run: python3 tests/e2e/mcp2_bridge.py /path/to/gptadmin-node
One isolated real Node with two registrations of the strict fixture server,
stdio and HTTP. Neither says which protocol it speaks: that is the point.
"""
import concurrent.futures
import json
import os
import re
import secrets
import signal
import socket
import subprocess
import sys
import tempfile
import time
import urllib.error
import urllib.request
from pathlib import Path

VERSION, P = "2026-07-28", "io.modelcontextprotocol/"
FIXTURE = Path(__file__).resolve().with_name("mcp2_fixture_server.py")
FORMS = {"elicitation": {"form": {}, "url": {}}}
TASKS = {**FORMS, "extensions": {P + "tasks": {}}}
OLD_SERVER = """import json,sys
for line in sys.stdin:
    m=json.loads(line); r=None
    if m["method"]=="initialize": r={"protocolVersion":"2025-06-18","capabilities":{"tools":{}},"serverInfo":{"name":"old","version":"1"}}
    elif m["method"]=="tools/list": r={"tools":[{"name":"hello","inputSchema":{"type":"object"}}]}
    elif m["method"]=="tools/call": r={"content":[{"type":"text","text":"hello from old"}]}
    elif m["method"]!="notifications/initialized" and %r: sys.exit(3)
    if "id" in m and r is not None: print(json.dumps({"jsonrpc":"2.0","id":m["id"],"result":r}),flush=True)
"""


def free_port():
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


class Lab:
    def __init__(self, binary, root):
        self.root, self.token, self.procs, self.opener = root, secrets.token_urlsafe(32), [], urllib.request.build_opener(urllib.request.ProxyHandler({}))
        port, child = free_port(), free_port()
        self.origin = f"http://127.0.0.1:{port}"
        self.start([sys.executable, FIXTURE, "--log", root / "http.log", "--port", str(child)])
        agents = [{"ref": "stdio", "transport": "stdio", "command": sys.executable, "args": [str(FIXTURE), "--log", str(root / "stdio.log")]},
                  {"ref": "http", "transport": "streamable-http", "url": f"http://127.0.0.1:{child}/mcp"}]
        for name, exits in (("silent", False), ("exits", True)):
            (root / f"{name}.py").write_text(OLD_SERVER % exits)
            agents.append({"ref": name, "transport": "stdio", "command": sys.executable, "args": [str(root / f"{name}.py")]})
        agents.append({"ref": "narrow", "transport": "streamable-http", "url": f"http://127.0.0.1:{child}/narrow/mcp"})
        agents.append({"ref": "gone", "transport": "streamable-http", "url": f"http://127.0.0.1:{free_port()}/mcp"})
        (root / "agents.json").write_text(json.dumps(agents))
        base = str(root)
        self.env = {"PATH": os.environ["PATH"], "HOME": base, "TMPDIR": base, "GPTADMIN_ROOT": base, "GPTADMIN_CONFIG_DIR": base,
                    "GPTADMIN_ENV_FILE": base + "/absent", "GPTADMIN_HUB_HOST": "127.0.0.1", "GPTADMIN_HUB_PORT": str(port),
                    "PUBLIC_ORIGIN": self.origin, "CTL_TOKEN": self.token, "SHELL_TOKEN": self.token, "OAUTH_CLIENT_SECRET": secrets.token_urlsafe(32),
                    "SHELL_HOST": "127.0.0.1", "SHELL_PORT": str(port), "SHELL_NAME": "lab", "SHELL_IDENTITY_DIR": base, "SHELL_SPOOL_DIR": base + "/spool",
                    "SHELL_DEFAULT_HOME": base, "SHELL_DEFAULT_CWD": base, "SHELLMCP_MCP_CONFIG": base + "/agents.json", "SHELLMCP_MODE": "webhook",
                    "SHELLMCP_SELF_REPAIR_DISABLE": "1", "GPTADMIN_INSTRUCTION_CONTEXT_REQUIRED": "0", "SHELLMCP_CHILD_TASK_WAIT_S": "2", "GPTADMIN_ACTION_SYNC_WAIT_MS": "10000",
                    "GPTADMIN_NODE_PUBLIC_URL": self.origin}
        self.binary = binary
        self.boot()

    def start(self, command, **options):
        process = subprocess.Popen([str(part) for part in command], stderr=subprocess.STDOUT, stdout=open(self.root / "process.log", "a"), **options)
        self.procs.append(process)
        return process

    def boot(self):
        self.node, end = self.start([self.binary], env=self.env), time.monotonic() + 25
        while True:
            try:
                return self.rpc("/mcp", "initialize", {"protocolVersion": "2025-11-25", "capabilities": {}, "clientInfo": {"name": "t", "version": "1"}})
            except (urllib.error.URLError, ConnectionError):
                assert time.monotonic() < end and self.node.poll() is None, (self.root / "process.log").read_text()[-2000:]
                time.sleep(.1)

    def close(self):
        for process in reversed(self.procs):
            process.terminate()
        for process in self.procs:
            process.wait(15)

    def rpc(self, path, method, params=None, caps=None):
        """caps None is an older client; a dict is what a 2026-07-28 client declares."""
        params, headers = dict(params or {}), {"Content-Type": "application/json", "Accept": "application/json, text/event-stream", "Authorization": "Bearer " + self.token}
        if caps is not None:
            params["_meta"] = {P + "protocolVersion": VERSION, P + "clientInfo": {"name": "t", "version": "1"}, P + "clientCapabilities": caps}
            headers.update({"MCP-Protocol-Version": VERSION, "Mcp-Method": method})
            if named := params.get("name") or params.get("uri") or params.get("taskId"):
                headers["Mcp-Name"] = named
        request = urllib.request.Request(self.origin + path, json.dumps({"jsonrpc": "2.0", "id": 1, "method": method, "params": params}).encode(), headers)
        try:
            response = self.opener.open(request, timeout=40)
        except urllib.error.HTTPError as error:
            response = error
        with response:
            return json.loads(response.read())

    def script(self, code, tool="exec"):
        """What a model gets from exec, the way every old client works."""
        out = self.rpc("/mcp", "tools/call", {"name": tool, "arguments": {"code": code}})["result"]["structuredContent"]
        return out.get("result", out)

    def child(self, ref, tool, args=None):
        return self.script(f"return await mcp.call('mcp:shell:lab:{ref}', {json.dumps(tool)}, {json.dumps(args or {})})")

    def direct(self, ref, method, params=None, caps=None):
        return self.rpc(f"/server/shell-lab-{ref}/mcp", method, params, caps)

    def effects(self, ref, what):
        rows = [json.loads(line) for line in (self.root / f"{ref}.log").read_text().splitlines()]
        return sum(row.get("effect") == what for row in rows)

    def seen(self, ref, method):
        return sum(json.loads(line).get("method") == method for line in (self.root / f"{ref}.log").read_text().splitlines())


def follow(waiting, **answers):
    """Does literally what the answer says: next_call with the example filled in."""
    code = waiting["next_call"]["arguments"]["code"]
    for value in answers.values():
        code = re.sub(r'"<[^>]*>"', json.dumps(value), code, count=1)
    assert waiting["next_call"]["name"] == "exec"
    return code


def plain_tools(lab, ref):
    assert lab.child(ref, "add", {"a": 2, "b": 3}) == {"sum": 5}
    assert {t["name"] for t in lab.direct(ref, "tools/list")["result"]["tools"]} >= {"add", "order", "report"}
    assert lab.direct(ref, "tools/call", {"name": "add", "arguments": {"a": 2, "b": 3}})["result"]["structuredContent"] == {"sum": 5}


def question_in_script(lab, ref):
    asked = lab.child(ref, "order", {"item": "cup"})
    assert asked["status"] == "input_required" and asked["questions"][0]["message"] == "Which colour?", asked
    assert lab.effects(ref, "order cup") == 0
    refused = lab.script(follow(asked, colour="blue"))
    assert refused["status"] == "input_required" and "red, green" in refused["message"], refused
    code = follow(asked, colour="red")
    assert lab.script(code) == {"colour": "red", "ordered": True}
    assert lab.script(code) == {"colour": "red", "ordered": True}, "a repeated answer must read the first outcome"
    assert lab.effects(ref, "order cup") == 1, "the tool ran twice"


def two_questions(lab, ref):
    first = lab.child(ref, "order_twice", {"item": "mug"})
    code = follow(first, colour="green")
    second = lab.script(code)
    assert second["questions"][0]["key"] == "size", second
    assert lab.script(code)["next_call"] == second["next_call"], "a repeated answer must not answer the next question"
    assert lab.script(follow(second, size=4)) == {"colour": "green", "ordered": True, "size": 4}
    assert lab.effects(ref, "order_twice mug") == 1


def refusal(lab, ref):
    asked = lab.child(ref, "order", {"item": "vase"})
    code = re.sub(r'"answers":\{[^}]*\}', '"decline":true', asked["next_call"]["arguments"]["code"])
    assert lab.script(code) == {"ordered": False}
    assert lab.effects(ref, "order vase") == 0


def long_task(lab, ref):
    assert lab.child(ref, "report", {"seconds": 1}) == {"pages": 3}
    before, end = lab.effects(ref, "report"), time.monotonic() + 20
    waiting = lab.child(ref, "report", {"seconds": 4})
    assert waiting["status"] == "working", waiting
    while waiting.get("status") == "working":
        assert time.monotonic() < end, waiting
        waiting = lab.script(follow(waiting))
    assert waiting == {"pages": 3} and lab.effects(ref, "report") == before + 1, waiting


def script_task(lab, ref):
    """mcp.tasks.start in a script: its Task lasts as long as the tool's own work."""
    def start(tool, args, target=f"mcp:shell:lab:{ref}", name=None):
        return lab.script(f"return (await mcp.tasks.start({json.dumps(target)}, {json.dumps(name or tool)}, {json.dumps(args)})).taskId")

    def wait(task, ms):
        return lab.script(f"return await mcp.tasks.wait('{task}', {{timeout_ms:{ms}}})")
    before = lab.effects(ref, "report")
    for call in (["report", {"seconds": 6}], ["report", {"ref": ref, "name": "report", "arguments": {"seconds": 6}}, "control:lab", "mcp_call"]):
        task = start(*call)
        state = wait(task, 3500)  # longer than the node itself waits for the work
        assert state["status"] == "working", state
        early = lab.script(f"return await mcp.tasks.result('{task}')")
        assert "task_not_completed" in json.dumps(early), early
        state = lab.script(state["next_call"]["arguments"]["code"], state["next_call"]["name"])
        assert state["status"] == "completed" and state["result"] == {"pages": 3}, state
        assert lab.script(f"return await mcp.tasks.result('{task}')") == {"pages": 3}
    assert lab.effects(ref, "report") == before + 2, "the tool ran twice"

    task = start("survey", {})
    asked = wait(task, 10000)
    assert asked["status"] == "input_required" and asked["result"]["questions"], asked
    refused = lab.script(f"return await mcp.tasks.update('{task}', {{colour: 'red'}})")
    assert "next_call" in json.dumps(refused), refused
    assert lab.script(follow(asked["result"], colour="red")) == {"answer": "red"}
    assert wait(task, 10000)["result"] == {"answer": "red"}

    task, stopped = start("report", {"seconds": 60}), lab.seen(ref, "tasks/cancel")
    assert wait(task, 3500)["status"] == "working"
    lab.script(f"return await mcp.tasks.cancel('{task}')")
    assert lab.seen(ref, "tasks/cancel") == stopped + 1, "the server's work was not stopped"
    ended = wait(task, 10000)
    assert ended["ok"] is False and "asked to stop" in ended["error"], ended

    ended = wait(start("report", {"seconds": 4, "fail": True}), 20000)
    assert ended["status"] == "failed" and "The disk is full" in ended["error"]["message"], ended


def task_that_asks(lab, ref):
    asked = lab.child(ref, "survey")
    assert asked["status"] == "input_required", asked
    assert lab.script(follow(asked, colour="red")) == {"answer": "red"}


def old_client_on_direct_endpoint(lab, ref):
    asked = lab.direct(ref, "tools/call", {"name": "order", "arguments": {"item": "jug"}})["result"]
    text = asked["content"][0]["text"]
    assert "Which colour?" in text and asked.get("resultType", "complete") == "complete", asked
    arguments = json.loads(next(line for line in text.splitlines() if line.startswith("{")))
    arguments["bezhands_continue"]["answers"]["colour"] = "green"
    done = lab.direct(ref, "tools/call", {"name": "order", "arguments": arguments})["result"]
    assert done["structuredContent"] == {"colour": "green", "ordered": True}, done
    failed = lab.direct(ref, "tools/call", {"name": "missing", "arguments": {}})["result"]
    assert failed["isError"] is True and "Unknown tool: missing" in failed["content"][0]["text"], failed


def native_question(lab, ref):
    asked = lab.direct(ref, "tools/call", {"name": "order", "arguments": {"item": "pot"}}, FORMS)["result"]
    assert asked["resultType"] == "input_required" and asked["inputRequests"]["colour"]["method"] == "elicitation/create", asked
    retry = {"name": "order", "arguments": {"item": "pot"}, "requestState": asked["requestState"],
             "inputResponses": {"colour": {"action": "accept", "content": {"colour": "red"}}}}
    assert lab.direct(ref, "tools/call", retry, FORMS)["result"]["structuredContent"]["ordered"] is True
    assert lab.effects(ref, "order pot") == 1


def native_task(lab, ref):
    def run(tool, args):
        task, answered, end = lab.direct(ref, "tools/call", {"name": tool, "arguments": args}, TASKS)["result"], set(), time.monotonic() + 25
        assert task["resultType"] == "task", task
        while True:
            assert time.monotonic() < end, task
            time.sleep(.3)
            state = lab.direct(ref, "tasks/get", {"taskId": task["taskId"]}, TASKS)["result"]
            if state["status"] == "input_required" and (new := set(state["inputRequests"]) - answered):
                answered |= new
                replies = {key: {"action": "accept", "content": {"size": 2} if key.endswith("size") else {"colour": "green"}} for key in new}
                assert "error" not in lab.direct(ref, "tasks/update", {"taskId": task["taskId"], "inputResponses": replies}, TASKS)
            if state["status"] in ("completed", "failed", "cancelled"):
                return state["result"]["structuredContent"]
    assert run("order_twice", {"item": "pan"}) == {"colour": "green", "ordered": True, "size": 2}
    assert run("survey", {}) == {"answer": "green"}
    assert run("report", {"seconds": 3}) == {"pages": 3}


def cancelled_task(lab, ref):
    before = lab.seen(ref, "tasks/cancel")
    for pause in (.5, 3.5):  # while the call still waits, and after it was let go
        task = lab.direct(ref, "tools/call", {"name": "report", "arguments": {"seconds": 60}}, TASKS)["result"]["taskId"]
        time.sleep(pause)
        lab.direct(ref, "tasks/get", {"taskId": task}, TASKS)
        assert "error" not in lab.direct(ref, "tasks/cancel", {"taskId": task}, TASKS)
        end = time.monotonic() + 5
        while lab.seen(ref, "tasks/cancel") == before:
            assert time.monotonic() < end, f"the server's work was not stopped after {pause}s"
            time.sleep(.1)
        before = lab.seen(ref, "tasks/cancel")


def resources_and_prompts(lab, ref):
    templates = lab.direct(ref, "resources/templates/list")["result"]["resourceTemplates"]
    assert templates[0]["uriTemplate"] == "fixture://item/{id}"
    assert lab.direct(ref, "resources/read", {"uri": "fixture://item/7"})["result"]["contents"][0]["text"] == "item 7"
    assert "fixture panel" in lab.direct(ref, "resources/read", {"uri": "ui://fixture/panel.html"})["result"]["contents"][0]["text"]
    assert [p["name"] for p in lab.direct(ref, "prompts/list")["result"]["prompts"]] == ["greet"]
    prompt = {"name": "greet", "arguments": {"who": "Ada"}}
    assert "Ada" in lab.direct(ref, "prompts/get", prompt)["result"]["messages"][0]["content"]["text"]
    assert "Unknown prompt" in lab.direct(ref, "prompts/get", {"name": "zz"})["error"]["message"]
    complete = {"ref": {"type": "ref/prompt", "name": "greet"}, "argument": {"name": "who", "value": "A"}}
    assert lab.direct(ref, "completion/complete", complete)["result"]["completion"]["values"] == ["Ada", "Alan"]
    listed = lab.script(f"return await mcp.call('control:lab','mcp_request',{{ref:'{ref}',method:'prompts/get',params:{json.dumps(prompt)}}})")
    assert "Say hello to Ada" in json.dumps(listed), listed


def old_servers(lab, _ref):
    for ref in ("silent", "exits"):
        assert "hello from old" in json.dumps(lab.child(ref, "hello")), ref
        assert lab.direct(ref, "prompts/list")["result"]["prompts"] == []


def broken_server(lab, _ref):
    for method in ("prompts/list", "resources/templates/list"):
        answer = lab.direct("gone", method)
        assert "error" in answer, f"{method} of a stopped server looks empty: {answer}"


def refused_lists(lab, _ref):
    # A client asks for these lists on connecting. A server that keeps them
    # from this caller has nothing to offer it, and its tools still work.
    for method, field in (("prompts/list", "prompts"), ("resources/templates/list", "resourceTemplates")):
        answer = lab.direct("narrow", method)
        assert answer.get("result", {}).get(field) == [], f"{method}: {answer}"
    assert lab.direct("narrow", "resources/list")["error"]["code"] == -32601
    refused = lab.direct("narrow", "prompts/get", {"name": "greet"})
    assert "403" in refused["error"]["message"], f"a refused prompt must say why: {refused}"
    assert "error" not in lab.direct("narrow", "tools/list")


def foreign_question(lab, ref):
    asked = lab.child(ref, "order", {"item": "bowl"})
    code = follow(asked, colour="red")
    other = json.dumps(lab.script(code.replace('"order"', '"order_twice"')))
    assert "no waiting call" in other and lab.effects(ref, "order bowl") == 0, other
    assert "no waiting call" in json.dumps(lab.script(re.sub(r"q_[0-9a-f]{32}", "q_" + "0" * 32, code)))


def survives_restart(lab, ref):
    asked = lab.child(ref, "order", {"item": "bell"})
    lab.node.terminate()
    lab.node.wait(20)
    lab.boot()
    assert lab.script(follow(asked, colour="green")) == {"colour": "green", "ordered": True}
    assert lab.effects(ref, "order bell") == 1


def silent_server(lab, _):
    """A wait keeps to its own limit when the server does not even answer how the work goes."""
    task = lab.script("return (await mcp.tasks.start('mcp:shell:lab:http', 'report', {seconds: 60})).taskId")
    assert lab.script(f"return await mcp.tasks.wait('{task}', {{timeout_ms:3500}})")["status"] == "working"
    server = lab.procs[0]
    server.send_signal(signal.SIGSTOP)
    try:
        asked = time.monotonic()
        state = lab.script(f"return await mcp.tasks.wait('{task}', {{timeout_ms:500}})")
        assert state["status"] == "working" and time.monotonic() - asked < 5, (time.monotonic() - asked, state)
    finally:
        server.send_signal(signal.SIGCONT)
    lab.script(f"return await mcp.tasks.cancel('{task}')")


def another_node(lab, ref):
    """The Hub of a second node: neither the server nor the record of its Task is there."""
    home, origin = lab.root / f"other-{ref}", f"http://127.0.0.1:{free_port()}"
    home.mkdir()
    (home / "agents.json").write_text("[]")
    (home / "registry_state.json").write_bytes((lab.root / "registry_state.json").read_bytes())  # knows the first node's servers
    owner = json.loads((lab.root / "shellmcp_identity.json").read_text())["server_id"]
    other = Lab.__new__(Lab)
    other.__dict__.update(lab.__dict__, origin=origin, env={
        **{key: value.replace(str(lab.root), str(home)) for key, value in lab.env.items()}, "SHELL_NAME": "other",
        "GPTADMIN_HUB_PORT": origin.rsplit(":", 1)[1], "SHELL_PORT": origin.rsplit(":", 1)[1], "GPTADMIN_NODE_PUBLIC_URL": origin,
        "GPTADMIN_NODE_PEERS": json.dumps({"shell:lab": {"node_id": owner, "url": lab.origin}})})
    other.boot()
    assert other.child(ref, "add", {"a": 2, "b": 3}) == {"sum": 5}
    for check in (refusal, long_task, script_task):
        check(other, ref)
    if ref == "http":
        silent_server(other, ref)


CHECKS = [plain_tools, question_in_script, two_questions, refusal, long_task, script_task, task_that_asks, old_client_on_direct_endpoint,
          native_question, native_task, cancelled_task, resources_and_prompts, foreign_question]


def main(binary):
    failed = []
    with tempfile.TemporaryDirectory(prefix="mcp2-", ignore_cleanup_errors=True) as root:
        lab = Lab(binary, Path(root))

        def one(check, ref):
            try:
                check(lab, ref)
                print("ok  ", check.__name__, ref, flush=True)
            except Exception as error:  # noqa: BLE001 - every check reports
                failed.append(check.__name__)
                print("FAIL", check.__name__, ref, type(error).__name__, str(error)[:600], flush=True)
        try:
            with concurrent.futures.ThreadPoolExecutor(2) as pool:
                list(pool.map(lambda ref: [one(check, ref) for check in CHECKS], ("stdio", "http")))
            one(old_servers, "")
            one(broken_server, "")
            one(silent_server, "")
            one(refused_lists, "")
            for ref in ("stdio", "http"):
                one(survives_restart, ref)
            for ref in ("stdio", "http"):
                one(another_node, ref)
        finally:
            lab.close()
    print(f"{len(failed)} failed")
    return bool(failed)


if __name__ == "__main__":
    sys.exit(main(sys.argv[1]))
