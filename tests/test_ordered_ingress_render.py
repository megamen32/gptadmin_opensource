"""The ordered ingress map lists every signed roster member."""
import importlib.util
from pathlib import Path


spec = importlib.util.spec_from_file_location('ordered_ingress', Path(__file__).parent / 'e2e/node/ordered_ingress.py')
module = importlib.util.module_from_spec(spec)
spec.loader.exec_module(module)

ROSTER = [('mesh-44', '203.0.113.10:9001'), ('mesh-88', '203.0.113.10:9001'), ('mesh-100', '127.0.0.1:19001')]


def test_map_lists_every_roster_member_and_keeps_the_guards():
    template = (Path(__file__).parents[1] / 'deploy/ordered-ingress/map.conf.in').read_text()
    rendered = module.render_map(template, ROSTER, '127.0.0.1:19001')
    assert [line for line in rendered.splitlines() if not line.startswith('#')] == [
        'map_hash_bucket_size 128;',
        'map $gptadmin_writer $gptadmin_destination {',
        '    default 127.0.0.1:1;',
        '    independent 127.0.0.1:19001;',
        '    mesh-44 203.0.113.10:9001;',
        '    mesh-88 203.0.113.10:9001;',
        '    mesh-100 127.0.0.1:19001;',
        '}',
    ]
    assert '@' not in rendered


def test_server_fragment_needs_no_peer():
    server = (Path(__file__).parents[1] / 'deploy/ordered-ingress/server.conf.in').read_text()
    assert 'peer=' not in server and server.count('@LOCAL_ADDR@') == 1 and 'proxy_read_timeout 3s;' in server
