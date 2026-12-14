"""Loopback-only real Node, CLI and inert external MCP provider contract."""
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import threading
import zipfile
from contextlib import ExitStack
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import urlsplit

import pytest

from topology_fixture import Hub, wait
from unified_mcp_cli_real import Consumer, native_call, payload, wait_for_writer

ROOT = Path(__file__).resolve().parents[3]


def response(request):
    method = request.get('method')
    if method == 'initialize':
        return {'protocolVersion': '2025-03-26', 'capabilities': {'tools': {}}, 'serverInfo': {'name': 'inert', 'version': '1'}}
    if method == 'tools/list':
        return {'tools': [{'name': 'inert_status', 'inputSchema': {'type': 'object'}}]}
    return {'content': [{'type': 'text', 'text': 'inert'}]}


class HTTPProvider(BaseHTTPRequestHandler):
    def do_POST(self):
        req = json.loads(self.rfile.read(int(self.headers['Content-Length'])))
        if 'id' not in req:
            self.send_response(202); self.end_headers(); return
        data = json.dumps({'jsonrpc':'2.0', 'id':req['id'], 'result':response(req)}).encode()
        self.send_response(200); self.send_header('Content-Type','application/json'); self.send_header('Content-Length',str(len(data))); self.end_headers(); self.wfile.write(data)

    def log_message(self, *args):
        pass


def providers(root):
    npm = root/'npm-provider'
    npm.mkdir()
    (npm/'package.json').write_text(json.dumps({'name':'inert-mcp-fixture','version':'1.0.0','bin':{'inert-mcp-fixture':'index.js'}}))
    (npm/'index.js').write_text('''#!/usr/bin/env node
const readline = require('readline');
readline.createInterface({input:process.stdin}).on('line', line => {
 const r=JSON.parse(line); if (!('id' in r)) return;
 const result=r.method==='initialize'?{protocolVersion:'2025-03-26',capabilities:{tools:{}},serverInfo:{name:'inert-npx',version:'1'}}:r.method==='tools/list'?{tools:[{name:'inert_status',inputSchema:{type:'object'}}]}:{content:[{type:'text',text:'inert'}]};
 console.log(JSON.stringify({jsonrpc:'2.0',id:r.id,result}));
});
''')
    (npm/'index.js').chmod(0o755)
    wheel = root/'inert_mcp_fixture-1.0-py3-none-any.whl'
    module = '''import json,sys
def main():
 for line in sys.stdin:
  r=json.loads(line)
  if 'id' not in r: continue
  method=r.get('method')
  result={'protocolVersion':'2025-03-26','capabilities':{'tools':{}},'serverInfo':{'name':'inert-uvx','version':'1'}} if method=='initialize' else {'tools':[{'name':'inert_status','inputSchema':{'type':'object'}}]} if method=='tools/list' else {'content':[{'type':'text','text':'inert'}]}
  print(json.dumps({'jsonrpc':'2.0','id':r['id'],'result':result}),flush=True)
'''
    meta = 'inert_mcp_fixture-1.0.dist-info/'
    with zipfile.ZipFile(wheel, 'w') as archive:
        for name, value in {'inert_mcp_fixture.py':module, meta+'METADATA':'Metadata-Version: 2.1\nName: inert-mcp-fixture\nVersion: 1.0\n', meta+'WHEEL':'Wheel-Version: 1.0\nGenerator: fixture\nRoot-Is-Purelib: true\nTag: py3-none-any\n', meta+'entry_points.txt':'[console_scripts]\ninert-mcp-fixture = inert_mcp_fixture:main\n', meta+'RECORD':''}.items():
            archive.writestr(name, value)
    return npm, wheel


