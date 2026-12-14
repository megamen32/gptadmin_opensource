from pathlib import Path
import os
import subprocess

from test_live_acceptance import disposable_real_hub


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
