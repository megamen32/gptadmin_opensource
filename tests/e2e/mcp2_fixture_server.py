#!/usr/bin/env python3
"""A deliberately strict MCP 2026-07-28-only server used by mcp2_bridge.py.

It has no legacy handshake at all: `initialize` is refused, every request must
carry the modern metadata, and a feature is offered only to a caller that
declared it on that very request. Every accepted frame is appended to --log so
a test can count what really reached the author's server.
"""
import argparse
import hashlib
import hmac
import http.server
import json
import sys
import threading
import time

VERSION = "2026-07-28"
P = "io.modelcontextprotocol/"
TASKS, UI = P + "tasks", P + "ui"
KEY = b"fixture-state-key"
NOTE, VIEW = "fixture://note", "ui://fixture/panel.html"


class RpcError(Exception):
    def __init__(self, code, message, data=None):
        super().__init__(message)
        self.body = {"code": code, "message": message, **({"data": data} if data else {})}


class State:
    def __init__(self, log):
        self.lock, self.log, self.done, self.tasks = threading.Lock(), log, {}, {}

    def record(self, **row):
        with self.lock, open(self.log, "a", encoding="utf-8") as out:
            out.write(json.dumps(row, ensure_ascii=False) + "\n")

    def did(self, what):
        """Counts one real side effect of the author's tool."""
        with self.lock:
            self.done[what] = self.done.get(what, 0) + 1
        self.record(effect=what)


def tool(name, description, properties=None, required=(), **extra):
    return {"name": name, "description": description, **extra,
            "inputSchema": {"type": "object", "properties": properties or {}, "required": list(required)}}


TOOLS = [
    tool("add", "Add two numbers.", {"a": {"type": "number"}, "b": {"type": "number"}}, ["a", "b"],
         annotations={"readOnlyHint": True}),
    tool("order", "Order an item. Asks the person for a colour first.", {"item": {"type": "string"}}, ["item"]),
    tool("order_twice", "Order an item. Asks two questions one after another.", {"item": {"type": "string"}}, ["item"]),
    tool("link", "Connect an account. Asks the person to open a page.", {}),
    tool("report", "Build a long report. Always runs as a Task.", {"seconds": {"type": "number"}, "fail": {"type": "boolean"}}),
    tool("survey", "A Task that asks the person a question half way.", {}),
    tool("slow", "Report progress, then answer.", {"seconds": {"type": "number"}}),
    tool("search", "Search several hosts and send what each of them found.",
         {"hosts": {"type": "integer"}, "gap": {"type": "number"}, "size": {"type": "integer"}}, annotations={"readOnlyHint": True}),
    tool("panel", "Show a panel.", {}, _meta={"ui": {"resourceUri": VIEW}}),
]
COLOUR = {"type": "object", "required": ["colour"],
          "properties": {"colour": {"type": "string", "enum": ["red", "green"], "description": "Colour of the item"}}}
SIZE = {"type": "object", "required": ["size"], "properties": {"size": {"type": "integer", "minimum": 1, "maximum": 9}}}


def seal(value):
    raw = json.dumps(value, sort_keys=True)
    return raw + "." + hmac.new(KEY, raw.encode(), hashlib.sha256).hexdigest()


def unseal(text):
    raw, _, mac = str(text).rpartition(".")
    if not hmac.compare_digest(mac, hmac.new(KEY, raw.encode(), hashlib.sha256).hexdigest()):
        raise RpcError(-32602, "requestState failed verification")
    return json.loads(raw)


def text(value, **structured):
    out = {"resultType": "complete", "content": [{"type": "text", "text": value}]}
    return {**out, "structuredContent": structured} if structured else out


def form(message, schema):
    return {"method": "elicitation/create", "params": {"mode": "form", "message": message, "requestedSchema": schema}}


def need(caps, *path):
    node = caps
    for key in path:
        if not isinstance(node, dict) or key not in node:
            required = {}
            for part in reversed(path):
                required = {part: required}
            raise RpcError(-32021, "Missing required client capability", {"requiredCapabilities": required})
        node = node[key]


