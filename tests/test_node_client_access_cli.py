import json
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from types import SimpleNamespace

import pytest

from scripts import gptadmin_node_manage as node


def test_access_cli_real_http_assignment_undo_and_denial(tmp_path, monkeypatch, capsys):
    state = {"one": {"client_id": "one", "role": "client", "profile_id": "old", "binding_revision": 0},
             "sibling": {"client_id": "sibling", "role": "client", "profile_id": "old", "binding_revision": 0}}
    prior = dict(state["one"])
    events = []

    class Handler(BaseHTTPRequestHandler):
        def log_message(self, *args):
            pass

        def handle_request(self):
            if self.headers.get("Authorization") != "Bearer fixture-owner":
                self.send_response(403); self.end_headers(); return
            ident = self.path.rsplit("/", 1)[-1]
            if self.command == "PUT":
                body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
                assert body["confirm"] and body["binding_revision"] == state[ident]["binding_revision"]
                events.append(body)
                state[ident] = {**state[ident], "role": "client" if body.get("undo_of") else "owner",
                                "profile_id": "old" if body.get("undo_of") else body["profile_id"],
                                "binding_revision": state[ident]["binding_revision"] + 1}
                payload = {"ok": True, "outcome": "applied", "client_id": ident, "request_key": body["request_key"],
                           "operation_id": "receipt", "access": state[ident], "previous_access": prior,
                           "current_access": state[ident]}
            else:
                payload = {"ok": True, "access": state[ident], "capabilities": {"atomic_access": True,
                           "allowed_levels": ["owner"], "available_profiles": [{"id": "owner-superuser", "version": 1}]}}
            data = json.dumps(payload).encode()
            self.send_response(200); self.send_header("Content-Length", str(len(data))); self.end_headers(); self.wfile.write(data)

        do_GET = handle_request
        do_PUT = handle_request

    server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
    thread = threading.Thread(target=server.serve_forever, daemon=True); thread.start()
    try:
        cfg = tmp_path / "node"; cfg.mkdir(); (cfg / "gptadmin.env").write_text(
            f"GPTADMIN_HUB_PORT={server.server_port}\nCTL_TOKEN=fixture-owner\n")
        layout = node.Layout(config_root=tmp_path)
        monkeypatch.setattr(node, "require_root", lambda: None)
        args = SimpleNamespace(name="node", connection="one", action="assign", profile="owner-superuser",
                               level="owner", request_key="fixture-assignment", yes=True, operation=None)
        node.cmd_client_access(args, layout, None)
        result = json.loads(capsys.readouterr().out)
        assert result["operation_id"] == "receipt" and state["one"]["role"] == "owner"
        assert state["sibling"]["role"] == "client"
        args.action, args.operation, args.request_key = "undo", "receipt", "fixture-undo"
        node.cmd_client_access(args, layout, None)
        assert state["one"]["profile_id"] == "old" and len(events) == 2
        (cfg / "gptadmin.env").write_text(f"GPTADMIN_HUB_PORT={server.server_port}\nCTL_TOKEN=ordinary\n")
        with pytest.raises(node.PreflightError, match="403"):
            node.cmd_client_access(args, layout, None)
        assert len(events) == 2
    finally:
        server.shutdown(); server.server_close(); thread.join()
