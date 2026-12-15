"""Exercise the deployment command against a private Git repo and loopback service."""
import json
import os
from pathlib import Path
import shutil
import signal
import socket
import subprocess

import pytest


@pytest.mark.skipif(not shutil.which('bun'), reason='Bun required for website deployment')
def test_pinned_website_deploy(tmp_path):
    source = Path(__file__).resolve().parents[1] / 'scripts'
    tools = tmp_path / 'scripts'
    tools.mkdir()
    for name in ('update-website.sh', 'gptadmin_node_manage.py'):
        shutil.copy(source / name, tools)
    site = tmp_path / 'website'
    site.mkdir()
    docs = tmp_path / 'docs'
    docs.mkdir()
    (docs / 'Home.md').write_text('pinned')
    (tools / 'docs-manifest.json').write_text('["Home.md"]')
    (site / 'dep').mkdir()
    (site / 'dep/package.json').write_text('{"name":"dep","version":"1.0.0"}')
    (site / 'package.json').write_text(json.dumps({'name': 'qa', 'dependencies': {'dep': 'file:./dep'}, 'scripts': {'build': 'bash build.sh'}}))
    subprocess.run(['bun', 'install', '--lockfile-only'], cwd=site, check=True)
    (site / 'build.sh').write_text('''set -eu
test "$(cat ../docs/Home.md)" = pinned
test "$(cat ../scripts/docs-manifest.json)" = '["Home.md"]'
test ! -e wip
test -f node_modules/dep/package.json
mkdir -p .next/standalone/public
cp server.js .next/standalone/
''')
    (site / 'server.js').write_text('''Bun.serve({hostname:'127.0.0.1',port:+process.env.PORT,
 fetch(req){return new Response(new URL(req.url).pathname==='/'?'pinned':Bun.file(import.meta.dir+'/public/site-revision.txt'))}})''')

    def git(*args):
        return subprocess.check_output(['git', '-c', 'user.name=QA', '-c', 'user.email=qa@example.test', *args], cwd=tmp_path, text=True).strip()

    git('init', '-q')
    git('add', '.')
    git('commit', '-qm', 'good')
    good = git('rev-parse', 'HEAD')
    (site / 'build.sh').write_text('echo intentional-failure; exit 42')
    git('commit', '-qam', 'bad')
    bad = git('rev-parse', 'HEAD')
    (docs / 'Home.md').write_text('uncommitted')
    (site / 'wip').write_text('keep')
    live = tmp_path / 'consumer'
    active = live / '.next/standalone'
    active.mkdir(parents=True)
    (active / 'server.js').write_text('Bun.serve({hostname:"127.0.0.1",port:+process.env.PORT,fetch(){return new Response("previous")}})')
    with socket.socket() as sock:
        sock.bind(('127.0.0.1', 0))
        port = str(sock.getsockname()[1])
    helpers = tmp_path / 'bin'
    helpers.mkdir()
    for name, body in {
        'git': 'if [ "$1" = pull ]; then echo forbidden-pull; exit 91; fi\nexec '+shutil.which('git')+' "$@"',
        'sudo': 'test "$1" = systemctl || exit 92; exec "$@"',
        'systemctl': '''case "$*" in
          *WorkingDirectory*) echo "$LIVE";;
          *Environment*) echo "PORT=$PORT";;
          'restart gptadminwebsite-next.service')
            if test -f "$LIVE/fail"; then rm "$LIVE/fail"; exit 1; fi
            if test -f "$LIVE/pid"; then kill "$(cat "$LIVE/pid")"; fi
            bun "$LIVE/.next/standalone/server.js" </dev/null >"$LIVE/log" 2>&1 & echo $! >"$LIVE/pid";;
          'is-active --quiet gptadminwebsite-next.service') kill -0 "$(cat "$LIVE/pid")";;
          *) exit 93;; esac''',
    }.items():
        (helpers / name).write_text('#!/bin/bash\nset -eu\n' + body)
        (helpers / name).chmod(0o755)
    env = dict(os.environ, PATH=f'{helpers}:{os.environ["PATH"]}', LIVE=str(live), PORT=port,
               XDG_STATE_HOME=str(tmp_path / 'state'), TMPDIR=str(tmp_path))

    def run(action, sha):
        return subprocess.run([tools / 'update-website.sh', action, sha], cwd=tmp_path, env=env,
                              capture_output=True, text=True, timeout=45)

    try:
        result = run('promote', bad)
        assert result.returncode and 'intentional-failure' in result.stdout, result
        assert not (live / 'pid').exists() and 'previous' in (active / 'server.js').read_text()
        result = run('check', good)
        assert result.returncode == 0 and not (live / 'pid').exists(), result
        (live / 'fail').touch()
        assert run('promote', good).returncode != 0
        assert (live / 'pid').exists() and 'previous' in (active / 'server.js').read_text()
        result = run('promote', good)
        assert result.returncode == 0, result
        assert (active / 'public/site-revision.txt').read_text().strip() == good
        assert run('rollback', bad).returncode != 0
        assert run('rollback', good).returncode == 0
        assert 'previous' in (active / 'server.js').read_text()
        assert (docs / 'Home.md').read_text() == 'uncommitted' and (site / 'wip').read_text() == 'keep'
        assert git('rev-parse', 'HEAD') == bad
    finally:
        if (live / 'pid').exists():
            os.kill(int((live / 'pid').read_text()), signal.SIGTERM)