def need_form(caps):
    # An empty elicitation object means form mode.
    if caps.get("elicitation") != {}:
        need(caps, "elicitation", "form")


def ask(requests, state):
    return {"resultType": "input_required", "inputRequests": requests, "requestState": seal(state)}


def order(st, name, args, params, caps):
    need_form(caps)
    answers, state = params.get("inputResponses") or {}, {"tool": name, "args": args, "got": {}}
    if "requestState" in params:
        state = unseal(params["requestState"])
        if state["tool"] != name or state["args"] != args:
            raise RpcError(-32602, "requestState belongs to another call")
    steps = [("colour", "Which colour?", COLOUR)] + ([("size", "Which size?", SIZE)] if name == "order_twice" else [])
    for key, message, schema in steps:
        if key in state["got"]:
            continue
        answer = answers.get(key)
        if not answer or answer.get("action") == "accept" and key not in (answer.get("content") or {}):
            return ask({key: form(message, schema)}, state)
        if answer["action"] != "accept":
            return text("Nothing was ordered: the person chose " + answer["action"], ordered=False)
        state["got"][key] = answer["content"][key]
    st.did(f"{name} {args['item']}")
    return text("Ordered " + " ".join([args["item"], *map(str, state["got"].values())]), ordered=True, **state["got"])


def task_view(st, ident):
    task = st.tasks.get(ident)
    if task is None:
        raise RpcError(-32602, "Unknown task")
    out = {"taskId": ident, "status": "working", "createdAt": task["created"], "lastUpdatedAt": task["created"],
           "ttlMs": 600000, "pollIntervalMs": 250}
    if task.get("cancelled"):
        return {**out, "status": "cancelled"}
    if task["name"] == "survey":
        if "answer" not in task:
            if time.time() - task["start"] < .3:
                return out
            return {**out, "status": "input_required", "inputRequests": {"colour": form("Which colour do you like?", COLOUR)}}
        if not task.get("counted"):
            task["counted"] = True
            st.did("survey")
        answer = task["answer"]
        said = (answer.get("content") or {}).get("colour") if answer.get("action") == "accept" else answer.get("action")
        return {**out, "status": "completed", "result": text("Survey says " + str(said), answer=said)}
    if time.time() - task["start"] < task["seconds"]:
        return {**out, "statusMessage": "Still building"}
    if task["fail"]:
        return {**out, "status": "failed", "error": {"code": -32000, "message": "The disk is full"}}
    if not task.get("counted"):
        task["counted"] = True
        st.did("report")
    return {**out, "status": "completed", "result": text("Report is ready", pages=3)}


def call(st, params, caps, notify, stopped):
    name, args = params.get("name"), params.get("arguments") or {}
    if name == "add":
        return text(str(args["a"] + args["b"]), sum=args["a"] + args["b"])
    if name in ("order", "order_twice"):
        return order(st, name, args, params, caps)
    if name == "link":
        need(caps, "elicitation", "url")
        if "inputResponses" not in params:
            return ask({"page": {"method": "elicitation/create", "params": {
                "mode": "url", "message": "Open this page to connect the account.", "url": "https://example.com/connect"}}},
                {"tool": name})
        return text("Account: " + params["inputResponses"]["page"]["action"])
    if name in ("report", "survey"):
        need(caps, "extensions", TASKS)
        ident = f"fixture-{len(st.tasks) + 1}"
        st.tasks[ident] = {"name": name, "start": time.time(), "seconds": args.get("seconds", 1), "fail": args.get("fail"),
                           "created": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())}
        return {**task_view(st, ident), "resultType": "task"}
    if name == "slow":
        token = params["_meta"].get("progressToken")
        end, step = time.time() + args.get("seconds", 1), 0
        while time.time() < end:
            if stopped():
                st.did("slow-stopped")
                return None
            step += 1
            if token is not None:
                notify("notifications/progress", {"progressToken": token, "progress": step, "message": f"step {step}"})
            time.sleep(.2)
        st.did("slow")
        return text("Slow answer", steps=step)
    if name == "search":
        found, token = [], params["_meta"].get("progressToken")
        for step in range(args.get("hosts", 3)):
            if stopped():
                return None
            found.append(f"host{step}: " + "x" * args.get("size", 3))
            if token is not None:
                notify("notifications/progress", {"progressToken": token, "progress": step + 1, "total": args.get("hosts", 3), "message": found[-1],
                                                  "_meta": {"fixture/partial": {"found": found[-1:]}}})
            time.sleep(args.get("gap", .7))
        return text("Search is done", found=len(found))
    if name == "panel":
        return text("Panel", ready=True)
    raise RpcError(-32602, "Unknown tool: " + str(name))


