"""Join the real guarded sender to a loopback pinned wire verifier, never execution."""
import base64
import importlib.util
import json
from pathlib import Path
import subprocess
import sys
import unittest

import rfc8785


HERE = Path(__file__).resolve().parent
REPO = HERE.parents[3]
SPEC = importlib.util.spec_from_file_location("bootstrap_tests", REPO / "tests/test_external_bootstrap_client.py")
bootstrap = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(bootstrap)


def encode(value):
    return base64.b64encode(value).decode("ascii")


def strict_b64(value):
    raw = base64.b64decode(value, validate=True)
    if encode(raw) != value:
        raise ValueError("noncanonical base64")
    return raw


class JoinedPrivateSenderTest(unittest.TestCase):
    def test_exact_native_v1_signed_public_fixture(self):
        fixture = json.loads((HERE / "public-native-v1.json").read_bytes())
        expected_id = fixture["request_id"]
        original = strict_b64(fixture["original_b64"])
        expected_executor = fixture["endpoint"]
        expected_subject = bytes.fromhex(fixture["pinned_subject_hex"])
        expected_args = {"argv": ["printf", "%s", "v06 <& café\n🌍"]}
        verified = []

        def accept(handler, message):
            # Synthetic sender principal is independently selected by fixture
            # authorization, not by MCP metadata or the decoded envelope.
            if handler.path != expected_executor or handler.headers.get("Authorization") != "Bearer fixture-token":
                return 401, {}, {}
            params = message.get("params", {})
            meta = params.get("_meta", {}).get("com.gptadmin/sealedLocalOriginalV1")
            if message["method"] != "tools/call" or params.get("name") != "shell_exec" or params.get("arguments") != {} or not isinstance(meta, dict):
                return 400, {}, {}
            if set(meta) != {"request_id", "original_b64"} or meta["request_id"] != expected_id:
                return 400, {}, {}
            got = strict_b64(meta["original_b64"])
            if got != original:
                return 400, {}, {}
            check = {
                "Mode": "verify_outer", "Body": encode(got),
                "Principal": "qa-principal", "Pinned": encode(expected_subject),
            }
            p = subprocess.run([sys.argv[1]], input=(json.dumps(check)+"\n").encode(),
                               check=True, capture_output=True, timeout=5)
            result = json.loads(p.stdout)
            if result.get("valid") is not True:
                return 403, {}, {}
            verified.append(result["result"])
            return bootstrap.reply(message, {"resultType": "complete", "verifiedFixture": True})

        with bootstrap.server(accept) as (url, requests):
            cfg = bootstrap.config(url)
            cfg["mcp_url"] = url + expected_executor
            result = bootstrap.client.Client(cfg)._call_sealed_local_original(expected_id, original)

        self.assertEqual(len(requests), 1)
        self.assertEqual(result, {"resultType": "complete", "verifiedFixture": True})
        self.assertEqual(verified, [{"argv": expected_args["argv"],
                                    "canonical_args": encode(rfc8785.dumps(expected_args))}])

    def test_explicit_resubmission_keeps_signed_request_after_credential_refresh(self):
        fixture = json.loads((HERE / "public-native-v1.json").read_bytes())
        operation = fixture["request_id"]
        original = strict_b64(fixture["original_b64"])
        accepted_transport = []
        active = {"initial-fixture-bearer", "refreshed-fixture-bearer"}

        def observe(handler, message):
            bearer = handler.headers.get("Authorization", "").removeprefix("Bearer ")
            if bearer not in active:
                return 403, {}, {"jsonrpc": "2.0", "id": message["id"], "error": {
                    "code": -32003, "message": "fixture profile denied",
                }}
            accepted_transport.append(bearer)
            if bearer == "initial-fixture-bearer":
                return None  # controllable response loss; nothing executes
            return bootstrap.reply(message, {"resultType": "complete", "fixtureTransportObserved": True})

        with bootstrap.server(observe) as (url, requests):
            def send(bearer):
                cfg = bootstrap.config(url)
                cfg.update(mcp_url=url + fixture["endpoint"], access_token=bearer)
                return bootstrap.client.Client(cfg)._call_sealed_local_original(operation, original)

            with self.assertRaises(bootstrap.client.TransportError):
                send("initial-fixture-bearer")
            self.assertEqual(len(requests), 1, "transport loss must not silently replay")
            active.remove("initial-fixture-bearer")
            self.assertEqual(send("refreshed-fixture-bearer"),
                             {"resultType": "complete", "fixtureTransportObserved": True})
            self.assertEqual(len(requests), 2)
            active.remove("refreshed-fixture-bearer")
            for idx, bearer in enumerate(("refreshed-fixture-bearer", "untrusted-fixture-bearer"), 3):
                with self.assertRaises(bootstrap.client.RPCError) as denied:
                    send(bearer)
                self.assertEqual(denied.exception.status, 403)
                self.assertEqual(len(requests), idx, "denial must not replay or downgrade")

        self.assertEqual(accepted_transport, ["initial-fixture-bearer", "refreshed-fixture-bearer"])
        self.assertEqual(len({entry["body"]["id"] for entry in requests}), 4)
        for entry in requests:
            self.assertEqual(entry["path"], fixture["endpoint"])
            self.assertEqual(entry["body"]["method"], "tools/call")
            params = entry["body"]["params"]
            self.assertEqual(params["name"], "shell_exec")
            self.assertEqual(params["arguments"], {})
            self.assertEqual(params["_meta"]["com.gptadmin/sealedLocalOriginalV1"],
                             {"request_id": operation, "original_b64": fixture["original_b64"]})


if __name__ == "__main__":
    if len(sys.argv) != 2 or not Path(sys.argv[1]).is_absolute():
        raise SystemExit("provide absolute path to the standalone pinned Go fixture verifier")
    unittest.main(argv=[sys.argv[0]])
