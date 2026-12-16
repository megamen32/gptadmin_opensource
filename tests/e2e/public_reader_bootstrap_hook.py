"""Exercise the v1247 public wrapper on a disposable offline systemd guest."""
import hashlib
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import urllib.request


def sha(path):
    return hashlib.sha256(path.read_bytes()).hexdigest()


def run_case(wrapper, candidate, release_installer, package, hook, mode):
    with tempfile.TemporaryDirectory(dir=Path.home(), prefix='.qa-bootstrap-') as directory:
        root = Path(directory)
        home, commands = Path.home(), root / 'commands'
        commands.mkdir()
        curl = commands / 'curl'
        curl.write_text('''#!/bin/bash
case "$*" in
  *releases.atom*) echo '<link href="https://github.com/megamen32/gptadmin_opensource/releases/tag/v1247"/>' ;;
  */deploy/install.sh*) cat "$RELEASE_INSTALLER" ;;
  *reader/1d4ef1b9/cli.py*) while [[ $# -gt 0 ]]; do if [[ "$1" = -o ]]; then cp "$CANDIDATE" "$2"; exit; fi; shift; done; exit 1 ;;
  *bezhook-linux-amd64*)
    echo hook-request >> "$EVENTS"
    while [[ $# -gt 0 ]]; do
      if [[ "$1" = -o ]]; then
        if [[ "$HOOK_MODE" = fail ]]; then exit 42; fi
        if [[ "$HOOK_MODE" = interrupt ]]; then echo partial > "$2"; kill -KILL "$PPID"; exit 1; fi
        cp "$HOOK_ASSET" "$2"; exit
      fi
      shift
    done
    exit 1 ;;
  *127.0.0.1:*) exec /usr/bin/curl "$@" ;;
  *) echo "unexpected curl request" >&2; exit 43 ;;
esac
''')
        curl.chmod(0o755)
        cli = root / 'bin/gptadmin'
        cli.parent.mkdir(parents=True)
        installed_hook = cli.parent / 'bezhook'
        if mode == 'existing':
            shutil.copyfile('/bin/echo', installed_hook)
            installed_hook.chmod(0o755)
            original = sha(installed_hook)
        if mode in ('fail', 'interrupt'):
            settings = root / 'config/gptadmin.env'
            settings.parent.mkdir(parents=True)
            settings.write_text('FRP_READER=1\nFRP_ENABLE=false\n')
        env = dict(os.environ, HOME=str(home), PATH=f'{commands}:/usr/bin:/bin',
                   GPTADMIN_USER_HOME=str(home), GPTADMIN_INSTALL_MODE='user',
                   GPTADMIN_INSTALL_SILENT='1', GPTADMIN_INSTALL_ACTION='setup', GPTADMIN_SETUP_TUNNEL='none',
                   GPTADMIN_INSTALL_ROLE='node',
                   GPTADMIN_SETUP_GREPMESH='0', GPTADMIN_CLI_PATH=str(cli),
                   GPTADMIN_CONFIG_DIR=str(root / 'config'), GPTADMIN_HOME=str(root / 'install'),
                   PKG_ALL_URL=str(package), PKG_HUB_URL=str(package), PKG_SHELLMCP_URL=str(package),
                   RELEASE_INSTALLER=str(release_installer), CANDIDATE=str(candidate), HOOK_ASSET=str(hook),
                   HOOK_MODE=mode, EVENTS=str(root / 'events'))
        def execute():
            return subprocess.run(['bash', str(wrapper)], env=env, capture_output=True, timeout=90)
        first = execute()
        assert cli.is_file() and sha(cli) == sha(candidate), (first.stdout[-800:], first.stderr[-800:])
        if mode in ('fail', 'interrupt'):
            assert first.returncode and not installed_hook.exists(), (first.stdout[-800:], first.stderr[-800:])
            env['HOOK_MODE'] = 'success'
            first = execute()
        assert first.returncode == 0, (first.stdout[-1200:], first.stderr[-1200:])
        assert sha(cli) == sha(candidate), 'bootstrap did not retain the candidate CLI'
        assert installed_hook.is_file()
        assert sha(installed_hook) == (original if mode == 'existing' else sha(hook))
        with urllib.request.urlopen('http://127.0.0.1:9001/version', timeout=5) as response:
            version = json.load(response)
        assert version.get('ok') is True and version.get('name') in ('gptadmin_hub', 'gptadmin-go-hub'), version
        pid = int(subprocess.check_output(['systemctl', '--user', 'show', '-p', 'MainPID', '--value',
                                           'gptadmin-hub.service'], text=True).strip())
        assert pid > 0 and os.path.samefile(f'/proc/{pid}/exe', root / 'install/bin/gptadmin-node')
        if mode != 'existing':
            executed = subprocess.run([str(installed_hook), '--version'], capture_output=True, text=True, timeout=10)
            assert executed.returncode == 0 and 'bezhook' in executed.stdout.lower(), executed.stderr
        events = (root / 'events').read_text() if (root / 'events').exists() else ''
        assert bool(events) == (mode != 'existing')
        print(f'QA: public bootstrap {mode}, real Hub HTTP/PID and installed Hook verified', flush=True)
        subprocess.run(['systemctl', '--user', 'stop', 'gptadmin-auto-update.timer', 'gptadmin-hub.service'],
                       capture_output=True, check=False)


if __name__ == '__main__':
    if len(sys.argv) != 6:
        raise SystemExit('usage: script WRAPPER CANDIDATE RELEASE_INSTALLER PACKAGE HOOK')
    if not Path('/run/reader-qa').is_file() or os.geteuid() == 0:
        raise SystemExit('requires the unprivileged user in a disposable systemd guest')
    if (Path.home() / '.config/systemd/user/gptadmin-hub.service').exists():
        raise SystemExit('requires a clean disposable systemd user')
    paths = [Path(value).resolve(strict=True) for value in sys.argv[1:]]
    assert sha(paths[4]) == 'b31f48bc6933feb6eaf01049501c49b17a962f571816652b063e806b1d5dfd6d'
    try:
        for case in ('success', 'existing', 'fail', 'interrupt'):
            run_case(*paths, case)
    finally:
        subprocess.run(['systemctl', '--user', 'stop', 'gptadmin-auto-update.timer', 'gptadmin-hub.service'],
                       capture_output=True, check=False)
