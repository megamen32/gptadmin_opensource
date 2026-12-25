"""Offline inventory plus the disposable Hub's actual MCP catalog."""
import argparse
import hashlib
import json
import os
import re
import runpy
import subprocess
import sys
from unittest.mock import patch

from test_live_acceptance import ROOT, live_acceptance


def digest(value):
    return hashlib.sha256(json.dumps(value, sort_keys=True).encode()).hexdigest()[:16]


def parser_for(script, *argv):
    with patch.object(sys, 'argv', [str(ROOT / script), *argv]), patch.object(
        argparse.ArgumentParser, 'parse_args', autospec=True, side_effect=StopIteration
    ) as parse:
        try:
            with patch.object(sys, 'platform', 'darwin' if 'macos' in script else sys.platform):
                runpy.run_path(str(ROOT / script), run_name='__main__')
        except StopIteration:
            return parse.call_args.args[0]
    raise AssertionError(script)


def cli(parser, source, path='', inherited=()):
    args = []
    children = {}
    choices = ['']
    help_text = parser.format_help()
    for arg in parser._actions:
        if isinstance(arg, argparse._SubParsersAction):
            for name, child in arg.choices.items():
                children.setdefault(child, []).append(name)
            continue
        if arg.dest == 'help':
            continue
        flags = arg.option_strings
        if flags and arg.help != argparse.SUPPRESS:
            assert flags[0] in help_text, (path, flags)
        label = '|'.join(flags) or '<' + arg.dest + '>'
        if arg.choices:
            label += '=' + '|'.join(map(str, arg.choices))
            if not flags and arg.dest in ('action', 'mode', 'operation'):
                choices = arg.choices
        # A positional REMAINDER accepts zero tokens even on Python versions marking it required.
        required = arg.required and not (not flags and arg.nargs == argparse.REMAINDER)
        args.append(label + ('!' if required else '') + str(arg.nargs or ''))
    options = tuple(dict.fromkeys((*inherited, *args)))
    if children:
        for child, names in children.items():
            if names[0] != 'full':
                yield from cli(child, source, (path + ' ' + '|'.join(names)).strip(), options)
        return
    if path == 'config shellmcp':
        for alias in ('config-shell', 'config-shellmcp'):
            help_result = subprocess.run([sys.executable, str(ROOT / source), alias, '--help'],
                                         check=True, capture_output=True, text=True, timeout=15)
            assert help_result.stdout == help_text, alias
        path += '|config-shell|config-shellmcp'
    for choice in choices:
        yield 'CLI', source, (path + ' ' + choice).strip(), 'operator; installation scoped', ' '.join(options), getattr(parser.get_default('func'), '__name__', 'dispatch')


def go_sources(directory):
    base = ROOT / directory
    files = {p.name: p.read_text() for p in sorted(base.glob('*.go')) if not p.name.endswith('_test.go')}
    # Match the Go builder's source view during isolated overlay checks.
    for flag in os.environ.get('GOFLAGS', '').split():
        if flag.startswith('-overlay='):
            for name, replacement in json.loads(open(flag.split('=', 1)[1]).read())['Replace'].items():
                if os.path.dirname(name) == str(base):
                    if replacement:
                        files[os.path.basename(name)] = open(replacement).read()
                    else:
                        files.pop(os.path.basename(name), None)
    return files


def path_constants(files):
    return {name: path for text in files.values() for name, path in re.findall(r'(\w+)\s*=\s*"(/[^"\n]*)"', text)}


