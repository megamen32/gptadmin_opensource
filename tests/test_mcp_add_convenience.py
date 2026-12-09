import subprocess
import sys
from pathlib import Path
import pytest
import cli


CLI = Path(__file__).resolve().parents[1] / "cli.py"


def test_add_help_documents_simple_forms():
    result = subprocess.run([sys.executable, str(CLI), "mcp", "add", "--help"], capture_output=True, text=True)
    assert "--token" in result.stdout
    assert "--bearer" in result.stdout
    assert "--oauth" in result.stdout


def test_add_without_arguments_does_not_require_a_name():
    result = subprocess.run([sys.executable, str(CLI), "mcp", "add"], input="", capture_output=True, text=True)
    assert "the following arguments are required: name" not in result.stderr


@pytest.mark.parametrize("args,expected", [
    (["https://example.com/mcp", "--token", "secret"], ("https://example.com/mcp", "secret", [])),
    (["https://example.com/mcp", "--bearer", "secret"], ("https://example.com/mcp", "secret", [])),
    (["--host", "node-100", "--", "npx", "-y", "some package"], (None, None, ["npx", "-y", "some package"])),
])
def test_simple_parser(args, expected):
    parsed = cli._parse_simple_mcp_add(args)
    assert (parsed.url, parsed.bearer, parsed.command) == expected


def test_http_policy():
    assert cli._mcp_validate_remote_url('http://127.0.0.1/mcp', False)
    with pytest.raises(ValueError):
        cli._mcp_validate_remote_url('http://example.com/mcp', True)


def test_add_uses_native_management_and_reads_back(fake_control, capsys):
    cli._simple_mcp_add(cli._parse_simple_mcp_add(['https://example.com/mcp']))
    assert fake_control[0][0] == 'control:local'
    assert fake_control[1][2]['config']['url'] == 'https://example.com/mcp'
    assert fake_control[1][2]['expected_revision'] == 'absent'
    assert fake_control[-1][1] == 'mcp_tools'
    assert 'ready' in capsys.readouterr().out


@pytest.fixture
def fake_control(monkeypatch):
    calls = []
    agents = {}

    class Client(cli._MCPNodeClient):
        def request(self, method, path, body=None):
            if path == '/mcp-relay/tools':
                # This fixture models a current native Node. Older schemas are
                # exercised separately by the pre-CAS refusal regressions.
                return {'context': 'test-context', 'response': {'tools': [
                    {'name': 'mcp_manage', 'inputSchema': {'type': 'object', 'properties': {
                        'expected_revision': {'type': 'string'},
                    }}},
                    {'name': 'mcp_tools', 'inputSchema': {'type': 'object'}},
                ]}}
            assert path == '/mcp-relay/call'
            target, tool, args = body['target'], body['tool'], body['arguments']
            calls.append((target, tool, args))
            if args.get('action') == 'oauth_start':
                return {'action': 'oauth_start', 'oauth': {'authorization_url': 'https://auth.example/'}}
            if args.get('action') == 'list':
                return {'agents': list(agents.values())}
            if args.get('action') == 'upsert':
                assert args['expected_revision'] == 'absent'
                config = args['config']
                assert config['ref'] not in agents
                agents[config['ref']] = dict(config, config_revision='a' * 64)
                return {'action': 'upsert', 'ref': config['ref'], 'config_revision': 'a' * 64}
            if args.get('action') == 'status':
                return {'agent': agents[args['ref']], 'config_revision': 'a' * 64}
            assert tool == 'mcp_tools'
            assert not agents[args['ref']].get('owner_profile_id'), 'private children require their managed connection'
            return {'tools': [{'name': 'demo'}]}

    class Control:
        local_target = 'control:local'

        def __init__(self):
            self.clients = {}

        def hosts(self):
            return [{'server_id': 'shell:local', 'name': 'local', 'status': 'online', 'paired': True},
                    {'server_id': 'shell:other', 'name': 'other', 'status': 'online', 'paired': True},
                    {'server_id': 'shell:down', 'name': 'down', 'status': 'offline', 'paired': True},
                    {'server_id': 'shell:unapproved', 'name': 'unapproved', 'status': 'online', 'meta': {'approved': False}}]
        def call(self, target, tool, args):
            return self.client_for_target(target).call(tool, args)

        def client_for_target(self, target):
            if target not in self.clients:
                self.clients[target] = Client('http://127.0.0.1:19001', 'test-owner', target)
            return self.clients[target]
    monkeypatch.setattr(cli, '_MCPAddControl', Control)
    monkeypatch.setattr(cli.socket, 'gethostname', lambda: 'local')
    return calls


