"""Public CLI contract for independent native capability choices."""

from pathlib import Path
import subprocess
import sys
import os
import json
import tarfile
import pytest
import socket
import time
import secrets
import shutil
import urllib.request
import urllib.error


def test_setup_exposes_independent_native_capability_choices():
    root = Path(__file__).resolve().parents[1]
    result = subprocess.run(
        [sys.executable, str(root / "cli.py"), "setup", "--help"],
        cwd=root, capture_output=True, text=True, check=True,
    )
    for option in ("--browser-use", "--no-browser-use", "--computer-use", "--no-computer-use"):
        assert option in result.stdout


@pytest.mark.skipif(not shutil.which('pwsh'), reason='PowerShell is required')
def test_windows_slot_parameters():
    root = Path(__file__).resolve().parents[1]
    result = subprocess.run(['pwsh', '-NoProfile', '-Command',
                             '(Get-Command ./deploy/install_win.ps1).Parameters.Keys'],
                            cwd=root, capture_output=True, text=True, check=True)
    assert {'NoBrowserUse','NoComputerUse','NoSecrets'} <= set(result.stdout.splitlines())


def test_interactive_user_choices(tmp_path):
    cli = Path(__file__).resolve().parents[1] / 'cli.py'
    env = dict(PATH=os.environ['PATH'], HOME=str(tmp_path), GPTADMIN_INSTALL_MODE='user',
               GPTADMIN_CONFIG_DIR=str(tmp_path/'etc'), GPTADMIN_HOME=str(tmp_path/'app'))
    missing = str(tmp_path/'missing.tar.gz')
    result = subprocess.run([sys.executable, str(cli), 'setup', '--user', '--role', 'node',
                             '--pkg-hub', missing], input='\nn\n\n\n\n', env=env,
                            capture_output=True, text=True)
    assert result.returncode != 0 and 'missing.tar.gz' in result.stderr
    choices = (tmp_path/'etc/gptadmin.env').read_text().splitlines()
    assert 'GPTADMIN_SLOT_BROWSER_USE=inherit' in choices
    assert 'GPTADMIN_SLOT_COMPUTER_USE=disabled' in choices
    assert 'GPTADMIN_SLOT_SECRETS=inherit' in choices


def test_new_install_and_legacy_choices(tmp_path):
    root = Path(__file__).resolve().parents[1]
    for role in ('node', 'executor'):
        for case in ('fresh', 'legacy', 'browser-use', 'computer-use', 'secrets'):
            home = tmp_path / role / case
            config = home / 'etc'
            config.mkdir(parents=True)
            path = config / 'gptadmin.env'
            if case == 'legacy':
                path.write_text(f'GPTADMIN_INSTALL_ROLE={role}\n')
            env = dict(PATH=os.environ['PATH'], HOME=str(home), GPTADMIN_HOME=str(home / 'app'),
                       GPTADMIN_CONFIG_DIR=str(config), GPTADMIN_INSTALL_MODE='user')
            # Stop at the local package boundary, after setup persists preferences.
            missing = (home / 'absent.tar.gz').as_uri()
            cmd = [sys.executable, str(root / 'cli.py'), 'setup', '--user', '--silent', '--role', role,
                   '--tunnel', 'none', '--hub-url', 'https://example.invalid', '--pkg-hub', missing,
                   '--pkg-shellmcp', missing, '--pkg-all', missing]
            for flags in ([f'--no-{case}'] if case not in ('fresh','legacy') else [], []):
                result = subprocess.run(cmd + flags, env=env, text=True, capture_output=True)
                assert result.returncode and path.exists(), result.stderr
                choices = {k:v for k,v in (line.split('=',1) for line in path.read_text().splitlines()) if k.startswith('GPTADMIN_SLOT_')}
                expected = {} if case == 'legacy' else {'GPTADMIN_SLOT_'+slot.upper().replace('-','_'): 'disabled' if case == slot else 'inherit' for slot in ('browser-use','computer-use','secrets')}
                assert choices == expected


