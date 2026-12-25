"""An installed Node on Python 3.10 has no TOML reader and must still update."""
import importlib

import pytest

from scripts import gptadmin_node_manage as node

MESHD = '''socket_path = "/etc/n/core.sock"
domain_pubkey = "%s"  # pinned
key_path = "/etc/n/a \\"b\\" \\\\ c/node.key"
use_n0_public_relays = true
relay_policy = [{ url = "https://relay.example:7443" }]

[services]
domain_pubkey = "not this one"
''' % ('ab' * 32)


@pytest.mark.parametrize('missing', [(), ('tomllib',), ('tomllib', 'tomli')])
def test_same_values_with_and_without_a_toml_reader(monkeypatch, missing):
    real = importlib.import_module

    def without(name, *args):
        if name in missing:
            raise ModuleNotFoundError(name)
        return real(name, *args)
    monkeypatch.setattr(node.importlib, 'import_module', without)
    observer = node.load_observer_toml(MESHD)
    assert observer['domain_pubkey'] == 'ab' * 32
    assert observer['key_path'] == '/etc/n/a "b" \\ c/node.key'
    assert observer['socket_path'] == '/etc/n/core.sock'