def routes(directory):
    files = go_sources(directory)
    constants = path_constants(files)
    if directory == 'go-hub/internal/hub':
        publisher = path_constants(go_sources('bezhook/publisher'))
        for alias, name in re.findall(r'^\s*(\w+)\s*=\s*publisher\.(\w+Path)\b', files['expose.go'], re.M):
            constants[alias] = publisher[name]
    funcs = {}
    for file, text in files.items():
        for match in re.finditer(r'^func (?:\([^\n]+?\) )?(\w+)\(.*?(?:^}|(?=^func )|\Z)', text, re.M | re.S):
            funcs[match[1]] = file, match[0]
    for file, text in files.items():
        for match in re.finditer(r'\.Handle(?:Func)?\(([^,]+), (.+)', text):
            key, expr = match.groups()
            path = key.strip('"') if key.startswith('"') else constants[key]
            if 'func(' in expr:
                name = 'inline'
                body = text[match.start():match.end() + re.search(r'^\s*}\)', text[match.end():], re.M).end()]
                location = file
            elif expr.startswith('requirePOST('):
                name = expr.split('(')[1]
                location, body = funcs[name]
                body += funcs['requirePOST'][1]
            else:
                name = re.findall(r'(?:server|s)\.(\w+)', expr)[-1]
                location, body = funcs[name]
            for helper in ('cloudOSReadReq', 'adminProxyRouteWithController', 'serverMCPEndpoint', 'quorumExecutorTarget'):
                if helper != name and helper + '(' in body:
                    body += '\n' + funcs[helper][1]
            methods = set()
            for line in body.splitlines():
                if 'callDirectAgent(' in line:
                    continue
                if '.Method' in line or 'case ' in line or 'requireMethod' in line:
                    methods.update(m.upper() for m in re.findall(r'http\.Method(\w+)', line))
                    methods.update(re.findall(r'"(GET|HEAD|POST|DELETE|PUT|PATCH|OPTIONS)"', line))
            if path.startswith('GET '):
                path, methods = path[4:], {'GET', 'HEAD'}
            # Shared mux handlers dispatch by both path and verb.
            excluded = {
                '/webhook-routes': {'DELETE', 'PUT'}, '/admin/api/bootstrap-links': {'DELETE'},
                '/admin/api/virtual-mcps': {'PUT'}, '/admin/api/telemetry': {'POST'},
                '/admin/api/proxy-route': {'POST'}, '/admin/api/proxy-route/': {'GET', 'PUT'},
            }
            for method in sorted((methods or {'*'}) - excluded.get(path, set())):
                suffixes = ['']
                if name in ('memberExecutorQueue', 'queue'):
                    suffixes = ['{executor}', '{executor}/durable-capability'] if method == 'GET' else [
                        '{executor}/' + action for action in ('accept', 'reject', 'progress', 'result', 'acl-check')]
                if path == '/api/v1/cloud-os/computers/' and method == 'POST':
                    suffixes = ['pair', '{id}/disconnect', '{id}/ticket', '{id}/heartbeat']
                if path == '/admin/api/proxy-route/':
                    suffixes = re.findall(r'operation != "(\w+)"', body)
                    assert suffixes
                if name == 'adminMCPTokenAction':
                    suffixes = ['{id}/value' if method == 'GET' else '{id}/rotate']
                for suffix in suffixes:
                    yield 'HTTP', directory, method + ' ' + path + suffix, expr.rstrip(' {'), location + ':' + name, digest(body)


def schemas(url):
    def call(name, args):
        return live_acceptance._call_tool(url, 'ctl', name, args)
    root = live_acceptance._json_response(url, '/mcp', 'ctl', {'method': 'tools/list', 'jsonrpc': '2.0', 'id': 1})
    yield 'root', root['result']['tools']
    assert call('discover', {})
    for target in ('hub', 'control:hub'):
        yield target, call('schema', {'target': target, 'detail': 'full'})['response']['tools']
    for module, package, name in [('go-shellmcp', 'server', 'Schemas'), ('go-hub', 'hub', 'DynamicSchemas')]:
        result = subprocess.run([
            'go', 'test', './internal/' + package, '-run', '^TestOperationInventory' + name + '$', '-count=1', '-v',
        ], cwd=ROOT / module, env=dict(os.environ, PRINT_OPERATION_SCHEMAS='1'), text=True, stdout=subprocess.PIPE, timeout=120)
        assert result.returncode == 0, result.stdout[-1500:]
        yield from json.loads(next(line for line in result.stdout.splitlines() if line.startswith('{"'))).items()


