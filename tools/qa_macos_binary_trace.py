import hashlib
import json
import os
import pathlib
import re
import shutil
import subprocess
import tarfile
import tempfile
import time
import urllib.request

base = 'https://github.com/megamen32/gptadmin_opensource/releases/download/v1248/'
tmp = pathlib.Path(os.environ['RUNNER_TEMP'])
evidence = tmp / 'trace-evidence'
evidence.mkdir()
out = (evidence / 'trace.txt').open('w', buffering=1)


def record(*args):
    print(*args, file=out, flush=True)
    print(*args, flush=True)


def digest(path):
    return hashlib.sha256(path.read_bytes()).hexdigest()


def download(url, path):
    with urllib.request.urlopen(url, timeout=120) as response, path.open('wb') as target:
        shutil.copyfileobj(response, target)


record('sw_vers:', subprocess.check_output(['sw_vers'], text=True).strip().replace('\n', '; '))
record('uname -m:', subprocess.check_output(['uname', '-m'], text=True).strip())
matrix_file = tmp / 'matrix.json'
download(base + 'gptadmin-release-matrix.json', matrix_file)
matrix = json.loads(matrix_file.read_bytes())
name = 'gptadmin-macos-x64-full.tar.gz'
item = next(x for x in matrix['artifacts'] if x['file'] == name)
assert matrix['build_version'] == 1248 and item['arch'] == 'x64'
archive = tmp / name
download(base + name, archive)
actual = digest(archive)
record('release matrix sha256:', digest(matrix_file))
record('published asset:', base + name)
record('archive sha256:', actual, 'published sha256:', item['sha256'])
assert actual == item['sha256'] and archive.stat().st_size == item['size']
with tarfile.open(archive, 'r:gz') as tar:
    members = [x for x in tar.getmembers() if x.isfile() and x.name.lstrip('./') == 'bin/gptadmin-node']
    assert len(members) == 1
    payload = tar.extractfile(members[0]).read()
record('archive payload bin/gptadmin-node sha256:', hashlib.sha256(payload).hexdigest())

installed = pathlib.Path.home() / '.local/share/gptadmin/bin/gptadmin-node'
private_log = tmp / 'installer-private.log'
observations = []
last = None
with private_log.open('wb') as log:
    p = subprocess.Popen('curl -s https://became.bezrabotnyi.com/install.sh | bash', shell=True, executable='/bin/bash', stdout=log, stderr=subprocess.STDOUT)
    while p.poll() is None:
        try:
            a = installed.stat()
            key = (a.st_ino, a.st_size, a.st_mtime_ns)
            if key != last:
                data = installed.read_bytes()
                b = installed.stat()
                if key == (b.st_ino, b.st_size, b.st_mtime_ns):
                    h = hashlib.sha256(data).hexdigest()
                    observations.append(h)
                    record('observed installed stable sha256:', h)
                    last = key
        except FileNotFoundError:
            pass
        time.sleep(0.025)
record('exact public install exit:', p.returncode)
assert p.returncode == 0
logtext = private_log.read_text(errors='replace')
urls = sorted(set(re.findall(r'https://github\.com/megamen32/gptadmin_opensource/releases/download/v1248/[A-Za-z0-9._-]+', logtext)))
for url in urls:
    record('installer referenced asset:', url)
assert base + name in urls, 'expected asset not observed in installer output'
record('installed final sha256:', digest(installed))
record('observed snapshots:', len(observations))

# Replay exactly the installer's copy, xattr removal, and ad-hoc signing,
# using the same basename as the installed executable.
replay_dir = pathlib.Path(tempfile.mkdtemp(dir=tmp))
replay = replay_dir / 'gptadmin-node'
replay.write_bytes(payload)
replay.chmod(0o755)
record('replay after copy sha256:', digest(replay))
xattr = subprocess.run(['/usr/bin/xattr', '-cr', str(replay)], capture_output=True)
record('replay xattr exit:', xattr.returncode, 'sha256:', digest(replay))
sign = subprocess.run(['/usr/bin/codesign', '--force', '--sign', '-', str(replay)], capture_output=True)
record('replay codesign exit:', sign.returncode, 'sha256:', digest(replay))
assert xattr.returncode == 0 and sign.returncode == 0
record('replay signed equals installed:', digest(replay) == digest(installed))

uid = os.getuid()
launch = subprocess.check_output(['launchctl', 'print', f'gui/{uid}/com.gptadmin.hub'], text=True)
pid_match = re.search(r'^\s*pid = (\d+)', launch, re.M)
assert pid_match and 'state = running' in launch
pid = pid_match.group(1)
lsof = subprocess.check_output(['lsof', '-a', '-p', pid, '-d', 'txt', '-Fn'], text=True)
paths = [pathlib.Path(x[1:]) for x in lsof.splitlines() if x.startswith('n/')]
running = [x for x in paths if x.name == 'gptadmin-node']
assert running, 'running executable path not found in launchd PID lsof'
record('launchd node executable:', str(running[0]).replace(str(pathlib.Path.home()), 'HOME'))
record('launchd executable sha256:', digest(running[0]))
assert digest(running[0]) == digest(installed)
record('version endpoint:', urllib.request.urlopen('http://127.0.0.1:9001/version', timeout=10).read().decode())