def handle(st, frame, notify, stopped):
    method, params = frame.get("method"), frame.get("params") or {}
    meta = params.get("_meta") or {}
    caps = meta.get(P + "clientCapabilities")
    st.record(method=method, name=params.get("name") or params.get("uri") or params.get("taskId"),
              version=meta.get(P + "protocolVersion"), caps=caps, retry="inputResponses" in params)
    if meta.get(P + "protocolVersion") != VERSION:
        raise RpcError(-32022, "Unsupported protocol version", {"supported": [VERSION], "requested": meta.get(P + "protocolVersion") or params.get("protocolVersion") or ""})
    if not isinstance(caps, dict):
        raise RpcError(-32602, "clientCapabilities is required")
    cached = {"resultType": "complete", "ttlMs": 0, "cacheScope": "private"}
    if method == "server/discover":
        return {**cached, "supportedVersions": [VERSION], "_meta": {P + "serverInfo": {"name": "fixture", "version": "1"}},
                "capabilities": {"tools": {}, "resources": {}, "prompts": {}, "completions": {}, "extensions": {TASKS: {}, UI: {}}},
                "instructions": "Fixture instructions"}
    if method == "tools/list":
        return {**cached, "tools": TOOLS}
    if method == "tools/call":
        return call(st, params, caps, notify, stopped)
    if method == "resources/list":
        return {**cached, "resources": [{"uri": NOTE, "name": "note", "mimeType": "text/plain"},
                                         {"uri": VIEW, "name": "panel", "mimeType": "text/html;profile=mcp-app"}]}
    if method == "resources/templates/list":
        return {**cached, "resourceTemplates": [{"uriTemplate": "fixture://item/{id}", "name": "item"}]}
    if method == "resources/read":
        body = {NOTE: ("text/plain", "fixture note"), VIEW: ("text/html;profile=mcp-app", "<p>fixture panel</p>")}.get(params.get("uri"))
        if body is None and str(params.get("uri")).startswith("fixture://item/"):
            body = ("text/plain", "item " + params["uri"].rsplit("/", 1)[1])
        if body is None:
            raise RpcError(-32602, "Resource not found")
        return {**cached, "contents": [{"uri": params["uri"], "mimeType": body[0], "text": body[1]}]}
    if method == "prompts/list":
        return {**cached, "prompts": [{"name": "greet", "description": "Greet someone", "arguments": [{"name": "who", "required": True}]}]}
    if method == "prompts/get":
        if params.get("name") != "greet":
            raise RpcError(-32602, "Unknown prompt: " + str(params.get("name")))
        return {"resultType": "complete", "messages": [{"role": "user", "content": {"type": "text", "text": "Say hello to " + params["arguments"]["who"]}}]}
    if method == "completion/complete":
        prefix = params["argument"]["value"]
        return {"resultType": "complete", "completion": {"values": [v for v in ("Ada", "Alan", "Grace") if v.startswith(prefix)]}}
    if method in ("tasks/get", "tasks/update", "tasks/cancel"):
        need(caps, "extensions", TASKS)
        task_view(st, params.get("taskId"))
        task = st.tasks[params["taskId"]]
        if method == "tasks/get":
            return {**task_view(st, params["taskId"]), "resultType": "complete"}
        if method == "tasks/cancel":
            task["cancelled"] = True
        elif "colour" in (params.get("inputResponses") or {}):
            task.setdefault("answer", params["inputResponses"]["colour"])
        return {"resultType": "complete"}
    raise RpcError(-32601, "Method not found")