def rows(url):
    with patch.object(sys, 'path', [str(ROOT / 'scripts'), *sys.path]):
        for script in ('cli.py', 'scripts/gptadmin_node_manage.py', 'scripts/gptadmin_node_macos_manage.py'):
            yield from cli(parser_for(script), script, '' if script == 'cli.py' else 'full')
        yield from cli(parser_for('cli.py', 'mcp', 'add', '--help'), 'cli.py', 'mcp add (guided)', ('--user', '--system', '-- <command>'))
    for path in ([], ['full'], ['node'], ['mcp', 'add'], ['full', 'instruction-set']):
        help_text = subprocess.check_output([sys.executable, 'cli.py', *path, '--help'], cwd=ROOT, text=True, timeout=15)
        assert 'usage:' in help_text.lower(), path
    directories = {p.parent.relative_to(ROOT).as_posix() for module in ('go-hub', 'go-shellmcp', 'go-proxyrelay')
                   for p in (ROOT / module).rglob('*.go') if not p.name.endswith('_test.go')
                   and not {'third_party', 'vendor'}.intersection(p.parts) and 'mux.Handle' in p.read_text()}
    for directory in sorted(directories):
        yield from routes(directory)
    limits = (ROOT / 'go-hub/internal/hub/search_child_catalog.go').read_text()
    for name, value in re.findall(r'^\s*(childSearch\w+)\s+= (.+)$', limits, re.M):
        yield 'Limit', 'child search', name, 'search projection only', value, 'search_child_catalog.go'
    spec = (ROOT / 'public/openapi.yaml').read_text()
    for line in spec.splitlines():
        if line.startswith('  /'):
            path = line.strip()[:-1]
        if re.match('    (get|post|put|delete|patch|head|options):', line):
            yield 'OpenAPI', 'public/openapi.yaml', line.strip()[:-1].upper() + ' ' + path, 'published', 'shared specification', digest(spec)
    for target, tools in schemas(url):
        assert tools, target
        for tool in tools:
            schema = tool['inputSchema']
            props = schema.get('properties', {})
            for action in props.get('action', {}).get('enum') or ['']:
                fields = []
                for key, spec in sorted(props.items()):
                    limits = {k: v for k, v in spec.items() if k in ('minimum', 'maximum', 'maxItems', 'minItems', 'maxLength', 'minLength', 'enum') and key != 'action'}
                    fields.append(key + ('!' if key in schema.get('required', []) else '') + (json.dumps(limits, sort_keys=True) if limits else ''))
                yield 'MCP', target, (tool['name'] + ' ' + action).strip(), 'target/profile/action filtered', ','.join(fields), digest(schema)
    catalog = live_acceptance._call_tool(url, 'ctl', 'exec', {
        'code': '''const c = await mcp.call("control:hub", "control_catalog", {});
                   return c.sections.map(s => ({id:s.id, fields:Object.keys(s), operations:s.operations || []}));''',
    })['result']
    for section in catalog:
        yield 'Catalog', 'control:hub', section['id'], 'caller filtered', ','.join(sorted(section['fields'])), 'control_catalog.go'
        for operation in section.get('operations', []):
            yield 'Registry', operation['target'], operation['id'], operation['scope'], operation['cli'], digest(operation)


def inventory(url):
    records = sorted(rows(url))
    groups = {}
    for row in records:
        if row[0] == 'OpenAPI':
            method, path = row[2].split()
            pattern = path.split('{')[0]
            matches = [r for r in records if r[1] == 'go-hub/internal/hub' and r[2] in (method + ' ' + pattern, '* ' + pattern)]
            assert len(matches) == 1, row
            groups[row] = ['registered: ' + matches[0][4]]
            groups.setdefault(matches[0], []).append('published: ' + row[2])
        if row[0] == 'Registry':
            groups[row] = [REGISTERED_READS[row[2]]]
        if row[0] == 'Catalog':
            groups[row] = ['metadata: control_catalog']
        if row[0] == 'Limit':
            groups[row] = ['dynamic discovery']
        if row[1].startswith('fixture:'):
            groups[row] = ['synthetic child; discovery only']
        for group, selectors in LINKS.items():
            if (row[0], row[2]) in selectors and row[1] not in ('go-shellmcp/internal/server', 'go-proxyrelay/internal/relay'):
                groups.setdefault(row, []).append(group)
    observed = {(row[0], row[2]) for row in groups}
    for group, selectors in LINKS.items():
        assert not selectors - observed, (group, selectors - observed)
    header = 'surface\tscope/source\toperation\tboundary/registration\tinputs/handler\tdispatch/fingerprint\tcoverage\n'
    return header + ''.join('\t'.join((*row, '; '.join(groups.get(row, ['no verified counterpart'])))) + '\n' for row in records)


