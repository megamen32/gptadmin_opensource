"""Check the failover fixture sends the reviewed binding revision."""
import ast
import base64
import hashlib
from pathlib import Path
import secrets

import pytest


def test_failover_oauth_fixture_uses_inventory_and_profile_versions():
    source = Path(__file__).parent / "e2e/node/quorum_failover_run.py"
    tree = ast.parse(source.read_text())
    function = next(node for node in tree.body if isinstance(node, ast.FunctionDef) and node.name == "oauth_client")
    calls = []

    def request(index, path, body=None, token=None, **kwargs):
        calls.append((path, body, token, kwargs))
        if path == "/register":
            return 201, {"client_id": "fixture", "client_secret": "disposable"}, {}
        if path.startswith("/admin/api/access-profiles/"):
            return 200, {"version": 7}, {}
        if path == "/admin/api/clients":
            return 200, {"clients": [{"id": "fixture", "binding_revision": 3}]}, {}
        if path.startswith("/admin/api/client-bindings/"):
            return (200 if body.get("confirm") else 428), {}, {}
        raise StopIteration

    namespace = {"request": request, "nodes": [{"env": {"CTL_TOKEN": "fixture"}}],
                 "secrets": secrets, "base64": base64, "hashlib": hashlib, "password": "disposable"}
    exec(compile(ast.Module(body=[function], type_ignores=[]), str(source), "exec"), namespace)
    with pytest.raises(StopIteration):
        namespace["oauth_client"]("http://localhost/callback", "resource", "fixture", bind_profile=True)
    bindings = [call for call in calls if call[0].startswith("/admin/api/client-bindings/")]
    assert bindings[0][1] == {"profile_id": "other-client"}
    assert bindings[1][1] == {"profile_id": "other-client", "profile_version": 7,
                              "binding_revision": 3, "confirm": True}