@pytest.mark.parametrize('auth', [[], ['--oauth'], ['--token', 'secret-marker'], ['--bearer', 'secret-marker']])
def test_url_modes_are_read_back_and_do_not_print_secret(fake_control, capsys, auth):
    private = ['--owner-profile', 'existing-owner'] if auth else []
    cli._simple_mcp_add(cli._parse_simple_mcp_add(['--host', 'other', 'https://example.com/mcp', *auth, *private]))
    output = capsys.readouterr()
    assert 'secret-marker' not in output.out + output.err
    assert any(c[0] == 'control:other' and c[2].get('action') == 'status' for c in fake_control if c[0] != 'secret')
    config = next(c[2]['config'] for c in fake_control if c[0] != 'secret' and c[2].get('action') == 'upsert')
    assert config['url'] == 'https://example.com/mcp'
    assert config['transport'] == 'streamable-http'
    assert not config.get('command') and not config.get('args')
    if auth:
        assert config['owner_profile_id'] == 'existing-owner'
        assert not any(c[1] == 'mcp_tools' for c in fake_control)
    if '--token' in auth or '--bearer' in auth:
        assert config['headers'] == {'Authorization': 'Bearer secret-marker'}
    expected = 'waiting for OAuth' if '--oauth' in auth else 'configured' if auth else 'ready'
    assert expected in output.out


def test_stdio_preserves_argv(fake_control):
    cli._simple_mcp_add(cli._parse_simple_mcp_add(['--', 'npx', '-y', 'two words', 'x;echo bad']))
    config = next(c[2]['config'] for c in fake_control if c[2].get('action') == 'upsert')
    assert config['args'] == ['-y', 'two words', 'x;echo bad']


def test_wizard_disables_unreachable_and_cancel_is_nonmutating(fake_control, monkeypatch, capsys):
    monkeypatch.setattr(sys.stdin, 'isatty', lambda: True)
    answers = iter(['', 'url', 'https://example.com/mcp', '', '', 'n'])
    monkeypatch.setattr('builtins.input', lambda _: next(answers))
    cli._simple_mcp_add(cli._parse_simple_mcp_add([]))
    assert 'down (unavailable: offline)' in capsys.readouterr().out
    assert not fake_control


def test_unreachable_and_readback_failure_fail(fake_control, monkeypatch):
    with pytest.raises(RuntimeError, match='not approved and reachable'):
        cli._simple_mcp_add(cli._parse_simple_mcp_add(['--host', 'down', 'https://example.com']))
    with pytest.raises(RuntimeError, match='not approved and reachable'):
        cli._simple_mcp_add(cli._parse_simple_mcp_add(['--host', 'unapproved', 'https://example.com']))
    original = cli._MCPAddControl.call
    def fail(self, target, tool, args):
        if args.get('action') == 'status': raise RuntimeError('readback failed')
        return original(self, target, tool, args)
    monkeypatch.setattr(cli._MCPAddControl, 'call', fail)
    with pytest.raises(RuntimeError):
        cli._simple_mcp_add(cli._parse_simple_mcp_add(['https://example.com']))


