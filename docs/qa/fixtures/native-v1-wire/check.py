"""Cross-runtime finite native-v1 QA. No production authorization or execution."""
import base64
import json
import subprocess

from cryptography.exceptions import InvalidSignature
from cryptography.hazmat.primitives import serialization
from cryptography.hazmat.primitives.asymmetric.ed25519 import Ed25519PrivateKey, Ed25519PublicKey
import rfc8785


def b64(value):
    return base64.b64encode(value).decode("ascii")


def invoke(mode, body, **other):
    request = json.dumps(dict(Mode=mode, Body=b64(body), **other))
    return json.loads(subprocess.run(["./wire-fixture"], check=True, input=(request+"\n").encode(),
                                    capture_output=True).stdout)


def public(key):
    return key.public_key().public_bytes(serialization.Encoding.Raw, serialization.PublicFormat.Raw)


def strict_pairs(pairs):
    result = {}
    for key, value in pairs:
        if key in result:
            raise ValueError("duplicate key")
        result[key] = value
    return result


signer = Ed25519PrivateKey.generate()
unbound = Ed25519PrivateKey.generate()
pub = public(signer)
principal = "qa-principal"
action = {"argv": ["printf", "%s", "v06 <& café\n🌍"]}
expected = {
    "type": "bza/native-op-v1", "profile": "native-shell-argv/jcs-1",
    "domain": "domain-fixture", "executor": "executor-fixture", "subject": pub.hex(),
    "tool": "shell_exec", "action": "literal_argv",
    "id": "01112233445566778899aabbccddeeff", "client_seq": "9007199254740993",
    "args": action,
}


def from_record(record):
    frame = dict(record)
    # This digest is the existing pinned Go BLAKE3 implementation, not
    # a claim of independent Python BLAKE3 or a second digest definition.
    frame["command_hash"] = invoke("hash", rfc8785.dumps(frame))
    return rfc8785.dumps(frame)


frame = from_record(expected)
expected_frame = json.loads(frame)
assert base64.b64decode(invoke("canonical", frame)) == frame
sig_python = signer.sign(frame)
seed = signer.private_bytes(serialization.Encoding.Raw, serialization.PrivateFormat.Raw,
                            serialization.NoEncryption())
sig_go = base64.b64decode(invoke("sign", frame, Seed=b64(seed)))
assert sig_go == sig_python


def go_verify(body, signature, authenticated=principal, pinned=pub):
    return invoke("verify", body, Signature=b64(signature), Principal=authenticated, Pinned=b64(pinned))


def python_verify(body, signature, authenticated=principal, pinned=pub):
    try:
        if authenticated != principal or pinned != pub or len(body) > 16384:
            return False
        obj = json.loads(body.decode("utf-8"), object_pairs_hook=strict_pairs)
        if rfc8785.dumps(obj) != body or obj != expected_frame or obj["subject"] != pinned.hex():
            return False
        Ed25519PublicKey.from_public_bytes(pinned).verify(signature, body)
        return True
    except (InvalidSignature, ValueError):
        return False


p = go_verify(frame, sig_python)
assert p == {"valid": True, "result": {"argv": action["argv"], "canonical_args": b64(rfc8785.dumps(action))}}
assert python_verify(frame, sig_go)
for field, replacement in {
    "type": "bza/internal-json-draft-1/op", "profile": "other-profile",
    "domain": "other-domain", "executor": "other-executor", "subject": public(unbound).hex(),
    "tool": "different_tool", "action": "different_action",
    "id": "11112233445566778899aabbccddeeff", "client_seq": "09007199254740993",
    "args": {"argv": ["printf", "%s", "not the same literal"]},
    "command_hash": "0"*64,
}.items():
    changed = (rfc8785.dumps(dict(expected_frame, command_hash=replacement)) if field == "command_hash"
               else from_record(dict(expected, **{field: replacement})))
    changed_sig = signer.sign(changed)  # Authentically signed, but wrongly bound.
    assert not go_verify(changed, changed_sig)["valid"], field
    assert not python_verify(changed, changed_sig), field
for body, sig, auth, key in [
    (b" " + frame, signer.sign(b" " + frame), principal, pub),
    (frame, unbound.sign(frame), principal, pub),
    (frame, sig_python, "foreign-principal", pub),
    (frame, sig_python, principal, public(unbound)),
]:
    assert not go_verify(body, sig, auth, key)["valid"]
    assert not python_verify(body, sig, auth, key)

print("Go/Python native-v1 canonical record, signature and rematerialization match; 15 denials passed")