@pytest.mark.skipif(os.environ.get('TEST_SLOT_INSTALL') != '1', reason='downloads pinned desktop provider')
def test_fresh_setup_preserves_existing_mcp_and_registers_selected_desktop(tmp_path):
    root = Path(__file__).resolve().parents[1]
    payload = tmp_path / 'package' / 'bin'
    payload.mkdir(parents=True)
    for module, binary, target in [('computer-use-adapter', 'computer-use-adapter', '.'),
                                   ('go-hub', 'gptadmin-node', './cmd/gptadmin-node')]:
        subprocess.run(['go', '-C', str(root/module), 'build', '-o', str(payload/binary), target], check=True)
    pkg = tmp_path / 'package.tar.gz'
    with tarfile.open(pkg, 'w:gz') as archive:
        archive.add(payload, arcname='bin')
    home = tmp_path / 'user'
    config = home / 'etc'
    config.mkdir(parents=True)
    (config/'mcp.json').write_text(json.dumps({'mcpServers': {'existing': {'url': 'https://example.invalid/mcp'}}}))
    env = dict(PATH=os.environ['PATH'], HOME=str(home), GPTADMIN_INSTALL_MODE='user', GPTADMIN_HOME=str(home/'app'), GPTADMIN_CONFIG_DIR=str(config))
    cmd = [sys.executable, str(root/'cli.py'), 'setup', '--user', '--silent', '--stage-only', '--role', 'node',
           '--tunnel', 'none', '--no-browser-use', '--computer-use', 'agent-desktop', '--pkg-hub', str(pkg)]
    result = subprocess.run(cmd, env=env, text=True, capture_output=True)
    assert result.returncode == 0, result.stderr
    children = {child['ref']: child for child in json.loads((config/'mcp-supervisor.json').read_text())}
    assert next(child for child in children.values() if child['name'] == 'existing')['url'] == 'https://example.invalid/mcp'
    assert children['agent-desktop']['args'] == ['mcp']
    check_desktop_discovery(home, env)
    check_desktop_repair(home, env, root)


