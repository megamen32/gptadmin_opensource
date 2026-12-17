from pathlib import Path
import json
import os
import subprocess

from test_live_acceptance import disposable_real_hub

def test_client_access_read_is_not_an_mcp_operation(disposable_real_hub):
    from test_live_acceptance import live_acceptance
    url = disposable_real_hub
    def rpc(method, params):
        return live_acceptance._json_response(url, '/mcp', 'ctl',
            {'jsonrpc': '2.0', 'id': 1, 'method': method, 'params': params})
    names = {tool['name'] for tool in rpc('tools/list', {})['result']['tools']}
    assert 'ro' in names and 'client_access.get' not in names
    denial = rpc('tools/call', {'name': 'client_access.get', 'arguments': {'id': 'fixture'}})
    assert denial.get('error') or denial.get('result', {}).get('isError'), denial
    catalog = live_acceptance._call_tool(url, 'ctl', 'exec', {
        'code': 'return await mcp.call("control:hub", "control_catalog", {section:"operations"});'})['result']
    operations = catalog['section']['operations']
    assert any(op['id'] == 'instruction_sets.get' for op in operations)
    assert all(op['id'] != 'client_access.get' for op in operations)


def test_cli_inventory_distinguishes_optional_tail_from_required_arguments():
    import argparse
    from operation_inventory import cli, parser_for
    from cli import _mcp_extract_tail_options

    parser = parser_for('cli.py')
    for tail, expected in [(['echo'], ('echo', [], None)),
                           (['--', 'echo', '-y'], ('echo', ['-y'], None)),
                           (['--url', 'https://example.invalid'], (None, [], 'https://example.invalid'))]:
        parsed = parser.parse_args(['mcp', 'add', 'fixture', *tail])
        _mcp_extract_tail_options(parsed)
        assert (parsed.command, parsed.args, parsed.url) == expected

    probe = argparse.ArgumentParser()
    probe.add_argument('items', nargs='+')
    probe.add_argument('--tail', required=True, nargs=argparse.REMAINDER)
    assert next(cli(probe, 'probe'))[4] == '<items>!+ --tail!...'
    row = next(row for row in cli(parser, 'cli.py') if row[2] == 'mcp add')
    assert '<name>! <command>? <args>...' in row[4]


def test_expose_route_follows_publisher_source_overlay(tmp_path, monkeypatch):
    from operation_inventory import ROOT, routes

    source = ROOT / 'bezhook/publisher/ingress.go'
    replacement = tmp_path / 'ingress.go'
    replacement.write_text(source.read_text().replace('const AuthPath = "/', 'const AuthPath = "/fixture/'))
    overlay = tmp_path / 'overlay.json'
    overlay.write_text(json.dumps({'Replace': {str(source): str(replacement)}}))
    monkeypatch.setenv('GOFLAGS', f'-overlay={overlay}')
    paths = [row[2] for row in routes('go-hub/internal/hub') if row[4] == 'expose.go:exposeAuthHTTP']
    assert paths == ['* /fixture/admin/expose-auth']


def test_operation_inventory(disposable_real_hub):
    from operation_inventory import inventory
    path = Path(__file__).resolve().parents[1] / 'docs/operation-surfaces.tsv'
    actual = inventory(disposable_real_hub)
    if os.environ.get('RECORD_OPERATION_INVENTORY') == '1':
        path.write_text(actual)
    assert path.read_text().splitlines() == actual.splitlines()


def test_operation_discovery_boundaries():
    names = [
        'TestGenericRootToolsRespectProfileAndSource',
        'TestVirtualMCPsAreDefaultOffPersistedAndExposeDedicatedActions',
        'TestChildSchemaChildOnlyProfileAndExactHint',
        'TestDirectChildSchemaAndExplicitSchemaNoDurableJobs',
        'TestDirectChildSchemaDoesNotExposeDeniedTarget',
        'TestDirectChildSearchUsesBoundedCacheWithoutQueue',
        'TestLocalDirectChildSchemaUsesEmbeddedExecutorWithoutJobs',
        'TestColdChildCatalogFailureIsNotComplete',
        'TestRootModernDiscoverUsesAuthenticatedProfileInstructions',
        'TestAccessProfileToolRulesDenyUnnamedBusinessCallsButKeepFacades',
        'TestControlCatalogRestrictedProfileDoesNotExposeHubOrOtherOwnerValues',
        'TestCodeModeDeniedByAccessProfile',
        'TestOperationRegistryRejectsDriftAndDeniesOtherTargets',
    ]
    result = subprocess.run([
        'go', 'test', './internal/hub', '-run', '^(' + '|'.join(names) + ')$',
        '-count=1', '-timeout=90s', '-v',
    ], cwd=Path(__file__).resolve().parents[1] / 'go-hub', stdout=subprocess.PIPE, text=True, timeout=180)
    missing = [name for name in names if '--- PASS: ' + name + ' (' not in result.stdout]
    assert not missing and result.returncode == 0, missing