def answer(st, frame, notify=lambda *_: None, stopped=lambda: False):
    try:
        result = handle(st, frame, notify, stopped)
        return None if result is None else {"jsonrpc": "2.0", "id": frame.get("id"), "result": result}
    except RpcError as error:
        return {"jsonrpc": "2.0", "id": frame.get("id"), "error": error.body}
    except (KeyError, TypeError) as error:
        return {"jsonrpc": "2.0", "id": frame.get("id"), "error": {"code": -32602, "message": f"Invalid params: {error!r}"}}


def serve_stdio(st):
    lock, cancelled = threading.Lock(), set()

    def write(frame):
        with lock:
            sys.stdout.write(json.dumps(frame) + "\n")
            sys.stdout.flush()

    def work(frame):
        out = answer(st, frame, lambda method, params: write({"jsonrpc": "2.0", "method": method, "params": params}),
                     lambda: frame["id"] in cancelled)
        if out is not None:
            write(out)

    for line in sys.stdin:
        frame = json.loads(line)
        if "id" in frame:
            threading.Thread(target=work, args=(frame,), daemon=True).start()
        elif frame.get("method") == "notifications/cancelled":
            st.record(method=frame["method"], name=frame["params"]["requestId"])
            cancelled.add(frame["params"]["requestId"])


def serve_http(st, port):
    class Handler(http.server.BaseHTTPRequestHandler):
        protocol_version = "HTTP/1.1"

        def log_message(self, *_):
            pass

        def reply(self, status, body):
            data = json.dumps(body).encode()
            self.send_response(status)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(data)))
            self.end_headers()
            self.wfile.write(data)

        def do_POST(self):
            frame = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
            params = frame.get("params") or {}
            # Some servers give a caller a few methods and refuse the rest
            # with a bare 403, before they look at the message.
            if self.path.startswith("/narrow/") and frame["method"].split("/")[0] not in ("initialize", "server", "tools", "tasks"):
                self.send_response(403)
                self.send_header("Content-Length", "0")
                self.end_headers()
                return
            named = {"tools/call": "name", "prompts/get": "name", "resources/read": "uri", "tasks/get": "taskId",
                     "tasks/update": "taskId", "tasks/cancel": "taskId"}.get(frame.get("method"))
            version = (params.get("_meta") or {}).get(P + "protocolVersion")
            if version == VERSION and (self.headers.get("MCP-Protocol-Version") != version
                                       or self.headers.get("Mcp-Method") != frame.get("method")
                                       or named and self.headers.get("Mcp-Name") != params.get(named)):
                return self.reply(400, {"jsonrpc": "2.0", "id": frame.get("id"), "error": {"code": -32020, "message": "Header mismatch"}})
            if (params.get("_meta") or {}).get("progressToken") is None:
                out = answer(st, frame)
                code = (out.get("error") or {}).get("code")
                return self.reply({-32022: 400, -32021: 400, -32601: 404}.get(code, 200), out)
            self.send_response(200)
            self.send_header("Content-Type", "text/event-stream")
            self.send_header("Connection", "close")
            self.end_headers()
            gone = []

            def event(body):
                try:
                    self.wfile.write(("data: " + json.dumps(body) + "\n\n").encode())
                    self.wfile.flush()
                except OSError:
                    gone.append(True)

            out = answer(st, frame, lambda method, body: event({"jsonrpc": "2.0", "method": method, "params": body}), lambda: bool(gone))
            if out is not None:
                event(out)
            self.close_connection = True

        def do_GET(self):
            self.reply(405, {})

        do_DELETE = do_GET

    http.server.ThreadingHTTPServer(("127.0.0.1", port), Handler).serve_forever()


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("--log", required=True)
    parser.add_argument("--port", type=int)
    options = parser.parse_args()
    state = State(options.log)
    serve_http(state, options.port) if options.port else serve_stdio(state)