def check_desktop_discovery(home, env):
    with socket.socket() as listener:
        listener.bind(('127.0.0.1', 0))
        port = listener.getsockname()[1]
    settings = dict(line.split('=', 1) for line in (home/'etc/gptadmin.env').read_text().splitlines() if '=' in line)
    token = secrets.token_hex(32)
    settings.update(CTL_TOKEN=token, HUB_PORT=str(port), HB_INTERVAL_S='1', GPTADMIN_AUTO_UPDATE='false')
    node = subprocess.Popen([home/'app/bin/gptadmin-node'], env={**env, **settings}, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    try:
        url = f'http://127.0.0.1:{port}/mcp'
        def call(name, arguments):
            data = json.dumps({'jsonrpc':'2.0', 'id':1, 'method':'tools/call', 'params':{'name':name, 'arguments':arguments}}).encode()
            req = urllib.request.Request(url, data=data, headers={'Authorization':'Bearer '+token, 'Content-Type':'application/json'})
            with urllib.request.urlopen(req, timeout=15) as response:
                return json.load(response)
        rows = []
        for _ in range(30):
            assert node.poll() is None
            try:
                rows = call('discover', {'query':'slots'})['result']['structuredContent']['slots']
                if rows:
                    break
            except (urllib.error.URLError, KeyError):
                pass
            time.sleep(.5)
        assert rows, 'node did not expose a machine'
        target = 'mcp:'+rows[0]['machine']+':agent-desktop'
        schema = json.dumps(call('schema', {'target':target}))
        assert 'desktop_status' in schema, schema
    finally:
        node.terminate()
        node.wait(timeout=20)


def check_desktop_repair(home, env, root):
    registry = home/'etc/mcp-supervisor.json'
    registry.write_text(json.dumps([child for child in json.loads(registry.read_text()) if child['ref'] != 'agent-desktop']))
    with socket.socket() as listener:
        listener.bind(('127.0.0.1', 0))
        port = listener.getsockname()[1]
    token = secrets.token_hex(32)
    env_file = home/'etc/gptadmin.env'
    with env_file.open('a') as stream:
        stream.write(f'\nCTL_TOKEN={token}\nHUB_PORT={port}\n')
    settings = dict(line.split('=', 1) for line in env_file.read_text().splitlines() if '=' in line)
    node = subprocess.Popen([home/'app/bin/gptadmin-node'], env={**env, **settings, 'HB_INTERVAL_S':'1', 'GPTADMIN_AUTO_UPDATE':'false'}, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    try:
        for _ in range(30):
            try:
                req = urllib.request.Request(f'http://127.0.0.1:{port}/admin/api/overview?limit=1', headers={'Authorization':'Bearer '+token})
                with urllib.request.urlopen(req, timeout=1):
                    break
            except urllib.error.URLError:
                time.sleep(.5)
        result = subprocess.run([sys.executable, str(root/'cli.py'), 'mcp', 'install', 'agent-desktop'], env={**env, 'GPTADMIN_AUTH_MODE':'writer'}, capture_output=True, text=True, timeout=60)
        assert result.returncode == 0, result.stderr
        assert any(child['ref'] == 'agent-desktop' for child in json.loads(registry.read_text()))
        provider = home/'app/providers/agent-desktop/agent-desktop'
        provider.rename(provider.with_suffix('.saved'))
        again = subprocess.run([sys.executable, str(root/'cli.py'), 'mcp', 'install', 'agent-desktop'], env={**env, 'GPTADMIN_AUTH_MODE':'writer'}, capture_output=True, text=True, timeout=60)
        assert again.returncode == 0, again.stderr
        assert provider.is_file(), 'explicit repair did not restore the managed executable'
        def call(name, arguments):
            data = json.dumps({'jsonrpc':'2.0', 'id':1, 'method':'tools/call', 'params':{'name':name, 'arguments':arguments}}).encode()
            req = urllib.request.Request(f'http://127.0.0.1:{port}/mcp', data=data, headers={'Authorization':'Bearer '+token, 'Content-Type':'application/json'})
            with urllib.request.urlopen(req, timeout=15) as response:
                return json.load(response)
        rows = call('discover', {'query':'slots'})['result']['structuredContent']['slots']
        target = 'mcp:'+rows[0]['machine']+':agent-desktop'
        assert 'desktop_status' in json.dumps(call('schema', {'target':target}))
        before = registry.read_bytes()
        with env_file.open('a') as stream:
            stream.write('\nGPTADMIN_SLOT_COMPUTER_USE=disabled\n')
        denied = subprocess.run([sys.executable, str(root/'cli.py'), 'mcp', 'install', 'agent-desktop'], env={**env, 'GPTADMIN_AUTH_MODE':'writer'}, capture_output=True, text=True, timeout=60)
        assert denied.returncode != 0 and 'explicitly disabled' in denied.stderr
        assert registry.read_bytes() == before
    finally:
        node.terminate()
        node.wait(timeout=20)


@pytest.mark.skipif(os.environ.get('TEST_SLOT_INSTALL') != '1', reason='downloads pinned providers')
def test_real_slot_packages(tmp_path):
    root = Path(__file__).resolve().parents[1]
    payload = tmp_path / 'package' / 'bin'
    payload.mkdir(parents=True)
    for module, binary, target in [('computer-use-adapter','computer-use-adapter','.'),
                                    ('go-shellmcp','shellmcp','./cmd/shellmcp-go'),
                                    ('go-hub','gptadmin-node','./cmd/gptadmin-node')]:
        subprocess.run(['go','-C',str(root/module),'build','-o',str(payload/binary),target],check=True)
    pkg = tmp_path / 'package.tar.gz'
    with tarfile.open(pkg,'w:gz') as archive:
        archive.add(payload,arcname='bin')
    for role in ('executor','node'):
        home = tmp_path / role
        home.mkdir()
        env = {k:v for k,v in os.environ.items() if k.startswith(('GIT_CONFIG_', 'npm_config_')) or k=='PATH'}
        env.update(HOME=str(home), GPTADMIN_INSTALL_MODE='user', GPTADMIN_HOME=str(home/'app'), GPTADMIN_CONFIG_DIR=str(home/'etc'))
        cmd = [sys.executable,str(root/'cli.py'),'setup','--user','--silent','--stage-only','--role',role,
               '--tunnel','none','--hub-url','https://example.invalid','--pkg-hub',str(pkg),'--pkg-shellmcp',str(pkg)]
        if role=='node':
            cmd.append('--no-computer-use')
        subprocess.run(cmd,env=env,check=True)
        children = {child['ref']:child for child in json.loads((home/'etc/mcp-supervisor.json').read_text())}
        assert set(children)==({'bezbrowser'} if role=='node' else {'bezbrowser','agent-desktop'})
        for child in children.values():
            assert Path(child['command']).is_file()
        browser = children['bezbrowser']
        assert Path(browser['args'][0]).is_file()
        assert (home/'app/providers/bezbrowser/current/extension/manifest.json').is_file()
        if role == 'executor':
            assert 'SHELLMCP_HEARTBEAT=1' in (home/'etc/gptadmin.env').read_text().splitlines()
        check_browser_status(browser, env, home, role)


def check_browser_status(browser, env, home, role):
    # Use only the fresh test instance and a free loopback port.
    path = Path(browser['args'][-1])
    config = json.loads(path.read_text())
    with socket.socket() as listener:
        listener.bind(('127.0.0.1', 0))
        config['port'] = listener.getsockname()[1]
    path.write_text(json.dumps(config))
    command = [browser['command'], *browser['args']]
    daemon = subprocess.Popen([command[0],command[1],'serve',*command[3:]],env=env,stdout=subprocess.DEVNULL)
    try:
        for _ in range(100):
            try:
                with socket.create_connection(('127.0.0.1',config['port']),timeout=.1):
                    break
            except OSError:
                time.sleep(.1)
        assert daemon.poll() is None
        if role == 'node':
            check_installed_node(home,env)
            return
        messages = [('initialize', {'protocolVersion':'2025-11-25','capabilities':{},'clientInfo':{'name':'qa','version':'1'}}),
                    ('notifications/initialized',{}), ('tools/list',{}), ('tools/call',{'name':'browser_status','arguments':{}})]
        proc = subprocess.Popen(command,env=env,stdin=subprocess.PIPE,stdout=subprocess.PIPE,text=True)
        try:
            import select
            for i,(method,params) in enumerate(messages):
                msg = dict(jsonrpc='2.0',method=method,params=params)
                if i != 1:
                    msg['id'] = i
                print(json.dumps(msg),file=proc.stdin,flush=True)
                if i == 1:
                    continue
                assert select.select([proc.stdout],[],[],15)[0], method
                response = json.loads(proc.stdout.readline())
                assert response.get('id') == i and 'result' in response, method
                if i == 2:
                    assert 'browser_status' in [tool['name'] for tool in response['result']['tools']]
                if i == 3:
                    assert not response['result'].get('isError') and response['result']['content']
        finally:
            proc.terminate()
            proc.wait(timeout=10)
    finally:
        daemon.terminate()
        daemon.wait(timeout=10)


def check_installed_node(home, env):
    with socket.socket() as listener:
        listener.bind(('127.0.0.1',0))
        port = listener.getsockname()[1]
    settings = dict(line.split('=',1) for line in (home/'etc/gptadmin.env').read_text().splitlines() if '=' in line)
    token = secrets.token_hex(32)
    settings.update(CTL_TOKEN=token,HUB_PORT=str(port),HB_INTERVAL_S='1',GPTADMIN_AUTO_UPDATE='false')
    node = subprocess.Popen([home/'app/bin/gptadmin-node'],env={**env,**settings},stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL)
    try:
        payload = {'jsonrpc':'2.0','id':1,'method':'tools/call','params':{'name':'discover','arguments':{'query':'slots'}}}
        req = urllib.request.Request(f'http://127.0.0.1:{port}/mcp',data=json.dumps(payload).encode(),headers={'Authorization':'Bearer '+token,'Content-Type':'application/json'})
        rows = []
        probed = False
        for _ in range(30):
            assert node.poll() is None
            try:
                with urllib.request.urlopen(req,timeout=3) as res:
                    rows = json.load(res)['result']['structuredContent']['slots']
                if rows and rows[0]['browser_use']['state']=='protocol_ready':
                    break
                if rows and not probed and rows[0]['browser_use']['state']=='not_probed':
                    target = 'mcp:'+rows[0]['machine']+':bezbrowser'
                    assert target in rows[0]['browser_use']['next']
                    schema = {**payload,'id':2,'params':{'name':'schema','arguments':{'target':target}}}
                    lookup = urllib.request.Request(req.full_url,data=json.dumps(schema).encode(),headers=req.headers)
                    with urllib.request.urlopen(lookup,timeout=15) as result:
                        assert b'browser_status' in result.read()
                    probed = True
            except urllib.error.URLError:
                pass
            time.sleep(.5)
        assert rows and rows[0]['computer_use']['state']=='disabled', rows
        assert 'browser_status' in rows[0]['browser_use'].get('next',''), rows
    finally:
        node.terminate()
        node.wait(timeout=20)
