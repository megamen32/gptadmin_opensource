import json
import threading
from http.server import BaseHTTPRequestHandler, HTTPServer

from scripts.grepmesh_api_mcp import call_tool


class GrepMeshHandler(BaseHTTPRequestHandler):
    calls = []

    def do_POST(self):
        size = int(self.headers["Content-Length"])
        request = json.loads(self.rfile.read(size))
        self.calls.append((request, self.headers.get("Mcp-Session-Id")))
        if request["method"] == "initialize":
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.send_header("Mcp-Session-Id", "test-session")
            self.end_headers()
            self.wfile.write(json.dumps({
                "jsonrpc": "2.0",
                "id": request["id"],
                "result": {"protocolVersion": "2026-07-28"},
            }).encode())
            return
        if request["method"] == "notifications/initialized":
            self.send_response(202)
            self.end_headers()
            return
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.end_headers()
        payload = {"jsonrpc": "2.0", "id": request["id"], "result": {"content": [{"type": "text", "text": "ok"}]}}
        self.wfile.write(("data: " + json.dumps(payload) + "\n\n").encode())

    def log_message(self, *_args):
        pass


def test_call_tool_initializes_session_and_forwards_tool_call():
    GrepMeshHandler.calls = []
    server = HTTPServer(("127.0.0.1", 0), GrepMeshHandler)
    thread = threading.Thread(target=server.serve_forever)
    thread.start()
    try:
        result = call_tool(
            f"http://127.0.0.1:{server.server_port}/mcp",
            "test-token",
            "search_text",
            {"query": "minimax-m3.1", "limit": 10},
        )
    finally:
        server.shutdown()
        thread.join()
        server.server_close()

    assert result["content"][0]["text"] == "ok"
    assert [call[0]["method"] for call in GrepMeshHandler.calls] == [
        "initialize", "notifications/initialized", "tools/call"
    ]
    assert GrepMeshHandler.calls[2][0]["params"] == {
        "name": "search_text",
        "arguments": {"query": "minimax-m3.1", "limit": 10},
    }
    assert GrepMeshHandler.calls[2][1] == "test-session"


def test_call_tool_accepts_legacy_initialize_without_session_header():
    class LegacyHandler(GrepMeshHandler):
        def do_POST(self):
            size = int(self.headers["Content-Length"])
            request = json.loads(self.rfile.read(size))
            self.calls.append((request, self.headers.get("Mcp-Session-Id")))
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.end_headers()
            if request["method"] == "initialize":
                result = {"protocolVersion": "2024-11-05"}
            else:
                result = {"content": [{"type": "text", "text": "legacy-ok"}]}
            self.wfile.write(json.dumps({"jsonrpc": "2.0", "id": request.get("id"), "result": result}).encode())

    LegacyHandler.calls = []
    server = HTTPServer(("127.0.0.1", 0), LegacyHandler)
    thread = threading.Thread(target=server.serve_forever)
    thread.start()
    try:
        result = call_tool(f"http://127.0.0.1:{server.server_port}/mcp", "", "search", {"query": "m4"})
    finally:
        server.shutdown()
        thread.join()
        server.server_close()

    assert result["content"][0]["text"] == "legacy-ok"
    assert [call[0]["method"] for call in LegacyHandler.calls] == ["initialize", "tools/call"]