def test_mixed_and_transport_validation():
    with pytest.raises(SystemExit): cli._parse_simple_mcp_add(['https://example.com', '--', 'echo'])
    with pytest.raises(SystemExit): cli._parse_simple_mcp_add(['--transport', 'stdio', 'https://example.com'])


def test_private_http_warning_and_public_bearer_rejected(fake_control, capsys):
    cli._simple_mcp_add(cli._parse_simple_mcp_add(['http://127.0.0.1/mcp']))
    assert 'not encrypted' in capsys.readouterr().err
    with pytest.raises(RuntimeError, match='require HTTPS'):
        cli._simple_mcp_add(cli._parse_simple_mcp_add(['http://example.com', '--token', 'secret-marker', '--owner-profile', 'existing-owner']))


def test_hidden_bearer_prompt(fake_control, monkeypatch, capsys):
    monkeypatch.setattr(sys.stdin, 'isatty', lambda: True)
    monkeypatch.setattr(cli.getpass, 'getpass', lambda _: 'secret-marker')
    cli._simple_mcp_add(cli._parse_simple_mcp_add(['https://example.com/mcp', '--bearer', '--owner-profile', 'existing-owner']))
    assert 'secret-marker' not in capsys.readouterr().out
    config = next(call[2]['config'] for call in fake_control if call[2].get('action') == 'upsert')
    assert config['headers'] == {'Authorization': 'Bearer secret-marker'}
    assert config['owner_profile_id'] == 'existing-owner'


def test_missing_bearer_without_tty_fails(fake_control, monkeypatch):
    monkeypatch.setattr(sys.stdin, 'isatty', lambda: False)
    with pytest.raises(RuntimeError, match='terminal'):
        cli._simple_mcp_add(cli._parse_simple_mcp_add(['https://example.com/mcp', '--bearer']))


def test_sse_override_is_passed_to_native_or_bearer_backend(fake_control):
    cli._simple_mcp_add(cli._parse_simple_mcp_add(['https://example.com/mcp', '--transport', 'sse']))
    config = next(c[2]['config'] for c in fake_control if c[2].get('action') == 'upsert')
    assert config['transport'] == 'sse'


def test_secret_never_appears_in_parser_errors(capsys):
    with pytest.raises(SystemExit):
        cli._parse_simple_mcp_add(['https://example.com', '--token', '--secret-marker'])
    assert '--secret-marker' not in capsys.readouterr().err


@pytest.mark.parametrize('auth', ['bearer', 'oauth'])
def test_wizard_rejects_mixed_auth_before_registration(fake_control, monkeypatch, tmp_path, auth):
    headers = tmp_path / 'headers'
    headers.write_text('Authorization: Bearer supplied-header-marker\n')
    headers.chmod(0o600)
    monkeypatch.setattr(sys.stdin, 'isatty', lambda: True)
    monkeypatch.setattr(cli.getpass, 'getpass', lambda _: 'prompted-bearer-marker')
    answers = iter(['', 'url', 'https://example.com/mcp', auth, '', 'y'])
    monkeypatch.setattr('builtins.input', lambda _: next(answers))
    args = cli._parse_simple_mcp_add(['--header-file', str(headers), '--owner-profile', 'existing-owner'])
    with pytest.raises(RuntimeError, match='one authentication input'):
        cli._simple_mcp_add(args)
    assert not fake_control


def test_wizard_confirmation_identifies_supplied_headers(fake_control, monkeypatch, capsys):
    monkeypatch.setattr(sys.stdin, 'isatty', lambda: True)
    answers = iter(['', 'url', 'https://example.com/mcp', '', '', 'n'])
    monkeypatch.setattr('builtins.input', lambda _: next(answers))
    args = cli._parse_simple_mcp_add(['--header-file', '/private/headers', '--owner-profile', 'existing-owner'])
    cli._simple_mcp_add(args)
    assert 'authentication: protected headers' in capsys.readouterr().out
    assert not fake_control