def link(cli='', http='', mcp=''):
    return {(kind, name) for kind, names in [('CLI', cli), ('HTTP', http), ('MCP', mcp)] for name in names.split(';') if name}


REGISTERED_READS = {
    'instruction_sets.get': 'verified: named non-default read',
    'instruction_sets.list': 'verified: instruction list',
    'instruction_sets.default': 'verified: default instruction read',
}


LINKS = {
    'pair: owner OAuth registration status': link('oauth-registration-status', 'GET /admin/api/oauth/registration-status'),
    'pair: commands over meshd': link('mesh-commands status;mesh-commands enable;mesh-commands disable', 'GET /admin/api/mesh-commands;POST /admin/api/mesh-commands'),
    **{'related: proxy ' + action: link(http=('GET' if action == 'status' else 'POST') + ' /proxy-control/v1/' + action, mcp='network_proxy_' + action)
       for action in ('request', 'approve', 'issue', 'open', 'status', 'revoke')},
    'related: build identity': link('version', '* /version'),
    'related: default instructions': link('instructions show;instructions set-file', 'GET /admin/api/instruction-sets/default;PUT /admin/api/instruction-sets/default'),
    'related: security policy': link('security profile', 'GET /admin/api/security/profile;PUT /admin/api/security/profile'),
    'related: connection setup': link('connect-mcp|mcp-connect;mcp connect|self-install|install-self', 'GET /connect;GET /connect.json'),
    'related: client inventory': link('tokens', '* /admin/api/clients', 'access_clients list'),
    'related: local vs connection diagnostics': link('auth-diagnose', 'GET /admin/api/connection-debug'),
    'related: relay agents': link(http='* /mcp-relay/agents;* /mcp-relay/list_mcp_agents', mcp='discover'),
    'alias: authorization': link(http='GET /authorize;GET /oauth/authorize;POST /authorize;POST /oauth/authorize'),
    'alias: token exchange': link(http='POST /token;POST /oauth/token'),
    'alias: browser tabs': link(http='POST /api/v1/cloud-os/browser/pages;POST /api/v1/cloud-os/browser/tabs'),
    'alias: executor manifest': link(http='* /artifacts/rootd.json;* /artifacts/shellmcp.json'),
    'alias: executor download': link(http='* /artifacts/rootd.tar.gz;* /artifacts/shellmcp.tar.gz'),
    'related: webhook list': link(http='GET /webhook-routes', mcp='webhook_routes_list'),
    'related: webhook create': link(http='POST /webhook-routes', mcp='webhook_route_create'),
    'related: webhook replace': link(http='PUT /webhook-routes/', mcp='webhook_route_replace'),
    'related: webhook delete': link(http='DELETE /webhook-routes/', mcp='webhook_route_delete'),
    'related: webhook job': link(http='GET /webhook-jobs/;GET /admin/api/webhook-jobs/', mcp='webhook_job_get'),
    REGISTERED_READS['instruction_sets.get']: link('full instruction-set show', 'GET /admin/api/instruction-sets/', 'instruction_sets get'),
    'partial: append vs replace': link('full instruction-set append', 'PUT /admin/api/instruction-sets/', 'instruction_sets update'),
    REGISTERED_READS['instruction_sets.list']: link('full instruction-set list', 'GET /admin/api/instruction-sets', 'instruction_sets list'),
    REGISTERED_READS['instruction_sets.default']: link('instructions show', 'GET /admin/api/instruction-sets/default', 'instruction_sets get'),
    'pair: read connection access': link('full client-access show', 'GET /admin/api/client-access/'),
    'pair: bind client': link(http='PUT /admin/api/client-bindings/', mcp='access_clients bind'),
    'pair: unbind client': link(http='DELETE /admin/api/client-bindings/', mcp='access_clients unbind'),
    'pair: default read': link(http='GET /admin/api/instruction-sets/default', mcp='instruction_sets get'),
    'pair: default replacement': link(http='PUT /admin/api/instruction-sets/default', mcp='instruction_sets update'),
    'pair: named replacement': link(http='PUT /admin/api/instruction-sets/', mcp='instruction_sets update'),
    'partial: connection revisions vs bindings': link('full client-access show;full client-access assign;full client-access undo', 'GET /admin/api/client-access/;PUT /admin/api/client-access/', 'access_clients list;access_clients bind;access_clients unbind'),
    'operator only: Full updater': link(';'.join('full autoupdate ' + a for a in ('status', 'enable', 'disable', 'run'))),
    'partial: legacy launcher': link('update', 'POST /admin/api/update'),
    'related: local vs relay discovery': link('mcp list;mcp catalog;mcp status', '* /mcp-relay/servers;* /mcp-relay/list_mcp_servers;POST /mcp-relay/tools;POST /mcp-relay/list_mcp_tools', 'discover;schema;search;mcp_tools'),
    'related: routed call': link(http='POST /mcp-relay/call;POST /mcp-relay/call_mcp_tool;POST /admin/api/mcp/tool', mcp='mcp_call;ro;exec'),
    'related: job receipt': link(http='* /mcp-relay/job/;* /mcp-relay/get_mcp_job/', mcp='job'),
    'related: expansion': link(http='POST /mcp-relay/expand', mcp='expand'),
    'related: client issuance': link('issue-token|token;mcp token', 'POST /admin/api/mcp/issue-token', 'access_clients issue'),
    'pair: plan profile tree': link(http='POST /admin/api/access-profile-trees/', mcp='access_profiles plan_tree'),
    'pair: apply profile tree': link(http='PUT /admin/api/access-profile-trees/', mcp='access_profiles apply_tree'),
    'related: proxy route': link('full proxy-route status;full proxy-route install', 'GET /admin/api/proxy-route;PUT /admin/api/proxy-route'),
    'related: settings read': link(http='GET /admin/api/settings', mcp='settings_schema;settings_get;control_catalog'),
    'related: settings write': link(http='POST /admin/api/settings;PUT /admin/api/settings', mcp='settings_set'),
    'related: settings history': link(http='GET /admin/api/settings/history', mcp='settings_history'),
    'related: settings rollback': link(http='POST /admin/api/settings/rollback', mcp='settings_rollback'),
    'related: diagnosis': link('doctor', 'GET /admin/api/diagnose', 'diagnose'),
    'pair: operations': link(http='GET /admin/api/operations', mcp='operations'),
    'related: child config': link('mcp add;mcp add (guided);mcp edit;mcp remove|rm', 'POST /admin/api/mcp/manage', 'mcp_manage upsert;mcp_manage remove'),
    'pair: profile list': link(http='GET /admin/api/access-profiles', mcp='access_profiles list'),
    'pair: profile get': link(http='GET /admin/api/access-profiles/', mcp='access_profiles get'),
    'pair: profile write': link(http='PUT /admin/api/access-profiles/', mcp='access_profiles create;access_profiles update'),
    'pair: connection tool switch': link(http='PUT /admin/api/client-tools/', mcp='access_clients set_tool'),
    'related: client role': link(http='PUT /admin/api/client-roles/', mcp='access_clients set_role'),
    'related: client token': link(http='GET /admin/api/mcp/tokens/{id}/value', mcp='access_clients token'),
    'related: client revocation': link(http='DELETE /admin/api/clients/', mcp='access_clients revoke'),
    'related: shell execution': link(http='POST /mcp-relay/shell_exec;POST /bulk/exec;POST /api/v1/cloud-os/shell/exec', mcp='shell_exec;fleetExec'),
    'related: file transfer': link(http='GET /_file-share/;PUT /_file-share/', mcp='file_share download_url;file_share upload_url;fleet_transfer'),
    'related: cleanup': link(http='GET /admin/api/registry-maintenance;POST /admin/api/registry-maintenance', mcp='stale_cleanup_preview;stale_cleanup_run'),
    'related: local vs remote status': link('status;server status;client status;full status;full shellmcp status', '* /admin/api/overview', 'status;system_info'),
}