@pytest.mark.skipif(os.environ.get('TEST_EXTERNAL_MCP') != '1', reason='requires real local Node, npx and uvx')
def test_external_providers_real(tmp_path):
    for binary in ('node', 'npx', 'uvx', 'go'):
        assert shutil.which(binary), binary + ' dependency missing'
    binary = tmp_path/'gptadmin-node'
    subprocess.run(['go', '-C', str(ROOT/'go-hub'), 'build', '-o', str(binary), './cmd/gptadmin-node'], check=True)
    npm, wheel = providers(tmp_path)
    with ExitStack() as stack:
        provider = ThreadingHTTPServer(('127.0.0.1', 0), HTTPProvider)
        thread = threading.Thread(target=provider.serve_forever, daemon=True); thread.start()
        stack.callback(provider.server_close); stack.callback(provider.shutdown)
        node = Hub(stack, tmp_path, 'external-fixture', binary)
        ordered = node.path/'ordered.json'; ordered.write_text(json.dumps({'node_id':node.name})); ordered.chmod(0o600)
        node.env.update(GPTADMIN_AUTH_MODE='writer', GPTADMIN_NODE_PEERS='{}', GPTADMIN_MESH_MODE='ordered', GPTADMIN_ORDERED_CONFIG_FILE=str(ordered), SHELL_HOST='127.0.0.1', SHELL_PORT='0', HB_INTERVAL_S='1', GPTADMIN_AUTO_UPDATE='false', npm_config_cache=str(tmp_path/'npm-cache'), UV_CACHE_DIR=str(tmp_path/'uv-cache'), UV_OFFLINE='1')
        node.start(); wait_for_writer(node)
        settings = tmp_path/'settings'; settings.mkdir(mode=0o700)
        envfile = settings/'gptadmin.env'
        envfile.write_text(f'GPTADMIN_AUTH_MODE=writer\nGPTADMIN_HUB_HOST=127.0.0.1\nGPTADMIN_HUB_PORT={urlsplit(node.origin).port}\nSHELL_NAME={node.name}\nCTL_TOKEN={node.owner}\nSHELL_IDENTITY_DIR={node.path}\n')
        envfile.chmod(0o600)
        env = dict(PATH=os.environ['PATH'], HOME=str(tmp_path), GPTADMIN_CONFIG_DIR=str(settings), GPTADMIN_HOME=str(tmp_path/'install'), GPTADMIN_INSTALL_MODE='user', NO_PROXY='*')
        def cli(*args, ok=True):
            result = subprocess.run([sys.executable, str(ROOT/'cli.py'), '--user', 'mcp', *args], env=env, cwd=tmp_path, capture_output=True, text=True, timeout=60)
            assert (result.returncode == 0) == ok, result.stderr
            return result
        http_url = f'http://127.0.0.1:{provider.server_port}/mcp'
        cli('add', '--url', http_url, '--install', 'inert-http')
        cli('add', '--install', 'inert-npx', '--', shutil.which('npx'), '--offline', '--yes', '--package', str(npm), 'inert-mcp-fixture')
        cli('add', '--install', 'inert-uvx', '--', shutil.which('uvx'), '--offline', '--from', str(wheel), 'inert-mcp-fixture')
        before = native_call(node, 'mcp_manage', {'action':'list'})['agents']
        revisions = {x['ref']:x['config_revision'] for x in before if x['ref'].startswith('inert-')}
        assert len(revisions) == 3
        for ref in revisions:
            assert any(t['name'] == 'inert_status' for t in native_call(node, 'mcp_tools', {'ref':ref})['tools'])
            cli('install', ref); cli('install', ref)
        consumer = Consumer(node.origin, '/server/hub/mcp', node.owner)
        consumer.initialize(require_session=False)
        def all_discovered():
            found = payload(consumer.send('tools/call', {'name':'discover', 'arguments':{'detail':'full'}}))
            refs = {(item.get('meta') or {}).get('child_ref') for item in (found or {}).get('servers', [])}
            return set(revisions) <= refs
        wait('external providers visible through root discovery', all_discovered)
        after = native_call(node, 'mcp_manage', {'action':'list'})['agents']
        assert {x['ref']:x['config_revision'] for x in after if x['ref'] in revisions} == revisions
        cli('add', '--disabled', 'inert-disabled', '--', str(tmp_path/'missing-executable'))
        cli('install')
        disabled = next(x for x in native_call(node, 'mcp_manage', {'action':'list'})['agents'] if x['ref'] == 'inert-disabled')
        assert disabled['enabled'] is False
        for runner in ('npx', 'uvx'):
            ref = 'inert-missing-' + runner
            cli('add', '--install', ref, '--', str(tmp_path/'missing'/runner))
            with pytest.raises(AssertionError, match='native operation failed'):
                native_call(node, 'mcp_tools', {'ref':ref})
            missing = native_call(node, 'mcp_manage', {'action':'status', 'ref':ref})
            assert missing['status']['running'] is False
        final = native_call(node, 'mcp_manage', {'action':'list'})['agents']
        assert {x['ref']:x['config_revision'] for x in final if x['ref'] in revisions} == revisions
