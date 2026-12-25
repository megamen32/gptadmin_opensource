#!/usr/bin/env python3
"""Bez Hands Full lifecycle manager: install, status, update, rollback, uninstall, grant, join, site-upgrade.

Portable, stdlib-only. Dispatched by the CLI as `bezhands full ...`.
Layout: /opt/gptadmin-node/versions/<git_commit>-<n>/ + atomic `current` symlink,
state /var/lib/gptadmin-node/<name>/, config /etc/gptadmin-node/<name>/,
systemd template unit gptadmin-node@.service (instance gptadmin-node@<name>).
Exit codes: 0 ok, 2 usage, 3 preflight, 4 runtime.
"""
from __future__ import annotations

import argparse
import ctypes
import errno
import fcntl
from contextlib import contextmanager
import threading
import hashlib
from http.client import HTTPException
import ipaddress
import importlib
import json
import os
from pathlib import Path
import platform as platform_module
import pwd
import re
import secrets
import select
import signal
import shutil
import socket
import stat
import string
import subprocess
import sys
import tarfile
import tempfile
import time
import urllib.error
import urllib.parse
import urllib.request
from datetime import datetime, timezone
from enum import Enum

PACKAGE_SCHEMA = 'gptadmin.node-package/v1'
IDENTITY_SCHEMA = 'gptadmin.node-identity/v1'
SHELLMCP_PACKAGE_FILE = 'bin/shellmcp'
BRIDGE_PACKAGE_FILE = 'bin/gptadmin-mcp-bridge'
PROXY_ROUTE_PACKAGE_FILE = 'systemd/gptadmin-proxy-route-relay02.service'
REQUIRED_PACKAGE_FILES = ('bin/gptadmin-node', SHELLMCP_PACKAGE_FILE, BRIDGE_PACKAGE_FILE)
ORDERED_PACKAGE_FILES = frozenset(('bin/meshd', 'bin/mesh-node', 'bin/mesh-roster'))
FIXED_PACKAGE_FILES = frozenset((*REQUIRED_PACKAGE_FILES, 'cli.py',
    'scripts/gptadmin_node_manage.py', 'scripts/gptadmin_node_probe.py',
    'scripts/gptadmin_dns_sweb.py', 'scripts/gptadmin_node_autoupdate.py',
    'public/secret-input/index.html'))
ADMIN_UI_INDEX = 'public/admin/index.html'
ADMIN_UI_ASSET_RE = re.compile(r'public/admin/assets/[A-Za-z0-9][A-Za-z0-9._-]*\.(?:js|css)\Z')
HELPER_INSTALL_DIR = Path('/usr/local/lib/gptadmin')
SHELLMCP_SERVICE = 'gptadmin-shellmcp-go.service'
SHELLMCP_LEGACY_BINARY = Path('/opt/gptadmin/bin/shellmcp')
SHELLMCP_ENV_FILE = Path('/etc/gptadmin/go-shellmcp.env')
SHELLMCP_PROXY_SERVICE_DROPIN_NAME = '80-gptadmin-node-package.conf'
SHELLMCP_PROXY_SERVICE_DROPIN_TEXT = '''[Service]
ExecStart=
ExecStart=/opt/gptadmin-shellmcp/current/bin/shellmcp
'''
PROXY_ROUTE_SERVICE = 'gptadmin-proxy-route-relay02.service'
PROXY_ROUTE_UNIT_TEXT_REQUIRED = 'User=admin'
# The public mirror renames the fixed route and service account.
# Validate either exact distribution, never arbitrary systemd units.
PROXY_ROUTE_PACKAGE_VARIANTS = {
    PROXY_ROUTE_PACKAGE_FILE: PROXY_ROUTE_UNIT_TEXT_REQUIRED,
    'systemd/gptadmin-proxy-route-relay02.service': 'User=admin',
}
DISK_FLOOR_BYTES = 500 * 1024 * 1024
MAX_NODE_RELEASES = 5
HEALTH_TIMEOUT_SECS = 30.0
DRAIN_POLL_INTERVAL_SECS = 2.0
HTTP_CALL_TIMEOUT_SECS = 5.0
# Drain snapshots may wait behind durable task-store commits on a busy Hub.
DRAIN_HTTP_TIMEOUT_SECS = 20.0
JOIN_HTTP_TIMEOUT_SECS = 15.0
# A relay join can await the bounded publish and provider readback.
JOIN_REGISTRATION_TIMEOUT_SECS = 100.0
SOCKET_STOP_TIMEOUT_SECS = 120.0
SOCKET_START_TIMEOUT_SECS = 45.0
ELF_MAGIC = b'\x7fELF'
DEFAULT_BIND = ('127.0.0.1', 9001)
DRAIN_ENDPOINT = '/admin/api/node/drain'
HANDOFF_ENDPOINT = '/admin/api/node/handoff'
JOIN_ENDPOINT = '/admin/api/nodes/join'
GRANT_ENDPOINT = '/admin/api/nodes/grant'
NODES_ENDPOINT = '/admin/api/nodes'
NODE_CAPABILITIES = ['ingress', 'executor', 'replica']
DEFAULT_BIND_TEXT = f'{DEFAULT_BIND[0]}:{DEFAULT_BIND[1]}'
AUTOUPDATE_CONFIG = Path('/etc/gptadmin-node/autoupdate.json')
AUTOUPDATE_SCRIPT = Path('/usr/local/lib/gptadmin/gptadmin_node_autoupdate.py')
AUTOUPDATE_MANAGER = Path('/usr/local/lib/gptadmin/gptadmin_node_manage.py')
AUTOUPDATE_PROBE = Path('/usr/local/lib/gptadmin/gptadmin_node_probe.py')
AUTOUPDATE_SERVICE = 'gptadmin-node-autoupdate.service'
AUTOUPDATE_TIMER = 'gptadmin-node-autoupdate.timer'
AUTOUPDATE_SERVICE_TIMEOUT_SECS = 2400
AUTOUPDATE_SERVICE_PATH = Path('/etc/systemd/system') / AUTOUPDATE_SERVICE
AUTOUPDATE_TIMER_PATH = Path('/etc/systemd/system') / AUTOUPDATE_TIMER
AUTOUPDATE_SERVICE_TEXT = f'''[Unit]
Description=Verified public Bez Hands Full package update
After=network-online.target
Wants=network-online.target

[Service]
Type=oneshot
ExecStart=/usr/bin/python3 /usr/local/lib/gptadmin/gptadmin_node_autoupdate.py
TimeoutStartSec={AUTOUPDATE_SERVICE_TIMEOUT_SECS}
MemoryHigh=512M
MemoryMax=768M
MemorySwapMax=0
CPUQuota=100%
TasksMax=64
IOWeight=100
UMask=0077
Environment=GOMAXPROCS=1
Environment=PYTHONDONTWRITEBYTECODE=1
PrivateTmp=true
ProtectHome=read-only
ReadWritePaths=/usr/local/lib/gptadmin
ReadWritePaths=-/etc/systemd/system/gptadmin-hub.service.d
ProtectSystem=full
'''
AUTOUPDATE_TIMER_TEXT = '''[Unit]
Description=Periodic public Bez Hands Full updates

[Timer]
OnCalendar=*-*-* *:0/10:00
RandomizedDelaySec=30s
Persistent=true

[Install]
WantedBy=timers.target
'''
PRIMARY_ENV_FILE = Path('/etc/gptadmin/nodes/primary.env')
PRIMARY_BASE_ENV_FILE = Path('/etc/gptadmin/gptadmin.env')
PRIMARY_BINARY = Path('/opt/gptadmin/bin/gptadmin-node')
PRIMARY_SERVICE = 'gptadmin-hub.service'
PRIMARY_DROPIN = Path('/etc/systemd/system/gptadmin-hub.service.d/zzzzzz-node-autoupdate.conf')
PRIMARY_SOCKET_DROPIN = Path('/etc/systemd/system/gptadmin-hub.service.d/zzzzzz-primary-socket.conf')
PRIMARY_SOCKET_UNIT = 'gptadmin-hub.socket'
SOCKET_UNIT_PATH = Path('/etc/systemd/system') / PRIMARY_SOCKET_UNIT
RELEASE_RECEIPT_SCHEMA = 'gptadmin.node-release/v1'
PRIMARY_SOCKET_UNIT_TEXT = '''[Unit]
Description=Canonical Bez Hands Server primary listener

[Socket]
Service=gptadmin-hub.service
ListenStream=127.0.0.1:9001
Backlog=4096
NoDelay=true

[Install]
WantedBy=sockets.target
'''


class ReleasePhase(str, Enum):
    STAGED = 'staged'
    CANARY = 'canary'
    HANDOFF = 'handoff'
    SWITCHING = 'switching'
    STARTING = 'starting'
    COMMITTED = 'committed'
    ROLLED_BACK = 'rolled-back'
    MANUAL_REQUIRED = 'manual-required'

EX_OK, EX_USAGE, EX_PREFLIGHT, EX_RUNTIME = 0, 2, 3, 4

# Exact key order of the generated systemd EnvironmentFile.
ENV_KEY_ORDER = (
    'SHELL_TOKEN',
    'CTL_TOKEN',
    'ADMIN_PASSWORD',  # legacy local admin line; present only when explicitly provided
    'GPTADMIN_HUB_HOST',
    'GPTADMIN_HUB_PORT',
    'GPTADMIN_ROOT',
    'GPTADMIN_CONFIG_DIR',
    'GPTADMIN_ENV_FILE',
    'PUBLIC_ORIGIN',
    'GPTADMIN_LEGACY_PUBLIC_ORIGINS',
    'GPTADMIN_NODE_PUBLIC_URL',
    'GPTADMIN_AUTH_MODE',
    'SHELL_NAME',
    'SHELL_IDENTITY_DIR',
    'SHELL_SPOOL_DIR',
    'SHELL_OUTBOX_DIR',
    'SHELL_DEFAULT_USER',
    'SHELL_DEFAULT_CWD',
    'SHELL_DEFAULT_HOME',
    'SHELLMCP_SELF_REPAIR_DISABLE',
    'ROOTD_AUTO_UPDATE',
    'SHELL_SERVICE_NAME',
    'ROOTD_SERVICE_NAME',
    'GPTADMIN_NODE_IDENTITY',
    'GPTADMIN_NODE_SEED',
    'GPTADMIN_NODE_PEERS',
    'GPTADMIN_AUTH_SOURCE_ID',
)


class UsageError(RuntimeError):
    """Invalid operator input; maps to exit code 2."""


class PreflightError(RuntimeError):
    """Fail-closed pre-install/update check; maps to exit code 3."""


class PlannedReaderIncompatibility(PreflightError):
    """No known safe ordered reader handoff for this installed topology."""

    def diagnostic(self) -> dict:
        return {
            "ok": False,
            "code": "planned_reader_history_fence_unverified",
            "phase": "preflight",
            "state_changed": False,
            "message": str(self),
            "required": "verified independent receipt read or complete write-only admission fence",
        }


class RuntimeFailure(RuntimeError):
    """Operation failed after it started; maps to exit code 4."""


class UpdateDeadlineExceeded(RuntimeFailure):
    """The bounded update expired; retry is safe only after verified rollback."""


class UpdateInterrupted(RuntimeFailure):
    """An explicit cancellation must propagate through advisory probes."""


class UpdateBudget:
    """Catchable operation deadline with a separate finite rollback allowance."""
    def __init__(self, seconds):
        if seconds is not None and not 1 <= seconds <= 180:
            raise UsageError('operation deadline must be between 1 and 180 seconds')
        self.seconds = seconds
        self.cleaning = False

    def __enter__(self):
        self.previous_interrupts = {sig: signal.getsignal(sig) for sig in (signal.SIGTERM, signal.SIGINT)}
        for sig in self.previous_interrupts:
            signal.signal(sig, self.interrupted)
        if self.seconds is not None:
            self.previous = signal.getsignal(signal.SIGALRM)
            signal.signal(signal.SIGALRM, self.expired)
            signal.setitimer(signal.ITIMER_REAL, self.seconds)
        return self

    @staticmethod
    def expired(signum, frame):
        raise UpdateDeadlineExceeded('native Full update deadline; rollback required')

    @staticmethod
    def interrupted(signum, frame):
        raise UpdateInterrupted(f'Full update interrupted by {signal.Signals(signum).name}; rollback required')

    def cleanup(self):
        # Preserve the rollback/cancel attempt if the caller sends the same
        # interrupt again while waiting for cleanup.
        for sig in self.previous_interrupts:
            signal.signal(sig, signal.SIG_IGN)
        if self.seconds is not None and not self.cleaning:
            self.cleaning = True
            signal.setitimer(signal.ITIMER_REAL, 80)

    def __exit__(self, *_):
        if self.seconds is not None:
            signal.setitimer(signal.ITIMER_REAL, 0)
            signal.signal(signal.SIGALRM, self.previous)
        for sig, previous in self.previous_interrupts.items():
            signal.signal(sig, previous)


def fail(message: str, code: int) -> 'NoReturn':  # type: ignore[valid-type]
    print(f'gptadmin-node-manage: {message}', file=sys.stderr)
    sys.exit(code)


def utc_now_iso() -> str:
    return datetime.now(timezone.utc).replace(microsecond=0).isoformat().replace('+00:00', 'Z')


# ---------------------------------------------------------------------------
# Paths (injectable so the local logic is testable in temp directories)
# ---------------------------------------------------------------------------


class Layout:
    """Filesystem roots of the Full lifecycle. Tests pass temp directories."""

    def __init__(self, opt_root=Path('/opt/gptadmin-node'),
                 state_root=Path('/var/lib/gptadmin-node'),
                 config_root=Path('/etc/gptadmin-node'),
                 unit_path=Path('/etc/systemd/system/gptadmin-node@.service'),
                 shellmcp_opt_root=Path('/opt/gptadmin-shellmcp'),
                 shellmcp_service_dropin=Path('/etc/systemd/system/gptadmin-shellmcp-go.service.d') / SHELLMCP_PROXY_SERVICE_DROPIN_NAME,
                 shellmcp_env_file=SHELLMCP_ENV_FILE,
                 shellmcp_proc_root=Path('/proc'),
                 proxy_route_unit_path=Path('/etc/systemd/system') / PROXY_ROUTE_SERVICE,
                 proxy_route_state_file=Path('/var/lib/gptadmin-node/proxy-route-relay02-package.json')):
        self.opt_root = Path(opt_root)
        self.state_root = Path(state_root)
        self.config_root = Path(config_root)
        self.unit_path = Path(unit_path)
        self.shellmcp_opt_root = Path(shellmcp_opt_root)
        self.shellmcp_service_dropin = Path(shellmcp_service_dropin)
        self.shellmcp_env_file = Path(shellmcp_env_file)
        self.shellmcp_proc_root = Path(shellmcp_proc_root)
        self.proxy_route_unit_path = Path(proxy_route_unit_path)
        self.proxy_route_state_file = Path(proxy_route_state_file)

    def versions_root(self) -> Path:
        return self.opt_root / 'versions'

    def current_link(self) -> Path:
        return self.opt_root / 'current'

    def previous_link(self) -> Path:
        return self.opt_root / 'previous'

    def release_receipt(self, name: str = 'primary') -> Path:
        return self.state(name) / 'release-receipt.json'

    def shellmcp_versions_root(self) -> Path:
        return self.shellmcp_opt_root / 'versions'

    def shellmcp_current_link(self) -> Path:
        return self.shellmcp_opt_root / 'current'

    def state(self, name: str) -> Path:
        return self.state_root / name

    def identity_file(self, name: str) -> Path:
        return self.state(name) / 'node-identity.json'

    def spool_dir(self, name: str) -> Path:
        return self.state(name) / 'spool'

    def outbox_dir(self, name: str) -> Path:
        return self.spool_dir(name) / 'outbox'

    def config(self, name: str) -> Path:
        return self.config_root / name

    def env_file(self, name: str) -> Path:
        return self.config(name) / 'gptadmin.env'

    def owner_credential(self, name: str) -> Path:
        return self.config(name) / 'owner.credential'

    def unit_instance(self, name: str) -> str:
        if name == 'primary':
            return 'gptadmin-hub.service'
        return f'gptadmin-node@{name}.service'


DEFAULT_LAYOUT = Layout()


# ---------------------------------------------------------------------------
# Small shared helpers
# ---------------------------------------------------------------------------


class Runner:
    """Process boundary for systemctl; replaced only by real callers, never faked in tests."""

    def run(self, argv, timeout=None):
        return subprocess.run(argv, capture_output=True, text=True, check=False, timeout=timeout)


def systemctl(runner: Runner, *args: str, check: bool = True, timeout: float = 45):
    try:
        result = runner.run(['systemctl', *args], timeout=timeout)
    except subprocess.TimeoutExpired:
        raise RuntimeFailure('systemctl operation exceeded its finite deadline') from None
    if check and result.returncode != 0:
        detail = (result.stderr or result.stdout or '').strip().splitlines()
        raise RuntimeFailure(
            f"systemctl {' '.join(args)} failed (rc={result.returncode}): {detail[-1] if detail else 'no output'}")
    return result


def atomic_write(path: Path, contents: str | bytes, mode: int) -> None:
    """Write file contents atomically with the requested permission bits."""
    path.parent.mkdir(parents=True, exist_ok=True)
    tmp = path.with_name(f'{path.name}.new-{os.getpid()}')
    fd = os.open(tmp, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, mode)
    with os.fdopen(fd, 'wb') as handle:
        handle.write(contents.encode('utf-8') if isinstance(contents, str) else contents)
    os.chmod(tmp, mode)
    os.replace(tmp, path)


def write_secret_file(path: Path, secret: str) -> None:
    atomic_write(path, secret + '\n', 0o600)


def http_json(method: str, url: str, *, token: str | None = None, body=None,
              timeout: float = HTTP_CALL_TIMEOUT_SECS, allow_redirects: bool = True):
    """One real HTTP request. Returns (status, parsed JSON or None). Connection errors raise."""
    headers = {'Accept': 'application/json'}
    if token:
        headers['Authorization'] = 'Bearer ' + token
    data = None
    if body is not None:
        data = json.dumps(body).encode()
        headers['Content-Type'] = 'application/json'
        # urllib omits Content-Length on some proxies; nginx will not deliver the
        # body without it. Setting it explicitly keeps the request body intact.
        headers['Content-Length'] = str(len(data))
    request = urllib.request.Request(url, data=data, headers=headers, method=method)
    handlers = [urllib.request.ProxyHandler({})]
    if not allow_redirects:
        class DenyRedirect(urllib.request.HTTPRedirectHandler):
            def redirect_request(self, *args, **kwargs):
                return None
        handlers.append(DenyRedirect())
    opener = urllib.request.build_opener(*handlers)
    try:
        with opener.open(request, timeout=timeout) as response:
            status, raw = response.status, response.read(4 * 1024 * 1024 + 1)
    except urllib.error.HTTPError as error:
        status = error.code
        try:
            raw = error.read(4 * 1024 * 1024 + 1)
        except Exception:
            raw = b''
    payload = None
    if raw:
        try:
            payload = json.loads(raw)
        except ValueError:
            payload = None
    return status, payload


def parse_build_version(value) -> int | None:
    """Normalize the Hub's JSON integer or decimal-string build version."""
    if type(value) is int:
        build = value
    elif isinstance(value, str) and re.fullmatch(r'[1-9][0-9]{0,8}', value):
        build = int(value)
    else:
        return None
    return build if 1 <= build <= 999_999_999 else None


def validate_name(name: str) -> None:
    allowed = set(string.ascii_letters + string.digits + '_-.')
    if not name or len(name) > 64 or name[0] not in string.ascii_letters + string.digits \
            or not set(name) <= allowed:
        raise UsageError(f'invalid node name {name!r}; use letters, digits, ".", "_" or "-"')


def parse_bind(text: str | None) -> tuple[str, int]:
    if text is None:
        return DEFAULT_BIND
    match = re.fullmatch(r'(\S+):(\d{1,5})', text.strip())
    if not match:
        raise UsageError(f'--bind must be HOST:PORT, got {text!r}')
    port = int(match.group(2))
    if not 1 <= port <= 65535:
        raise UsageError(f'--bind port out of range: {port}')
    return match.group(1), port


def validate_origin(text: str, label: str) -> str:
    parsed = urllib.parse.urlsplit(text)
    if parsed.scheme not in ('http', 'https') or not parsed.hostname or parsed.username \
            or parsed.password or parsed.query or parsed.fragment or parsed.path not in ('', '/'):
        raise UsageError(f'{label} must be an origin (scheme://host[:port]) without credentials, query or path')
    return text.rstrip('/')


def validate_node_public_url(text: str) -> str:
    value = validate_origin(text, '--node-public-url')
    if urllib.parse.urlsplit(value).scheme != 'https':
        raise UsageError('--node-public-url must use HTTPS')
    return value


def validate_legacy_public_origins(text: str) -> str:
    if not text.strip():
        return ''
    origins = []
    for item in text.split(','):
        origin = validate_origin(item.strip(), '--legacy-public-origins')
        parsed = urllib.parse.urlsplit(origin)
        if parsed.scheme != 'https':
            raise UsageError('--legacy-public-origins must contain HTTPS origins')
        try:
            parsed.port
        except ValueError:
            raise UsageError('--legacy-public-origins contains an invalid port') from None
        if origin not in origins:
            origins.append(origin)
    return ','.join(origins)


def read_join_grant_stdin() -> str:
    """Read exactly one bounded single-use hex grant without putting it in argv."""
    line = sys.stdin.readline(130)
    if not line.endswith('\n') or len(line) > 129 or sys.stdin.read(1):
        raise UsageError('join grant stdin must contain exactly one bounded line')
    value = line[:-1]
    if value.endswith('\r'):
        value = value[:-1]
    if not re.fullmatch(r'[0-9a-fA-F]{64}', value):
        raise UsageError('join grant stdin must contain one 64-character hex grant')
    return value


def confirm(yes: bool, prompt: str) -> bool:
    if yes:
        return True
    if not sys.stdin.isatty():
        return False
    try:
        return input(prompt).strip().lower() in ('y', 'yes')
    except EOFError:
        return False


# ---------------------------------------------------------------------------
# Package verification (fail closed before any install mutation)
# ---------------------------------------------------------------------------


def host_arch() -> str:
    machine = platform_module.machine().lower()
    mapping = {'x86_64': 'amd64', 'amd64': 'amd64', 'aarch64': 'arm64', 'arm64': 'arm64'}
    arch = mapping.get(machine)
    if not arch:
        raise PreflightError(f'unsupported host machine {machine!r}; this manager installs linux/amd64 or linux/arm64')
    return arch


def verify_manifest_schema(manifest, expected_arch: str) -> dict:
    if not isinstance(manifest, dict):
        raise PreflightError('manifest.json is not a JSON object')
    if manifest.get('schema') != PACKAGE_SCHEMA:
        raise PreflightError(f'unsupported package schema {manifest.get("schema")!r}; expected {PACKAGE_SCHEMA!r}')
    if manifest.get('platform') != 'linux':
        raise PreflightError(f'package platform {manifest.get("platform")!r} is not linux')
    if manifest.get('arch') != expected_arch:
        raise PreflightError(f'package arch {manifest.get("arch")!r} does not match this host ({expected_arch!r})')
    if not re.fullmatch(r'[0-9a-f]{40}', str(manifest.get('git_commit', ''))):
        raise PreflightError('manifest git_commit is not a full lowercase commit id')
    if manifest.get('source_dirty') is not False:
        raise PreflightError('refusing a package without a clean exact source manifest')
    build_version = manifest.get('build_version')
    if not isinstance(build_version, int) or isinstance(build_version, bool) or build_version < 1:
        raise PreflightError('manifest build_version is not a positive integer')
    files = manifest.get('files')
    if not isinstance(files, dict) or not files:
        raise PreflightError('manifest lists no files')
    for required in REQUIRED_PACKAGE_FILES:
        if required not in files:
            raise PreflightError(f'manifest does not ship {required}')
    names = set(files)
    if any(not isinstance(name, str) for name in names):
        raise PreflightError('manifest package path is not a string')
    route_names = names & PROXY_ROUTE_PACKAGE_VARIANTS.keys()
    if build_version >= 1271 and (expected_arch == 'amd64' or names & ORDERED_PACKAGE_FILES):
        if not ORDERED_PACKAGE_FILES <= names or not re.fullmatch('[0-9a-f]{40}', str(manifest.get('mesh_core_commit', ''))):
            raise PreflightError('Full package requires pinned meshd, mesh-node and mesh-roster together')
    elif names & ORDERED_PACKAGE_FILES and not {'bin/mesh-node', 'bin/mesh-roster'} <= names:
        raise PreflightError('ordered package requires both mesh-node and mesh-roster')
    ui_names = names - FIXED_PACKAGE_FILES - route_names - ORDERED_PACKAGE_FILES
    if (len(route_names) != 1 or not FIXED_PACKAGE_FILES <= names or ADMIN_UI_INDEX not in ui_names
            or len(ui_names) < 2
            or any(name != ADMIN_UI_INDEX and not ADMIN_UI_ASSET_RE.fullmatch(name)
                   for name in ui_names)):
        raise PreflightError('manifest package closure is missing required components or contains an unapproved path')
    for name, meta in files.items():
        if not isinstance(meta, dict):
            raise PreflightError(f'manifest entry for {name} is not an object')
        sha = meta.get('sha256')
        if not isinstance(sha, str) or not re.fullmatch(r'[0-9a-f]{64}', sha):
            raise PreflightError(f'manifest sha256 for {name} is not a lowercase hex digest')
        size = meta.get('size')
        if not isinstance(size, int) or isinstance(size, bool) or size < 0:
            raise PreflightError(f'manifest size for {name} is not a non-negative integer')
    return manifest


# Releases stay compatible with the previous one only, so a later Full may rely
# on what this one migrated. Raise it with every release; a test compares it with VERSION.
OLDEST_UPDATABLE_BUILD = 1277


def update_path_refusal(installed, candidate: int) -> str | None:
    """Why an installed Full of this build may not move straight to the candidate."""
    if type(installed) is int and installed < OLDEST_UPDATABLE_BUILD < candidate:
        return (f'installed build {installed} cannot update straight to {candidate}: '
                f'install v{OLDEST_UPDATABLE_BUILD} first, then repeat this update')
    return None


def verify_and_extract(package: Path, expected_arch: str, dest: Path, *,
                       layout=None, only=None, staging_owner=None) -> dict:
    """Verify every manifest digest, then extract only the whitelisted tree into dest."""
    try:
        if package.is_symlink() or package.stat().st_size > 128 * 1024**2:
            raise PreflightError('invalid bounded node archive')
        tar = tarfile.open(package, 'r:gz')
    except (tarfile.TarError, OSError) as error:
        raise PreflightError(f'cannot read package {package}: {type(error).__name__}') from None
    with tar:
        members = {}
        size = 0
        for member in tar:
            size += member.size
            if len(members) >= 64 or size > 256 * 1024**2 or member.name in members:
                raise PreflightError('node archive count/byte/duplicate limit')
            if member.name.startswith('/') or '..' in Path(member.name).parts:
                raise PreflightError(f'unsafe package member name: {member.name}')
            members[member.name] = member
        manifest_member = members.get('manifest.json')
        if manifest_member is None or not manifest_member.isfile():
            raise PreflightError('package has no readable manifest.json member')
        if manifest_member.size > 65536:
            raise PreflightError('node manifest exceeds byte limit')
        try:
            manifest = json.loads(tar.extractfile(manifest_member).read())
        except (ValueError, OSError) as error:
            raise PreflightError(f'manifest.json is not valid JSON: {type(error).__name__}') from None
        verify_manifest_schema(manifest, expected_arch)
        if layout is not None:
            refusal = update_path_refusal(_manifest_for_dir(current_target(layout)).get('build_version'),
                                          manifest['build_version'])
            if refusal:
                raise PreflightError(refusal)
        listed = manifest['files']
        if set(members) != set(listed) | {'manifest.json'}:
            raise PreflightError('node archive members do not exactly match the manifest closure')
        for name, meta in sorted(listed.items()):
            member = members.get(name)
            if member is None or not member.isfile():
                raise PreflightError(f'package is missing manifest-listed file {name}')
            if name in ORDERED_PACKAGE_FILES and tar.extractfile(member).read(4) != ELF_MAGIC:
                raise PreflightError(f'ordered package tool is not an ELF executable: {name}')
            digest = hashlib.sha256()
            size = 0
            stream = tar.extractfile(member)
            if stream is None:
                raise PreflightError(f'cannot read package file {name}')
            with stream:
                for block in iter(lambda: stream.read(1024 * 1024), b''):
                    digest.update(block)
                    size += len(block)
            if digest.hexdigest() != meta['sha256'] or size != meta['size']:
                raise PreflightError(f'package file {name} fails manifest digest/size verification')
        index = tar.extractfile(members[ADMIN_UI_INDEX]).read()
        for name in listed:
            if name in FIXED_PACKAGE_FILES or name in ORDERED_PACKAGE_FILES or name in PROXY_ROUTE_PACKAGE_VARIANTS or name == ADMIN_UI_INDEX:
                continue
            if name.rsplit('/', 1)[-1].encode() not in index:
                raise PreflightError('package contains an unreferenced admin UI asset')
        route_name = next(name for name in PROXY_ROUTE_PACKAGE_VARIANTS if name in members)
        if members[route_name].size > 256 * 1024:
            raise PreflightError('proxy route unit exceeds its package size limit')
        try:
            unit_text = tar.extractfile(members[route_name]).read().decode('utf-8', 'strict')
        except UnicodeDecodeError:
            raise PreflightError('proxy route unit is not UTF-8 text') from None
        required_user = PROXY_ROUTE_PACKAGE_VARIANTS[route_name]
        if '[Unit]' not in unit_text or '[Service]' not in unit_text or not re.search(
                r'(?m)^' + re.escape(required_user) + r'\s*$', unit_text):
            raise PreflightError('proxy route unit does not match the fixed distribution service contract')
        if only is not None:
            if tar.extractfile(members['bin/gptadmin-node']).read(4) != ELF_MAGIC:
                raise PreflightError('package binary is not an ELF executable')
        if layout is not None:
            if dest.parent != layout.versions_root() or os.path.lexists(dest):
                raise PreflightError('unsafe or occupied release staging path')
            reserve_release(layout, release_identity(manifest))
            dest.mkdir(mode=0o755)
            if staging_owner is not None:
                # Set only after our exclusive mkdir succeeds. A signal before
                # this observation leaves an ambiguous tree, never a retry proof.
                info = dest.lstat()
                root_info = dest.parent.lstat()
                staging_owner.update(identity=(info.st_dev, info.st_ino),
                                     root_identity=(root_info.st_dev, root_info.st_ino))
        if dest.is_symlink() or (dest.exists() and not dest.is_dir()):
            raise PreflightError('package extraction destination is not a regular directory')
        dest.mkdir(parents=True, exist_ok=True)
        if only is None:
            (dest / 'manifest.json').write_text(json.dumps(manifest, sort_keys=True, indent=2) + '\n')
        for name in listed:
            if only is not None and name not in only:
                continue
            target = dest / name
            target.parent.mkdir(parents=True, exist_ok=True)
            with tar.extractfile(members[name]) as source, open(target, 'wb') as out:
                shutil.copyfileobj(source, out)
            os.chmod(target, 0o755 if name.startswith('bin/') else 0o644)
    return manifest


def verify_elf_binary(path: Path) -> None:
    """Static smoke only: never execute the node binary during preflight."""
    if path.is_symlink() or not path.is_file():
        raise PreflightError(f'package binary is missing: {path}')
    if not os.access(path, os.X_OK):
        raise PreflightError(f'package binary is not executable: {path}')
    with open(path, 'rb') as handle:
        magic = handle.read(4)
    if magic != ELF_MAGIC:
        raise PreflightError(f'package binary is not an ELF executable: {path}')


def existing_ancestor(path: Path) -> Path:
    path = Path(path)
    probe = path
    while not probe.exists():
        if probe.parent == probe:
            raise PreflightError(f'no existing filesystem ancestor for {path}')
        probe = probe.parent
    return probe


def check_disk_floor(path: Path, label: str) -> None:
    usage = shutil.disk_usage(existing_ancestor(path))
    if usage.free < DISK_FLOOR_BYTES:
        raise PreflightError(f'only {usage.free // (1024 * 1024)}MB free on {label} ({path}); need 500MB')


def port_is_free(host: str, port: int) -> bool:
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as sock:
        sock.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        try:
            sock.bind((host, port))
            return True
        except OSError:
            return False


def require_root() -> None:
    if os.geteuid() != 0:
        raise PreflightError('root is required for /opt/gptadmin-node, /etc/systemd and systemctl')


# ---------------------------------------------------------------------------
# Identity, version dirs, current switch, env file
# ---------------------------------------------------------------------------


def ensure_identity(path: Path) -> dict:
    """Create the node identity exactly once; an existing file is never overwritten."""
    if path.exists():
        try:
            identity = json.loads(path.read_text())
        except (ValueError, OSError) as error:
            raise RuntimeFailure(
                f'existing identity file {path} is unreadable ({type(error).__name__}); refusing to overwrite') from None
        if not isinstance(identity, dict) or not identity.get('node_id') or not identity.get('node_key'):
            raise RuntimeFailure(f'existing identity file {path} lacks node_id/node_key; refusing to overwrite')
        return identity
    identity = {
        'schema': IDENTITY_SCHEMA,
        'node_id': secrets.token_hex(16),
        'node_key': secrets.token_hex(32),
        'created': utc_now_iso(),
    }
    atomic_write(path, json.dumps(identity, indent=2) + '\n', 0o600)
    return identity


def merge_identity(path: Path, extra: dict) -> dict:
    """Merge manager-owned fields (e.g. writer_url) into the identity; keeps 0600."""
    identity = ensure_identity(path)
    identity.update({key: value for key, value in extra.items() if value is not None})
    atomic_write(path, json.dumps(identity, indent=2) + '\n', 0o600)
    return identity


def plan_release_retention(versions: dict[str, str], protected: set[str], candidate: str) -> tuple[str, ...]:
    """Plan from verified observations only; caller must prove every protection."""
    if not protected.issubset(versions) or not candidate or any(not key or not value for key, value in versions.items()):
        raise PreflightError('incomplete release retention inventory')
    groups = {}
    for path, identity in versions.items():
        groups.setdefault(identity, []).append(path)
    target = set(groups) | {candidate}
    removable = sorted(identity for identity, paths in groups.items()
                       if identity != candidate and not any(path in protected for path in paths))
    delete = []
    while len(target) > MAX_NODE_RELEASES:
        if not removable:
            raise PreflightError('no safe release slot for candidate: all removable versions are protected or unavailable')
        identity = removable.pop(0)
        target.remove(identity)
        delete.extend(sorted(groups[identity]))
    return tuple(delete)


def release_identity(manifest):
    return hashlib.sha256(json.dumps(manifest, sort_keys=True).encode()).hexdigest()


def release_process_paths():
    for proc in Path('/proc').iterdir():
        if not proc.name.isdecimal():
            continue
        try:
            for link in (proc/'exe', proc/'cwd', proc/'root', *(proc/'fd').iterdir()):
                try:
                    yield os.readlink(link)
                except FileNotFoundError:
                    continue  # closed descriptor, exited process or kernel thread
            with (proc/'maps').open(errors='surrogateescape') as maps:
                for line in maps:
                    fields = line.split(None, 5)
                    if len(fields) == 6:
                        yield fields[-1].rstrip('\n')
            yield (proc/'cmdline').read_bytes().decode(errors='surrogateescape')
        except (ProcessLookupError, FileNotFoundError):
            if proc.exists():
                raise PreflightError('process inventory changed during reservation') from None


def release_protections(layout, versions):
    root = layout.versions_root()
    protected = set()
    commits = {}
    for name in versions:
        if name.startswith(('.staging-', '.bootstrap-staging-', '.pruning-')):
            manifest = root/name/'manifest.json'
            if manifest.is_file() and not manifest.is_symlink():
                commits[name] = json.loads(manifest.read_text())['git_commit']
        else:
            commits[name] = name[:40]

    def observe(text):
        for name in versions:
            if name in text or (name in commits and commits[name] in text):
                protected.add(name)

    current = current_target(layout)
    if current and (not layout.previous_link().is_symlink() or layout.previous_link().resolve() == current):
        alternatives = [p for p in root.iterdir() if not p.name.startswith('.') and p.resolve() != current]
        if alternatives:
            observe(str(select_rollback_dir(root, current, None).resolve(strict=True)))
    def read_record(ref):
        try:
            record = json.loads(ref.read_text())
        except ValueError:
            raise PreflightError('unreadable release reference') from None
        if not isinstance(record, dict) or not record:
            raise PreflightError('invalid release recovery record')
        if ref.name == 'release-receipt.json':
            if record.get('schema') != RELEASE_RECEIPT_SCHEMA:
                raise PreflightError('unsupported release receipt')
            if record.get('phase') in ('committed', 'rolled-back'):
                return
            if (record.get('phase') not in _RELEASE_TRANSITIONS or
                    not record.get('previous_dir') or not record.get('target_dir')):
                raise PreflightError('incomplete recovery references')
        observe(json.dumps(record))

    records = ('receipt.json', 'cutover.json', 'hold.json', 'partial-update.json', 'recovery.json', 'pins.json')
    for folder in (layout.opt_root, root, layout.opt_root/'pins', layout.config_root, layout.state_root):
        if not os.path.lexists(folder):
            continue
        if folder.is_symlink() or not folder.is_dir():
            raise PreflightError('unsafe release reference directory')
        for entry in folder.iterdir():
            if entry.is_symlink():
                observe(str(entry.resolve(strict=True)))
            elif folder.name == 'pins' or entry in (layout.current_link(), layout.previous_link()):
                raise PreflightError('release pins must be symlinks')
            elif folder != root and entry.name.endswith(records):
                read_record(entry)
            elif folder in (layout.config_root, layout.state_root) and entry.is_dir():
                for ref in entry.iterdir():
                    if ref.is_symlink():
                        observe(str(ref.resolve(strict=True)))
                    elif ref.name.endswith(records):
                        read_record(ref)
                    elif ref.name.endswith('.env'):
                        observe(ref.read_text())
    for unit in layout.unit_path.parent.glob('gptadmin*'):
        for ref in (unit.iterdir() if unit.is_dir() else [unit]):
            if ref.is_file():
                observe(ref.read_text())
    for path in release_process_paths():
        observe(path)
    return protected


def checked_release(path, partial=False, allow_adoption=False):
    manifest_path = path/'manifest.json'
    if path.is_symlink() or manifest_path.is_symlink() or not manifest_path.is_file():
        raise PreflightError('unverified release directory')
    if manifest_path.stat().st_size > 1024*1024:
        raise PreflightError('oversized release manifest')
    try:
        manifest = json.loads(manifest_path.read_text())
        adoption = (allow_adoption and isinstance(manifest, dict) and isinstance(manifest.get('files'), dict)
                    and set(manifest['files']) in ({'bin/gptadmin-node'}, {'bin/gptadmin-node'} | ORDERED_PACKAGE_FILES))
        if not adoption:
            verify_manifest_schema(manifest, host_arch())
    except ValueError:
        raise PreflightError('invalid release manifest') from None
    files = manifest['files']
    directories = {str(parent) for name in files for parent in Path(name).parents}
    seen = set()
    def visit(folder):
        for item in folder.iterdir():
            name = str(item.relative_to(path))
            if item.is_symlink() or item.is_mount() or item.stat().st_uid != os.geteuid() or item.stat().st_mode & 0o022:
                raise PreflightError('unsafe release tree')
            if item.is_dir() and name in directories:
                visit(item)
            elif item.is_file() and item.stat().st_nlink == 1:
                if item == manifest_path:
                    continue
                digest = hashlib.sha256()
                with item.open('rb') as source:
                    for block in iter(lambda: source.read(1024*1024), b''):
                        digest.update(block)
                if (not isinstance(files.get(name), dict) or item.stat().st_size != files[name].get('size') or
                        digest.hexdigest() != files[name].get('sha256')):
                    raise PreflightError('unrecognized release content')
                seen.add(name)
            else:
                raise PreflightError('unexpected release entry')
    visit(path)
    if not partial and seen != set(files):
        raise PreflightError('incomplete managed release')
    if adoption:
        return None  # Protected adoption snapshot: never prune it as a complete package.
    return manifest


def reserve_release(layout, candidate):
    """Under the shared lifecycle lock, before writing any candidate files."""
    if os.path.lexists(layout.opt_root/'pending-previous'):
        raise PreflightError('previous switch requires recovery')
    root = layout.versions_root()
    root.mkdir(parents=True, exist_ok=True)
    if root.is_symlink() or root.stat().st_uid != os.geteuid() or root.stat().st_mode & 0o022:
        raise PreflightError('unsafe versions root')
    entries = list(root.iterdir())
    if len(entries) < MAX_NODE_RELEASES and not any(p.name.startswith('.pruning-') or p.is_symlink() for p in entries):
        return  # Even counting every unknown entry separately, there is room.
    versions, protected = {}, set()
    for path in entries:
        if path.is_symlink():
            if path.resolve(strict=True).parent != root.resolve():
                raise PreflightError('external release alias')
            continue
        if (not path.is_dir() or path.is_mount() or path.stat().st_uid != os.geteuid()
                or path.stat().st_mode & 0o022):
            raise PreflightError('unsafe release slot')
        if path.name.startswith('.pruning-'):
            finish_release_cleanup(layout, path)
            continue
        name = path.name
        if not re.fullmatch(r'[0-9a-f]{40}-[1-9][0-9]*|\.staging-[0-9a-f]{24}|\.bootstrap-staging-[\w.-]+', name):
            raise PreflightError('unknown release slot')
        manifest = checked_release(path, allow_adoption=True)
        if manifest is None:
            versions[name] = 'adoption:' + name
            protected.add(name)
            continue
        if name.startswith('.bootstrap-staging-'):
            protected.add(name)
        if not name.startswith('.') and not name.startswith(manifest['git_commit'] + '-'):
            raise PreflightError('release name does not match manifest')
        versions[name] = release_identity(manifest)
    planned = plan_release_retention(versions, protected, candidate)
    if planned:
        protected.update(release_protections(layout, versions))
        planned = plan_release_retention(versions, protected, candidate)
    for name in planned:
        path = root/name
        identity = versions[name]
        if release_identity(checked_release(path)) != identity or name in release_protections(layout, versions):
            raise PreflightError('release changed or became protected')
        trash = root/f'.pruning-{identity}-{name}'
        if os.path.lexists(trash):
            raise PreflightError('cleanup path already occupied')
        path.rename(trash)
        finish_release_cleanup(layout, trash)


def finish_release_cleanup(layout, trash):
    match = re.fullmatch(r'\.pruning-([a-f0-9]{64})-([a-f0-9]{40}-[1-9][0-9]*|\.staging-[0-9a-f]{24})', trash.name)
    if not match:
        raise PreflightError('invalid release cleanup record')
    identity, original = match.groups()
    if any(trash.iterdir()):
        record = checked_release(trash, partial=True)
        if release_identity(record) != identity or (not original.startswith('.') and not original.startswith(record['git_commit']+'-')):
            raise PreflightError('cleanup manifest changed')
    if release_protections(layout, {original, trash.name}):
        raise PreflightError('cleanup target became protected')
    if any(trash.iterdir()):
        manifest = trash/'manifest.json'
        for item in sorted(trash.rglob('*'), reverse=True):
            if item != manifest:
                item.rmdir() if item.is_dir() else item.unlink()
        manifest.unlink()
    trash.rmdir()


def next_version_dir(versions_root: Path, git_commit: str) -> Path:
    """<git_commit>-<n> with the smallest unused n; never overwrites an existing directory."""
    versions_root.mkdir(parents=True, exist_ok=True)
    used = set()
    for entry in versions_root.iterdir():
        if entry.is_dir() and entry.name.startswith(git_commit + '-'):
            suffix = entry.name[len(git_commit) + 1:]
            if suffix.isdigit():
                used.add(int(suffix))
    number = 1
    while number in used:
        number += 1
    return versions_root / f'{git_commit}-{number}'


_lifecycle_mutex = threading.RLock()
_lifecycle_held: set[str] = set()


@contextmanager
def lifecycle_lock(layout: Layout):
    """Serialize cooperating current-pointer changes, including rollback.

    Reentrant for this process, nonblocking across processes. The shared
    project release lease is still required; this is not a replacement for it.
    """
    key = str(layout.opt_root.resolve())
    with _lifecycle_mutex:
        if key in _lifecycle_held:
            yield
            return
        fd = os.open(layout.opt_root / '.lifecycle.lock',
                     os.O_RDWR | os.O_CREAT | os.O_CLOEXEC | os.O_NOFOLLOW, 0o600)
        try:
            try:
                fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
            except BlockingIOError:
                raise PreflightError('another lifecycle operation holds the current-pointer lock') from None
            _lifecycle_held.add(key)
            try:
                yield
            finally:
                _lifecycle_held.remove(key)
        finally:
            os.close(fd)


def require_current_revision(layout: Layout, expected_revision: str | None) -> None:
    if expected_revision is None:
        return
    if not re.fullmatch(r'[0-9a-f]{40}', expected_revision):
        raise UsageError('expected revision must be a full lowercase Git commit SHA')
    current = current_target(layout)
    actual = (manifest_summary(current) or {}).get('git_commit') if current else None
    if actual != expected_revision:
        raise PreflightError(f'current revision changed: expected {expected_revision}, actual {actual!r}')


def refresh_installed_helpers(verified_root, destination=None):
    """Keep the host's updater/control scripts on the same verified package.

    The host runs its autoupdate and its documented maintenance entry point
    from HELPER_INSTALL_DIR. A package that ships a new bridge component must
    not leave an older helper behind: the stale helper rejects the next
    package at preflight because it does not know the bridge file, and the
    automatic update then fails for the whole node.

    The verified package is the only accepted source, and the installed
    helpers stay root owned and not group/other writable.
    """
    destination = Path(destination) if destination is not None else HELPER_INSTALL_DIR
    for name in ('gptadmin_node_manage.py', 'gptadmin_node_probe.py',
                 'gptadmin_node_autoupdate.py', 'gptadmin_dns_sweb.py'):
        source = Path(verified_root) / 'scripts' / name
        if source.is_symlink() or not source.is_file() or source.stat().st_size > 2 * 1024**2:
            raise PreflightError('verified Full package lacks a bounded updater helper')
        target = destination / name
        if target.is_symlink() or (target.exists() and (target.stat().st_uid != 0 or target.stat().st_mode & 0o022)):
            raise PreflightError('installed Full updater helper is not protected')
        data = source.read_text(encoding='utf-8')
        temp = target.with_name(target.name + '.new-' + str(os.getpid()))
        mode = 0o755 if name == 'gptadmin_dns_sweb.py' else 0o644
        fd = os.open(temp, os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, mode)
        try:
            with os.fdopen(fd, 'w', encoding='utf-8') as stream:
                stream.write(data)
                stream.flush()
                # The updater runs with umask 0077; these verified scripts are public code.
                os.fchmod(stream.fileno(), mode)
                os.fsync(stream.fileno())
            os.replace(temp, target)
            directory = os.open(destination, os.O_RDONLY | os.O_DIRECTORY)
            try:
                os.fsync(directory)
            finally:
                os.close(directory)
        finally:
            temp.unlink(missing_ok=True)


def cleanup_deadline_staging(layout, staging, owner):
    """Remove only the inode created by this extraction under lifecycle_lock."""
    try:
        if staging is None:
            return not owner  # interrupted before assigning the staging path
        root = layout.versions_root()
        if (staging.parent != root or root.is_symlink()
                or not re.fullmatch(r'\.staging-[0-9a-f]{24}', staging.name)):
            return False
        if not os.path.lexists(staging):
            return not owner
        root_info = root.lstat()
        info = staging.lstat()
        if (owner.get('root_identity') != (root_info.st_dev, root_info.st_ino)
                or not stat.S_ISDIR(root_info.st_mode) or root_info.st_uid != os.geteuid()
                or root_info.st_mode & 0o022
                or owner.get('identity') != (info.st_dev, info.st_ino)
                or not stat.S_ISDIR(info.st_mode) or info.st_uid != os.geteuid()
                or info.st_mode & 0o022 or staging.is_mount()
                or not shutil.rmtree.avoids_symlink_attacks):
            return False
        # Archive extraction creates only bounded regular files/directories.
        # An unexpected link, mount, foreign owner or inode is ambiguous.
        def walk_failed(error):
            raise error
        seen = 0
        for directory, dirs, files in os.walk(staging, followlinks=False, onerror=walk_failed):
            for name in dirs + files:
                seen += 1
                if seen > 256:
                    return False
                path = Path(directory) / name
                entry = path.lstat()
                if (entry.st_dev != info.st_dev or entry.st_uid != os.geteuid()
                        or entry.st_mode & 0o022
                        or not (stat.S_ISREG(entry.st_mode) or stat.S_ISDIR(entry.st_mode))
                        or (stat.S_ISDIR(entry.st_mode) and path.is_mount())):
                    return False
        current = staging.lstat()
        if (current.st_dev, current.st_ino) != owner['identity']:
            return False
        shutil.rmtree(staging)
        fd = os.open(root, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
        try:
            os.fsync(fd)
        finally:
            os.close(fd)
        return not os.path.lexists(staging)
    except (OSError, ValueError, RuntimeFailure, PreflightError):
        return False


def deadline_release_receipt_matches(layout, name, slot, restored, phase, target=None, target_dir=None):
    """Only the protected terminal release journal for the exact slot is proof."""
    try:
        path = layout.release_receipt('primary')
        if path.is_symlink() or not path.is_file():
            return False
        info = path.stat()
        if info.st_uid != os.geteuid() or info.st_mode & 0o077 or info.st_size > 65536:
            return False
        receipt = json.loads(path.read_text())
        if (receipt.get('schema') != RELEASE_RECEIPT_SCHEMA or receipt.get('phase') != phase
                or receipt.get('instance', 'primary') != name):
            return False
        if phase == 'committed':
            return receipt.get('target_dir') == slot and receipt.get('target_commit') == restored
        return (phase == 'rolled-back' and receipt.get('previous_dir') == slot
                and receipt.get('previous_commit') == restored and receipt.get('target_commit') == target
                and (target_dir is None or receipt.get('target_dir') == target_dir))
    except (OSError, ValueError, AttributeError):
        return False


def deadline_helper_snapshot():
    """Read only known helper identities; missing or unsafe files are not proof."""
    try:
        result = []
        for name in ('gptadmin_node_manage.py', 'gptadmin_node_probe.py',
                     'gptadmin_node_autoupdate.py', 'gptadmin_dns_sweb.py'):
            path = HELPER_INSTALL_DIR / name
            if not path.exists() and not path.is_symlink():
                result.append(None)
                continue
            if path.is_symlink() or not path.is_file():
                return None
            info = path.stat()
            if info.st_uid != os.geteuid() or info.st_mode & 0o022 or info.st_size > 2 * 1024**2:
                return None
            digest = hashlib.sha256(path.read_bytes()).hexdigest()
            result.append((info.st_dev, info.st_ino, info.st_mode, info.st_size, info.st_mtime_ns, digest))
        return tuple(result)
    except OSError:
        return None


def deadline_package_sha256(package):
    """Bind the manager's proof to the exact archive already verified by updater."""
    fd = os.open(package, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
    digest = hashlib.sha256()
    with os.fdopen(fd, 'rb') as stream:
        before = os.fstat(stream.fileno())
        if not stat.S_ISREG(before.st_mode) or not 0 < before.st_size <= 128 * 1024**2:
            raise PreflightError('unverified deadline package identity')
        remaining = before.st_size
        while remaining:
            block = stream.read(min(remaining, 1024**2))
            if not block:
                raise PreflightError('deadline package changed during verification')
            digest.update(block)
            remaining -= len(block)
        after = os.fstat(stream.fileno())
        if (stream.read(1) or after.st_size != before.st_size
                or after.st_mtime_ns != before.st_mtime_ns or after.st_ctime_ns != before.st_ctime_ns):
            raise PreflightError('deadline package changed during verification')
    return digest.hexdigest()


def deadline_preflight_snapshot(layout, runner, name, current, previous):
    source = previous.get('git_commit')
    if (not isinstance(source, str) or not re.fullmatch(r'[0-9a-f]{40}', source)
            or not deadline_release_receipt_matches(layout, name, current.name, source, 'committed')):
        return None
    try:
        identity = service_identity(runner, layout.unit_instance(name))
        helpers = deadline_helper_snapshot()
        if (helpers is None or not identity.get('active') or not identity.get('pid')
                or identity.get('executable') != os.path.realpath(current/'bin/gptadmin-node')):
            return None
        return identity, helpers
    except (UpdateDeadlineExceeded, UpdateInterrupted):
        # A one-shot signal cannot become a missing advisory snapshot:
        # continuing would allow unbounded or explicitly cancelled mutation.
        raise
    except (OSError, ValueError, RuntimeFailure, PreflightError):
        return None


def emit_deadline_no_replacement(layout, runner, name, origin, token, current, previous, snapshot, package):
    if snapshot is None:
        return
    try:
        identity, helpers = snapshot
        source = previous['git_commit']
        unit = layout.unit_instance(name)
        if (current_target(layout) != current or _manifest_for_dir(current).get('git_commit') != source
                or not deadline_release_receipt_matches(layout, name, current.name, source, 'committed')
                or deadline_helper_snapshot() != helpers or service_identity(runner, unit) != identity):
            return
        if wait_managed_healthy(origin, source, runner, unit, current).get('git_commit') != source:
            return
        status, drain = http_json('POST', origin+DRAIN_ENDPOINT, token=token, body={'action':'status'})
        if status != 200 or not isinstance(drain, dict) or drain.get('draining') is not False:
            return
        sha = deadline_package_sha256(package)
        if (service_identity(runner, unit) != identity or current_target(layout) != current
                or deadline_helper_snapshot() != helpers
                or not deadline_release_receipt_matches(layout, name, current.name, source, 'committed')):
            return
        print(json.dumps({'ok':False,'command':'update','name':name,
            'reason':'verified_deadline_no_replacement','restored_commit':source,
            'version_dir':current.name,'package_sha256':sha,'no_replacement_verified':True}, sort_keys=True))
    except (OSError, ValueError, RuntimeFailure, PreflightError, KeyError, AttributeError):
        return


def emit_socket_deadline_rollback(layout, name, current, restored, target, mode, origin, token):
    if (current_target(layout) != current or _manifest_for_dir(current).get('git_commit') != restored
            or not deadline_release_receipt_matches(layout, name, current.name, restored, 'rolled-back', target)):
        return
    status, drain = http_json('POST', origin+DRAIN_ENDPOINT, token=token, body={'action':'status'})
    if status == 200 and isinstance(drain, dict) and drain.get('draining') is False:
        print(json.dumps({'ok':False,'command':'update','name':name,'mode':mode,
            'reason':'verified_deadline_rollback','target_commit':target,
            'restored_commit':restored,'version_dir':current.name,'rollback_verified':True}, sort_keys=True))


def switch_current(layout: Layout, target: Path, *, expected_revision: str | None = None) -> None:
    """Compare the installed revision, then atomically replace current under a lock."""
    with lifecycle_lock(layout):
        require_current_revision(layout, expected_revision)
        link = layout.current_link()
        resolved = Path(os.path.realpath(target))
        if not resolved.is_dir():
            raise RuntimeFailure(f'cannot switch current to missing directory {target}')
        tmp = link.with_name(f'current.new-{os.getpid()}')
        if tmp.is_symlink() or tmp.exists():
            tmp.unlink()
        os.symlink(str(resolved), tmp)
        os.replace(tmp, link)


def current_target(layout: Layout) -> Path | None:
    link = layout.current_link()
    if not link.is_symlink() and not link.exists():
        return None
    resolved = Path(os.path.realpath(link))
    return resolved if resolved.is_dir() else None



def atomic_link(path: Path, target: Path | None, *, remove: bool = False,
                versions_root: Path | None = None) -> None:
    path = Path(path)
    root = Path(versions_root or path.parent / 'versions').resolve()
    if path.parent.resolve() != root.parent or path.name not in ('current', 'previous'):
        raise PreflightError('release slot link is outside the managed release root')
    if target is None:
        if not remove:
            raise PreflightError('release slot removal must be explicit')
        path.unlink(missing_ok=True)
        return
    resolved = Path(os.path.realpath(target))
    if not resolved.is_dir() or resolved.parent.resolve() != root:
        raise PreflightError('release slot target is outside the immutable versions root')
    tmp = path.with_name(path.name + f'.new-{os.getpid()}')
    tmp.unlink(missing_ok=True)
    os.symlink(str(resolved), tmp)
    os.replace(tmp, path)

def release_slots(layout: Layout) -> dict:
    current = current_target(layout)
    previous = None
    if layout.previous_link().is_symlink():
        previous = Path(os.path.realpath(layout.previous_link()))
        if not previous.is_dir() or previous.parent != layout.versions_root():
            raise PreflightError('previous release slot is unsafe')
    return {'current': current, 'previous': previous}


def write_release_receipt(layout: Layout, receipt: dict) -> None:
    atomic_write(layout.release_receipt('primary'), json.dumps(
        {'schema': RELEASE_RECEIPT_SCHEMA, **receipt, 'updated_at': utc_now_iso()},
        sort_keys=True, indent=2) + '\n', 0o600)


_RELEASE_TRANSITIONS = {
    'staged': {'canary', 'manual-required'},
    'canary': {'handoff', 'rolled-back', 'manual-required'},
    'handoff': {'switching', 'rolled-back', 'manual-required'},
    'switching': {'starting', 'rolled-back', 'manual-required'},
    'starting': {'committed', 'rolled-back', 'manual-required'},
}


def transition_release(layout: Layout, phase: str, **fields) -> dict:
    previous = None
    path = layout.release_receipt('primary')
    if path.is_file():
        previous = json.loads(path.read_text()).get('phase')
    if previous is not None and phase not in _RELEASE_TRANSITIONS.get(previous, set()):
        raise PreflightError(f'invalid release phase transition {previous!r} -> {phase!r}')
    receipt = {'phase': phase, **fields}
    write_release_receipt(layout, receipt)
    return receipt



def _manifest_for_dir(path: Path | None) -> dict:
    if path is None:
        return {}
    return manifest_summary(path) or {}


def _runtime_snapshot(layout: Layout, runner, env: dict | None, token: str | None) -> dict:
    identity = service_identity(runner, PRIMARY_SERVICE)
    result = dict(identity)
    pid = result.get('pid', 0)
    result.update({'executable': '', 'version': None, 'handoff': None})
    if pid:
        try:
            result['executable'] = os.path.realpath(f'/proc/{pid}/exe')
        except OSError:
            pass
    if env:
        origin = origin_from_env(env)
        try:
            status, payload = http_json('GET', origin + '/version', timeout=HTTP_CALL_TIMEOUT_SECS)
            if status == 200 and isinstance(payload, dict):
                result['version'] = payload
        except (OSError, urllib.error.URLError):
            pass
        if token:
            try:
                status, payload = http_json('GET', origin + HANDOFF_ENDPOINT, token=token,
                                            timeout=HTTP_CALL_TIMEOUT_SECS)
                if status == 200 and isinstance(payload, dict):
                    result['handoff'] = payload
            except (OSError, urllib.error.URLError):
                pass
    return result


def _runtime_matches(runtime: dict, commit: str, version_dir: Path | None = None) -> bool:
    version = runtime.get('version') or {}
    if not runtime.get('active') or version.get('git_commit') != commit:
        return False
    handoff = runtime.get('handoff') or {}
    if handoff.get('socket_inherited') is not True:
        return False
    if version_dir is not None:
        expected = os.path.realpath(version_dir / 'bin' / 'gptadmin-node')
        if runtime.get('executable') != expected:
            return False
    return True


def _rollback_incomplete_release(layout: Layout, runner, receipt: dict,
                                 env: dict, token: str, reason: str) -> dict:
    previous = layout.versions_root() / str(receipt.get('previous_dir', ''))
    previous_commit = str(receipt.get('previous_commit', ''))
    if not previous.is_dir() or not re.fullmatch(r'[0-9a-f]{40}', previous_commit):
        raise RuntimeFailure('incomplete release has no verified previous slot')
    current = current_target(layout)
    if current != previous:
        switch_current(layout, previous, expected_revision=(
            _manifest_for_dir(current).get('git_commit') if current else None))
    sync_cpu_budget(layout, runner, PRIMARY_SERVICE, previous)
    systemctl(runner, 'stop', PRIMARY_SERVICE, check=False, timeout=SOCKET_STOP_TIMEOUT_SECS)
    if current and current != previous:
        restore_ordered_legacy(layout, 'primary', env, current, previous)
    systemctl(runner, 'start', PRIMARY_SERVICE, timeout=SOCKET_START_TIMEOUT_SECS)
    wait_healthy(origin_from_env(env), previous_commit)
    verify_inherited_socket(runner, origin_from_env(env), token,
                            expected_commit=previous_commit, expected_dir=previous)
    atomic_link(layout.previous_link(), previous, versions_root=layout.versions_root())
    write_release_receipt(layout, {**receipt, 'phase': 'rolled-back',
                                   'reconciled': True, 'reconcile_reason': reason})
    return {'recovered': True, 'action': 'rollback', 'phase': 'rolled-back'}



def reconcile_release(layout: Layout, runner, env: dict | None = None,
                      token: str | None = None) -> dict:
    path = layout.release_receipt('primary')
    if not path.is_file():
        return {'recovered': False, 'reason': 'no-receipt'}
    receipt = json.loads(path.read_text())
    if receipt.get('schema') != RELEASE_RECEIPT_SCHEMA:
        raise PreflightError('unsupported release receipt')
    phase = receipt.get('phase')
    if phase in ('committed', 'rolled-back'):
        return {'recovered': False, 'action': phase, 'phase': phase}
    if phase == 'manual-required':
        raise RuntimeFailure('previous release requires manual recovery')
    if phase not in ('staged', 'canary', 'handoff', 'switching', 'starting'):
        raise RuntimeFailure(f'unknown incomplete release phase {phase!r}')
    if not env or not token or not socket_unit_ready(runner):
        return {'recovered': False, 'action': 'manual-required', 'phase': phase}

    previous = layout.versions_root() / str(receipt.get('previous_dir', ''))
    target = layout.versions_root() / str(receipt.get('target_dir', ''))
    previous_commit = str(receipt.get('previous_commit', ''))
    target_commit = str(receipt.get('target_commit', ''))
    current = current_target(layout)
    runtime = _runtime_snapshot(layout, runner, env, token)

    if current == target and re.fullmatch(r'[0-9a-f]{40}', target_commit):
        if not _runtime_matches(runtime, target_commit, target):
            try:
                systemctl(runner, 'stop', PRIMARY_SERVICE, check=False,
                          timeout=SOCKET_STOP_TIMEOUT_SECS)
                systemctl(runner, 'start', PRIMARY_SERVICE,
                          timeout=SOCKET_START_TIMEOUT_SECS)
                wait_healthy(origin_from_env(env), target_commit)
                runtime = verify_inherited_socket(
                    runner, origin_from_env(env), token,
                    expected_commit=target_commit, expected_dir=target)
            except (OSError, RuntimeFailure, PreflightError, urllib.error.URLError) as error:
                return _rollback_incomplete_release(layout, runner, receipt, env, token,
                                                    f'target recovery failed: {error}')
        try:
            wait_ordered_observer(layout, 'primary', env, target, origin_from_env(env), runtime['pid'])
        except (OSError, RuntimeFailure, PreflightError) as error:
            return _rollback_incomplete_release(layout, runner, receipt, env, token,
                                                f'ordered recovery failed: {error}')
        write_release_receipt(layout, {**receipt, 'phase': 'committed',
                                       'reconciled': True, 'runtime': runtime})
        return {'recovered': True, 'action': 'finish', 'phase': 'committed'}

    if current == previous and re.fullmatch(r'[0-9a-f]{40}', previous_commit):
        if not _runtime_matches(runtime, previous_commit, previous):
            return _rollback_incomplete_release(layout, runner, receipt, env, token,
                                                'restore previous writer')
        write_release_receipt(layout, {**receipt, 'phase': 'rolled-back',
                                       'reconciled': True,
                                       'reconcile_reason': 'pointer never left previous slot'})
        return {'recovered': True, 'action': 'rollback', 'phase': 'rolled-back'}

    write_release_receipt(layout, {**receipt, 'phase': 'manual-required',
                                   'reconciled': True,
                                   'reconcile_reason': 'current pointer does not match receipt slots'})
    raise RuntimeFailure('incomplete release current pointer is ambiguous')


def running_release(layout: Layout, runner, name: str) -> Path:
    """The installed slot whose binary the active instance runs right now."""
    identity = service_identity(runner, layout.unit_instance(name))
    executable = identity.get('executable') or ''
    for slot in sorted(layout.versions_root().iterdir()):
        if (not slot.is_symlink() and re.fullmatch(r'[0-9a-f]{40}-[1-9][0-9]*', slot.name)
                and executable == os.path.realpath(slot / 'bin' / 'gptadmin-node')):
            if identity.get('active') and identity.get('pid'):
                return slot
    raise PreflightError(f'{name} does not run an installed release')


def settle_release(layout: Layout, runner, names: list) -> str:
    """Prove which release serves after a failed or interrupted update and close
    what that update left open; return its commit, raise while it is unproven.

    The running processes are the evidence: one installed slot, their own version
    answers, open drain gates and, for a socket instance, an idle inherited
    listener. Only then may the pointer and the update journal follow them. No
    process is started, stopped or replaced here."""
    with lifecycle_lock(layout):
        slots = {running_release(layout, runner, name) for name in names}
        if len(slots) != 1:
            raise PreflightError('instances run different releases')
        slot = slots.pop()
        commit = _manifest_for_dir(slot).get('git_commit')
        if not isinstance(commit, str) or not slot.name.startswith(commit + '-'):
            raise PreflightError('running release has no verified identity')
        for name in names:
            env = read_installed_env(layout, name)
            token = read_admin_token(layout, name, env)
            origin = origin_from_env(env)
            status, version = http_json('GET', origin + '/version', timeout=HTTP_CALL_TIMEOUT_SECS)
            if status != 200 or not isinstance(version, dict) or version.get('git_commit') != commit:
                raise PreflightError(f'{name} does not confirm its version')
            status, drain = http_json('POST', origin + DRAIN_ENDPOINT, token=token, body={'action': 'status'},
                                      timeout=DRAIN_HTTP_TIMEOUT_SECS)
            if status != 200 or not isinstance(drain, dict) or drain.get('draining') is not False:
                raise PreflightError(f'{name} still drains')
            if socket_unit_path(name).is_file():
                inherited = (verify_inherited_socket(runner, origin, token, commit, slot) if name == 'primary'
                             else verify_inherited_socket_for(runner, name, env, origin, token, commit, slot))
                if inherited['handoff'].get('state') != 'idle':
                    raise PreflightError(f'{name} still hands off its listener')
        journal = layout.release_receipt('primary')
        receipt = json.loads(journal.read_text()) if journal.is_file() else {}
        before = (receipt.get('previous_dir'), receipt.get('previous_commit')) == (slot.name, commit)
        after = (receipt.get('target_dir'), receipt.get('target_commit')) == (slot.name, commit)
        unfinished = bool(receipt) and receipt.get('phase') not in ('committed', 'rolled-back')
        if unfinished and not (before or after):
            raise PreflightError('release journal names other releases')
        pending = layout.opt_root / 'pending-previous'
        if current_target(layout) != slot:
            # An update died between moving the pointer and restarting.
            if not (pending.is_symlink() and pending.resolve() == slot.resolve() or unfinished and before):
                raise PreflightError('current pointer names a release this update did not install')
            switch_current(layout, slot)
        if pending.is_symlink():
            if pending.resolve() != slot.resolve() and pending.resolve().is_dir():
                atomic_link(layout.previous_link(), pending.resolve())  # rollback goes to the release just replaced
            pending.unlink()
        if unfinished:
            write_release_receipt(layout, {**receipt, 'phase': 'rolled-back' if before else 'committed',
                                           'settled_from': receipt['phase']})
        return commit


def reconcile_stale_artifacts(layout: Layout, runner=None, env: dict | None = None,
                              token: str | None = None,
                              *, max_age_seconds: int = 3600) -> dict:
    """Archive only proven superseded updater state and orphan staging dirs."""
    now = time.time()
    removed = []
    receipt_path = layout.release_receipt('primary')
    active_phases = {'staged', 'canary', 'handoff', 'switching', 'starting'}
    if receipt_path.is_file():
        try:
            if json.loads(receipt_path.read_text()).get('phase') in active_phases:
                return {'removed': [], 'reason': 'deployment-active'}
        except (OSError, ValueError):
            return {'removed': [], 'reason': 'receipt-unreadable'}

    current = current_target(layout)
    current_manifest = _manifest_for_dir(current)
    live_commit = str(current_manifest.get('git_commit', ''))
    live_build = current_manifest.get('build_version')
    if runner is not None and env and token:
        runtime = _runtime_snapshot(layout, runner, env, token)
        if not _runtime_matches(runtime, live_commit, current):
            return {'removed': [], 'reason': 'live-runtime-unverified'}

    # Age is not proof that a staged release is unused. Reservation owns cleanup.

    hold = layout.state('autoupdate') / 'hold.json'
    if hold.is_file() and now - hold.stat().st_mtime > max_age_seconds:
        try:
            record = json.loads(hold.read_text())
        except (OSError, ValueError):
            record = None
        source = str(record.get('source', '')) if isinstance(record, dict) else ''
        held_builds = []
        if re.fullmatch(r'[0-9a-f]{40}', source):
            for candidate in layout.versions_root().glob(source + '-*'):
                manifest = _manifest_for_dir(candidate)
                if isinstance(manifest.get('build_version'), int):
                    held_builds.append(manifest['build_version'])
        known_reason = isinstance(record, dict) and record.get('reason') in {
            'manager_update_failed_review_required', 'manager_cleanup_unverified',
            'verified_runtime_but_helper_refresh_failed', 'manager_in_progress'}
        same_instance = isinstance(record, dict) and record.get('instance', 'primary') == 'primary'
        strictly_newer = (re.fullmatch(r'[0-9a-f]{40}', live_commit) is not None
                          and source and source != live_commit
                          and isinstance(live_build, int) and held_builds
                          and live_build > max(held_builds))
        if known_reason and same_instance and strictly_newer:
            archive = hold.with_name('hold.archived-' + str(int(now)) + '.json')
            os.replace(hold, archive)
            removed.append(str(archive))
    return {'removed': removed}


def canary_environment(env: dict, root: Path, port: int) -> dict:
    secret = secrets.token_hex(32)
    origin = f'http://127.0.0.1:{port}'
    state = root / 'state'
    home = root / 'home'
    home.mkdir(mode=0o700, parents=True)
    return {
        'PATH': '/usr/bin:/bin', 'HOME': str(home), 'LANG': 'C.UTF-8',
        'PYTHONDONTWRITEBYTECODE': '1',
        'GPTADMIN_HUB_HOST': '127.0.0.1', 'GPTADMIN_HUB_PORT': str(port),
        'GPTADMIN_CONFIG_DIR': str(root / 'config'), 'GPTADMIN_ROOT': str(root),
        'CTL_TOKEN': secret, 'SHELL_TOKEN': secret,
        'PUBLIC_ORIGIN': origin, 'MCP_RESOURCE': origin,
        'GPTADMIN_AUTH_MODE': 'writer', 'GPTADMIN_NODE_PEERS': '{}',
        'SHELL_NAME': 'gptadmin-isolated-canary',
        'SHELL_IDENTITY_DIR': str(state / 'identity'),
        'SHELL_SPOOL_DIR': str(state / 'spool'),
        'SHELL_OUTBOX_DIR': str(state / 'outbox'),
        'SHELL_DEFAULT_USER': pwd.getpwuid(os.geteuid()).pw_name,
        'SHELL_DEFAULT_HOME': str(home), 'SHELL_DEFAULT_CWD': str(home),
        'SHELLMCP_SELF_REPAIR_DISABLE': '1', 'ROOTD_AUTO_UPDATE': '0',
    }


def sanitize_canary_result(result: dict) -> dict:
    return {'ok': bool(result.get('ok')), 'version': result.get('version'),
            'handoff_capable': bool(result.get('handoff_capable'))}

def canary_candidate(candidate: Path, expected_commit: str, env: dict) -> dict:
    """Run a real candidate in a private root with synthetic credentials only."""
    base = Path('/tmp/opencode')
    base.mkdir(mode=0o700, parents=True, exist_ok=True)
    root = Path(tempfile.mkdtemp(prefix='gptadmin-node-canary-', dir=base))
    process = None
    try:
        (root / 'config').mkdir(mode=0o700)
        (root / 'state').mkdir(mode=0o700)
        with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as probe:
            probe.bind(('127.0.0.1', 0))
            port = probe.getsockname()[1]
        child = canary_environment(env, root, port)
        process = subprocess.Popen([str(candidate / 'bin' / 'gptadmin-node')], env=child,
                                   stdout=subprocess.DEVNULL, stderr=subprocess.PIPE,
                                   start_new_session=True)
        version = wait_healthy(f'http://127.0.0.1:{port}', expected_commit, timeout=15)
        status, payload = http_json('GET', f'http://127.0.0.1:{port}' + HANDOFF_ENDPOINT,
                                    token=child['CTL_TOKEN'], timeout=HTTP_CALL_TIMEOUT_SECS)
        if status != 412 or not isinstance(payload, dict):
            raise PreflightError('candidate does not expose the socket handoff capability')
        return sanitize_canary_result({'ok': True, 'version': version.get('git_commit'),
                                       'handoff_capable': True})
    except (OSError, RuntimeFailure, PreflightError, urllib.error.URLError) as error:
        raise PreflightError(f'isolated candidate canary failed: {error}') from None
    finally:
        if process is not None:
            try:
                process.terminate()
                process.wait(timeout=5)
            except (OSError, subprocess.TimeoutExpired):
                try:
                    process.kill()
                    process.wait(timeout=2)
                except (OSError, subprocess.TimeoutExpired):
                    pass
        shutil.rmtree(root, ignore_errors=True)


def socket_unit_ready(runner) -> bool:
    active = runner.run(['systemctl', 'is-active', PRIMARY_SOCKET_UNIT], timeout=5)
    if active.returncode != 0 or active.stdout.strip() != 'active':
        return False
    listening = runner.run(['systemctl', 'show', PRIMARY_SOCKET_UNIT, '-p', 'Listen', '--value'], timeout=5)
    return listening.returncode == 0 and '127.0.0.1:9001' in listening.stdout


def socket_unit_name(name: str) -> str:
    return PRIMARY_SOCKET_UNIT if name == 'primary' else f'gptadmin-node@{name}.socket'


def socket_unit_path(name: str) -> Path:
    # A concrete per-instance socket file: each instance owns its own address.
    return SOCKET_UNIT_PATH if name == 'primary' else Path('/etc/systemd/system') / socket_unit_name(name)


def socket_bind(env: dict) -> str:
    host = env.get('GPTADMIN_HUB_HOST', '127.0.0.1')
    if host == 'localhost':
        host = '127.0.0.1'
    if '%' in host:
        raise ValueError('socket address must be an unscoped IP literal')
    address = ipaddress.ip_address(host.removeprefix('[').removesuffix(']'))
    port = int(env.get('GPTADMIN_HUB_PORT', '9001'))
    if not 1 <= port <= 65535:
        raise ValueError('socket port out of range')
    return f'[{address}]:{port}' if address.version == 6 else f'{address}:{port}'


def socket_unit_ready_for(runner, name: str, env: dict) -> bool:
    unit = socket_unit_name(name)
    active = runner.run(['systemctl', 'is-active', unit], timeout=5)
    if active.returncode != 0 or active.stdout.strip() != 'active':
        return False
    listening = runner.run(['systemctl', 'show', unit, '-p', 'Listen', '--value'], timeout=5)
    return listening.returncode == 0 and socket_bind(env) in listening.stdout.split()


def socket_activation_enabled(runner, origin: str | None = None,
                              token: str | None = None) -> bool:
    if not socket_unit_ready(runner) or not origin or not token:
        return False
    try:
        status, payload = http_json('GET', origin + HANDOFF_ENDPOINT, token=token,
                                    timeout=HTTP_CALL_TIMEOUT_SECS)
    except (OSError, urllib.error.URLError):
        return False
    return (status == 200 and isinstance(payload, dict)
            and payload.get('socket_inherited') is True
            and payload.get('state') == 'idle')


def writer_handoff(origin: str, token: str, operation_id: str,
                   wait_seconds: int = 75, lease_seconds: int = 120) -> dict:
    """Begin the terminal handoff exactly once; a lost response is unknown.

    begin fences the writer by pausing the shared listener and returns ready
    immediately: systemd's socket backlog queues new connections for the
    successor, the graceful stop finishes in-flight work, and durable queued
    work is recovered from the shared task store. wait_seconds is retained
    for API compatibility; ready never depends on drain counters (the
    executor shares this listener, so they cannot reach zero while paused).
    """
    body = {'action': 'begin', 'operation_id': operation_id,
            'wait_seconds': wait_seconds, 'lease_seconds': lease_seconds}
    try:
        status, payload = http_json('POST', origin + HANDOFF_ENDPOINT, token=token,
                                    body=body, timeout=max(DRAIN_HTTP_TIMEOUT_SECS,
                                                           wait_seconds + 5))
    except (OSError, urllib.error.URLError) as error:
        raise RuntimeFailure('writer handoff outcome unknown; restart the current writer before retry') from error
    if not 200 <= status < 300 or not isinstance(payload, dict):
        raise RuntimeFailure(f'writer handoff failed: HTTP {status}')
    if (payload.get('ready') is not True or payload.get('state') != 'ready'
            or payload.get('operation_id') != operation_id
            or payload.get('socket_inherited') is not True):
        raise RuntimeFailure('writer handoff did not return the exact ready operation')
    if not re.fullmatch(r'[0-9a-f]{32}', str(payload.get('lease_id', ''))):
        raise RuntimeFailure('writer handoff lease receipt is missing')
    return payload


def service_identity(runner, unit: str) -> dict:
    result = runner.run(['systemctl', 'show', unit, '-p', 'MainPID', '-p', 'ActiveState'], timeout=5)
    fields = dict(line.split('=', 1) for line in result.stdout.splitlines() if '=' in line)
    pid = int(fields.get('MainPID', '0') or 0)
    executable = ''
    if pid:
        try:
            executable = os.path.realpath(f'/proc/{pid}/exe')
        except OSError:
            pass
    return {'pid': pid, 'active': fields.get('ActiveState') == 'active',
            'executable': executable}


def verify_inherited_socket(runner, origin: str, token: str,
                            expected_commit: str | None = None,
                            expected_dir: Path | None = None) -> dict:
    identity = service_identity(runner, PRIMARY_SERVICE)
    pid = identity['pid']
    if not identity.get('active') or not pid:
        raise PreflightError('primary writer has no active MainPID')
    if not socket_unit_ready(runner):
        raise PreflightError('canonical primary socket unit is not active and listening')
    if expected_dir is not None:
        expected_executable = os.path.realpath(expected_dir / 'bin' / 'gptadmin-node')
        if identity.get('executable') != expected_executable:
            raise PreflightError('primary writer executable does not match current slot')
    status, handoff = http_json('GET', origin + HANDOFF_ENDPOINT, token=token,
                                timeout=HTTP_CALL_TIMEOUT_SECS)
    if status != 200 or not isinstance(handoff, dict) or handoff.get('socket_inherited') is not True:
        raise PreflightError('primary writer did not confirm inherited socket capability')
    status, version = http_json('GET', origin + '/version', timeout=HTTP_CALL_TIMEOUT_SECS)
    if status != 200 or not isinstance(version, dict):
        raise PreflightError('primary writer version is unavailable')
    if expected_commit and version.get('git_commit') != expected_commit:
        raise PreflightError('primary writer commit does not match expected release')
    return {'pid': pid, 'socket_unit': PRIMARY_SOCKET_UNIT,
            'executable': identity.get('executable'),
            'git_commit': version.get('git_commit'), 'handoff': handoff}


def verify_inherited_socket_for(runner, name: str, env: dict, origin: str, token: str,
                                expected_commit: str | None = None,
                                expected_dir: Path | None = None) -> dict:
    unit = f'gptadmin-node@{name}.service'
    identity = service_identity(runner, unit)
    if not identity.get('active') or not identity['pid']:
        raise PreflightError(f'{name} writer has no active MainPID')
    if not socket_unit_ready_for(runner, name, env):
        raise PreflightError(f'{name} socket unit is not active and listening')
    if expected_dir is not None and identity.get('executable') != os.path.realpath(expected_dir / 'bin' / 'gptadmin-node'):
        raise PreflightError(f'{name} writer executable does not match current slot')
    status, handoff = http_json('GET', origin + HANDOFF_ENDPOINT, token=token, timeout=HTTP_CALL_TIMEOUT_SECS)
    if status != 200 or not isinstance(handoff, dict) or handoff.get('socket_inherited') is not True:
        raise PreflightError(f'{name} writer did not confirm inherited socket capability')
    status, version = http_json('GET', origin + '/version', timeout=HTTP_CALL_TIMEOUT_SECS)
    if status != 200 or not isinstance(version, dict) or (expected_commit and version.get('git_commit') != expected_commit):
        raise PreflightError(f'{name} writer version verification failed')
    return {'pid': identity['pid'], 'socket_unit': socket_unit_name(name),
            'executable': identity.get('executable'), 'git_commit': version.get('git_commit'), 'handoff': handoff}


def deadline_candidate_record(layout, name, current, candidate, manifest):
    source = _manifest_for_dir(current).get('git_commit')
    if (not isinstance(source, str) or not re.fullmatch('[0-9a-f]{40}', source)
            or not re.fullmatch(manifest['git_commit'] + r'-[1-9][0-9]*', candidate.name)):
        raise PreflightError('unverified deadline candidate identity')
    return {'schema': 1, 'instance': name, 'restored_dir': current.name,
            'restored_commit': source,
            'candidate_dir': candidate.name, 'candidate_commit': manifest['git_commit'],
            'candidate_identity': release_identity(manifest)}


def write_deadline_candidate_record(layout, name, current, candidate, manifest):
    """Record the exact otherwise-implicit failed fallback after legacy rollback."""
    path = layout.state(name) / 'deadline-retry-candidate.json'
    record = deadline_candidate_record(layout, name, current, candidate, manifest)
    if os.path.lexists(path):
        if (path.is_symlink() or not path.is_file() or path.stat().st_uid != os.geteuid()
                or path.stat().st_mode & 0o077 or path.stat().st_size > 65536):
            raise PreflightError('unsafe deadline candidate record')
        try:
            prior = json.loads(path.read_text())
        except ValueError as error:
            raise PreflightError('unrecognized deadline candidate record') from error
        if not isinstance(prior, dict) or set(prior) != set(record) or prior.get('schema') != 1 or prior.get('instance') != name:
            raise PreflightError('unrecognized deadline candidate record')
    path.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
    if (path.parent.is_symlink() or path.parent.stat().st_uid != os.geteuid()
            or path.parent.stat().st_mode & 0o022):
        raise PreflightError('unsafe deadline candidate record directory')
    temp = path.with_name(f'.{path.name}.new-{os.getpid()}-{secrets.token_hex(6)}')
    fd = os.open(temp, os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, 0o600)
    try:
        with os.fdopen(fd, 'w') as stream:
            json.dump(record, stream)
            stream.flush()
            os.fsync(stream.fileno())
        os.replace(temp, path)
        fd = os.open(path.parent, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
        try:
            os.fsync(fd)
        finally:
            os.close(fd)
    finally:
        temp.unlink(missing_ok=True)


def deadline_candidate_record_matches(layout, name, current, candidate, manifest):
    path = layout.state(name) / 'deadline-retry-candidate.json'
    try:
        if (path.is_symlink() or not path.is_file() or path.stat().st_uid != os.geteuid()
                or path.stat().st_mode & 0o077 or path.stat().st_size > 65536):
            return False
        return json.loads(path.read_text()) == deadline_candidate_record(layout, name, current, candidate, manifest)
    except (OSError, ValueError):
        return False


def reusable_release_slot(layout, name, manifest):
    """Choose identical, inactive installed bytes; never overwrite or remove them."""
    commit = manifest.get('git_commit')
    if not isinstance(commit, str) or not re.fullmatch('[0-9a-f]{40}', commit):
        raise PreflightError('invalid candidate source for release reuse')
    root = layout.versions_root()
    exact = []
    candidates = [path for path in sorted(root.iterdir())
                  if re.fullmatch(commit + r'-[1-9][0-9]*', path.name)]
    if len(candidates) > 64:
        raise PreflightError('too many candidate slots to establish exact safe reuse')
    for path in candidates:
        info = path.lstat()
        if (not stat.S_ISDIR(info.st_mode) or info.st_uid != os.geteuid()
                or info.st_mode & 0o022 or path.is_mount()):
            raise PreflightError('unsafe candidate release slot')
        # Full manifest closure, file hashes and modes; not merely commit-name.
        if checked_release(path) == manifest:
            exact.append(path)
    if not exact:
        return None
    if os.path.lexists(layout.previous_link()) and not layout.previous_link().is_symlink():
        raise PreflightError('unsafe previous release pointer')
    slots = release_slots(layout)
    current, previous = slots['current'], slots['previous']
    if current is None:
        raise PreflightError('cannot reuse release without current identity')
    implicit = None
    if previous is None or previous == current:
        implicit = select_rollback_dir(root, current, None)
    try:
        paths = {path: str(path.resolve()) for path in exact}
        in_use = set()
        for ref in release_process_paths():
            in_use.update(path for path, resolved in paths.items() if resolved in ref)
    except (OSError, PreflightError) as error:
        raise PreflightError('candidate process inventory unavailable') from error
    for path in exact:
        if path.resolve() in (current, previous) or path in in_use:
            continue
        if path == implicit:
            # A failed candidate may be newest after rollback, but that is
            # not an actual old rollback slot. Require exact terminal proof.
            source = _manifest_for_dir(current).get('git_commit')
            if not (deadline_release_receipt_matches(layout, name, current.name, source,
                                                     'rolled-back', commit, path.name)
                    or deadline_candidate_record_matches(layout, name, current, path, manifest)):
                continue
        return path
    return None  # every identical slot is current, protected or in use: unpack another


def capture_completed_staging_owner(layout, staging, owner):
    """The exclusive verified extraction returned successfully under the lock."""
    if owner:
        return
    root, info = layout.versions_root().lstat(), staging.lstat()
    if (not stat.S_ISDIR(info.st_mode) or info.st_uid != os.geteuid()
            or info.st_mode & 0o022 or staging.is_mount()):
        raise PreflightError('unverified completed staging identity')
    owner.update(identity=(info.st_dev, info.st_ino), root_identity=(root.st_dev, root.st_ino))


def release_slot(layout: Layout, staging: Path, commit: str, rollback: bool) -> Path:
    if rollback:
        if staging.is_symlink() or staging.resolve().parent != layout.versions_root().resolve():
            raise PreflightError('rollback slot must be an installed version')
        return staging
    final = next_version_dir(layout.versions_root(), commit)
    os.rename(staging, final)
    return final


CPU_DROPIN = '[Service]\nDelegate=cpu memory\nCPUQuota=\nEnvironment=GPTADMIN_NODE_BUDGET=1\n'


def sync_cpu_budget(layout, runner, unit, version):
    # Only override the selected instance. Removing this file restores the
    # original service quota for a legacy binary, including failed handoffs.
    path = layout.unit_path.parent / (unit + '.d') / 'zzzzzz-node-cpu.conf'
    split = _manifest_for_dir(version).get('node_cpu_leaves') is True
    if path.is_symlink() or (path.exists() and path.read_text() != CPU_DROPIN):
        raise PreflightError(f'unrecognized Full CPU drop-in: {path}')
    if split and not path.exists():
        atomic_write(path, CPU_DROPIN, 0o644)
    elif not split and path.exists():
        path.unlink()
    else:
        return
    systemctl(runner, 'daemon-reload')


def require_planned(result, message):
    if result is not True:
        raise RuntimeFailure(message)


class PlannedWriterDrainAck:
    """Exact reader fence readback from a trusted current-writer transport.

    The caller supplies immutable expectations from the already authenticated
    local process and authority checks, and an authenticated writer observer.
    This checker grants no access. There is deliberately no production provider
    that converts a generic membership row or self-reported PID into proof.
    """
    def __init__(self, expected, observe, *, wall=time.time, monotonic=time.monotonic):
        writer, member = expected.get("writer", {}), expected.get("member", {})
        for identity in (writer, member):
            if (not isinstance(identity, dict) or type(identity.get("pid")) is not int
                    or identity["pid"] <= 0 or not re.fullmatch(r"[a-f0-9]{32}", str(identity.get("invocation")))
                    or not re.fullmatch(r"[a-f0-9]{40}", str(identity.get("git_commit")))
                    or type(identity.get("authority_generation")) is not int or identity["authority_generation"] <= 0
                    or not identity.get("node_id")):
                raise PreflightError("planned reader requires exact writer and member instance expectations")
        if (writer["node_id"] == member["node_id"] or writer["authority_generation"] != member["authority_generation"]
                or not member.get("executor_id") or not member.get("executor_fingerprint")
                or not re.fullmatch(r"[a-f0-9]{32}", str(expected.get("drain_nonce")))):
            raise PreflightError("planned reader requires an enrolled executor and one drain nonce in the writer generation")
        self._expected = json.dumps(expected, sort_keys=True)
        self._observe = observe
        self._wall, self._monotonic = wall, monotonic

    def verify(self):
        message = "fresh exact writer drain acknowledgement is unavailable; keeping the old instance"
        challenge = secrets.token_hex(16)
        deadline = self._monotonic() + 2
        try:
            # A real provider must apply this deadline to its own
            # authenticated transport; a timed-out/cancelled read never retries.
            proof = self._observe({"challenge": challenge, "expected": json.loads(self._expected),
                                   "deadline_monotonic": deadline})
        except Exception as error:
            raise RuntimeFailure(message) from error
        now = self._wall()
        if (self._monotonic() >= deadline or not isinstance(proof, dict)
                or proof.get("schema") != "gptadmin.planned-writer-drain-ack/v1"
                or proof.get("challenge") != challenge
                or json.dumps(proof.get("expectation"), sort_keys=True) != self._expected
                or proof.get("member_state") != "draining" or proof.get("write_admission_closed") is not True
                or type(proof.get("observed_at")) is not int or not now-2 <= proof["observed_at"] <= now
                or type(proof.get("lease_expires_at")) is not int or proof["lease_expires_at"] < now+3):
            raise RuntimeFailure(message)


def managed_reader_planned_transaction(steps, persist, writer_drain_ack):
    """Controller-only reader lifecycle; not installed updater admission."""
    if not isinstance(writer_drain_ack, PlannedWriterDrainAck):
        raise PreflightError("planned reader requires a trusted writer proof verifier")
    if not callable(getattr(steps, "pre_drain", None)) or not callable(getattr(steps, "undo_drain", None)):
        raise PreflightError("planned reader requires reversible local admission drain")
    return managed_planned_transaction(steps, persist, _reader_writer_ack=writer_drain_ack)


def managed_planned_transaction(steps, persist, *, _reader_writer_ack=None):
    """Drive an opted-in, supervised cutover; persist intent before each effect.

    The caller holds the lifecycle lock and supplies one authorized old writer,
    one independently supervised successor and a persistent ingress. A phase
    journal permits conservative recovery after a lost controller; never retry
    an uncertain retirement, activation, or operation through this function.
    """
    candidate = None
    draining = holding = retiring = released = False
    try:
        require_planned(steps.old_serving(), "old route not serving before handoff")
        if getattr(steps, "pre_drain", None) is not None:
            persist("draining", candidate)
            draining = True
            require_planned(steps.pre_drain(), "previous planned writer did not drain before cutover")
        if _reader_writer_ack is not None:
            _reader_writer_ack.verify()
        candidate = steps.prepare()
        persist("prepared", candidate)
        persist("holding", candidate)
        holding = True
        require_planned(steps.hold(), "durable ingress hold was not confirmed")
        persist("retiring", candidate)
        if _reader_writer_ack is not None:
            # Recheck after a potentially slow preparation, ingress hold,
            # and journal flush, immediately before stopping the old process.
            _reader_writer_ack.verify()
        retiring = True
        require_planned(steps.retire_old(), "old runtime retirement was not confirmed")
        persist("activating", candidate)
        require_planned(steps.activate(candidate), "prepared runtime did not activate")
        require_planned(steps.verify_candidate(candidate), "candidate proof failed")
        persist("releasing", candidate)
        released = True
        require_planned(steps.release(), "candidate route release was not confirmed")
        require_planned(steps.verify_public(candidate), "candidate public proof failed")
        persist("committed", candidate)
        return candidate
    except Exception:
        try:
            if released:
                require_planned(steps.hold(), "candidate route could not be re-fenced")
            if candidate is not None:
                require_planned(steps.cancel_candidate(candidate), "candidate shutdown not confirmed")
            if retiring:
                require_planned(steps.restore_old(), "old runtime could not be restored")
            elif draining:
                require_planned(steps.undo_drain(), "old drain cancellation could not be proven")
            if holding:
                require_planned(steps.old_serving(), "restored old route is not serving")
                require_planned(steps.release(), "old route release was not confirmed")
            persist("rolled-back", candidate)
        except Exception as recovery_error:
            persist("manual-required", candidate)
            raise RuntimeFailure("managed planned handoff requires manual recovery") from recovery_error
        raise


class ManagedPreparedProcess:
    """Track a real native unit by invocation/PID, not by the launcher's PID.

    Callers own the service profile, activation policy, loopback route, and
    state lock. Environment files are passed by path rather than disclosing
    their values to the systemd-run command line or service metadata.
    """

    def __init__(self, process, binary, unit, systemd_scope):
        self.process, self.binary, self.unit = process, binary, unit
        self.systemd_scope = systemd_scope
        self.pid, self.invocation, self.origin = 0, "", ""
        self.activation_sent = False

    @classmethod
    def launch(cls, binary, env_files, *, user_scope=False, hostname="127.0.0.1",
               port=0, working_dir=None, extra_properties=(), timeout=12):
        binary = Path(binary).resolve(strict=True)
        if hostname != "127.0.0.1" or not 0 <= port <= 65535:
            raise PreflightError("managed planned candidate requires a loopback listener")
        unit = "gptadmin-node-standby-" + secrets.token_hex(12) + ".service"
        scope = ["--user"] if user_scope else []
        properties = ["TimeoutStopSec=15", "KillMode=control-group", *(extra_properties or ())]
        for env_file in env_files:
            path = Path(env_file)
            info = path.stat()
            if path.is_symlink() or not path.is_file() or info.st_uid != os.geteuid() or info.st_mode & 0o077:
                raise PreflightError("managed standby environment must be a private owner file")
            properties.append("EnvironmentFile=" + str(path.resolve()))
        if working_dir is not None:
            properties.append("WorkingDirectory=" + str(Path(working_dir).resolve(strict=True)))
        command = ["systemd-run", *scope, "--pipe", "--wait", "--quiet",
                   "--service-type=exec", "--unit=" + unit,
                   *("--property=" + p for p in properties), "/usr/bin/env",
                   "-u", "LISTEN_PID", "-u", "LISTEN_FDS", "-u", "LISTEN_FDNAMES",
                   "GPTADMIN_NODE_STANDBY=1", "GPTADMIN_HUB_HOST=127.0.0.1",
                   "GPTADMIN_HUB_PORT=" + str(port), str(binary)]
        process = subprocess.Popen(command, stdin=subprocess.PIPE, stdout=subprocess.PIPE)
        candidate = cls(process, binary, unit, scope)
        try:
            event = candidate._prepared_event(timeout)
            candidate.pid, candidate.invocation = candidate.identity()
            addr = event.get("addr")
            if (event.get("state") != "prepared" or event.get("pid") != candidate.pid or
                    not isinstance(addr, str) or re.fullmatch(r'127\.0\.0\.1:[1-9][0-9]{0,4}', addr) is None
                    or int(addr.rsplit(":", 1)[1]) > 65535
                    or (port and addr != f"127.0.0.1:{port}") or not candidate.alive()):
                raise RuntimeFailure("prepared process identity does not match the supervised unit")
            candidate.origin = "http://" + addr
            return candidate
        except Exception:
            candidate.stop()
            raise

    def _prepared_event(self, timeout):
        fd = self.process.stdout.fileno()
        until = time.monotonic() + timeout
        data = b""
        while len(data) < 512:
            available = until - time.monotonic()
            if available <= 0 or not select.select([fd], [], [], available)[0]:
                raise RuntimeFailure("managed standby did not report prepared")
            chunk = os.read(fd, 512 - len(data))
            if not chunk:
                break
            data += chunk
            if data.endswith(b"\n"):
                event = json.loads(data)
                if isinstance(event, dict):
                    return event
                break
        raise RuntimeFailure("managed standby returned an invalid prepared receipt")

    def identity(self):
        result = subprocess.run(["systemctl", *self.systemd_scope, "show", self.unit,
                                 "-p", "MainPID", "-p", "InvocationID"],
                                stdout=subprocess.PIPE, text=True, timeout=4, check=True)
        values = dict(line.split("=", 1) for line in result.stdout.splitlines())
        return int(values.get("MainPID", "0")), values.get("InvocationID", "")

    def alive(self):
        try:
            return (self.pid > 0 and bool(re.fullmatch(r"[a-f0-9]{32}", self.invocation)) and
                    (self.pid, self.invocation) == self.identity() and
                    Path(f"/proc/{self.pid}/exe").resolve(strict=True) == self.binary)
        except (OSError, ValueError, subprocess.SubprocessError):
            return False

    def activate(self):
        if self.activation_sent or not self.alive():
            return False
        self.activation_sent = True
        self.process.stdin.write(b"ACTIVATE\n")
        self.process.stdin.close()
        return True

    def detach_controller(self):
        if not self.activation_sent or not self.alive():
            raise RuntimeFailure("cannot detach before successful activation")
        self.process.terminate()
        self.process.wait(timeout=4)
        if not self.alive():
            raise RuntimeFailure("managed Full did not survive launcher exit")

    def stop(self):
        result = subprocess.run(["systemctl", *self.systemd_scope, "stop", self.unit],
                                stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=19)
        if self.process.poll() is None:
            self.process.terminate()
            self.process.wait(timeout=4)
        self.process.stdin.close()
        self.process.stdout.close()
        return result.returncode == 0 and not self.alive()


def persist_planned_phase(path, phase, candidate, *, previous_commit, target_commit, restored_slot=None):
    """Durably record routing intent without leaking process environment or credentials."""
    path = Path(path)
    body = json.dumps({
        "schema": "gptadmin.managed-planned/v1", "phase": phase,
        "previous_commit": previous_commit, "target_commit": target_commit,
        **{"candidate_" + key: getattr(candidate, key, None)
           for key in ("pid", "unit", "invocation", "origin")},
        "restored_slot": restored_slot,
    }, sort_keys=True) + chr(10)
    atomic_write(path, body, 0o600)
    with path.open("rb") as stream:
        os.fsync(stream.fileno())
    fd = os.open(path.parent, os.O_RDONLY | os.O_DIRECTORY)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)


def read_planned_profile(path):
    """Select only a preinstalled local, private ingress declared by its owner."""
    path = Path(path)
    if not path.is_absolute() or path.is_symlink() or not path.is_file():
        raise PreflightError("managed planned profile must be an absolute regular file")
    info = path.stat()
    if info.st_uid != os.geteuid() or info.st_mode & 0o077 or info.st_size > 2048:
        raise PreflightError("managed planned profile is not an owner-private bounded file")
    try:
        values = json.loads(path.read_bytes())
        public = urllib.parse.urlsplit(values["public_origin"])
        control = Path(values["bridge_control"])
        if (set(values) != {"schema", "public_origin", "bridge_control"}
                or values["schema"] != "gptadmin.managed-planned-profile/v1"
                or public.geturl() != f"http://127.0.0.1:{public.port}"
                or not 1 <= public.port <= 65535
                or not control.is_absolute() or control.is_symlink() or not control.is_socket()
                or control.stat().st_uid != os.geteuid()
                or control.parent.is_symlink() or control.parent.stat().st_uid != os.geteuid()
                or control.parent.stat().st_mode & 0o022):
            raise ValueError()
    except (ValueError, KeyError, TypeError, OSError):
        raise PreflightError("managed planned profile must reference a local owner-controlled ingress") from None
    return public.geturl(), control


def planned_bridge_request(path, command):
    import struct
    with socket.socket(socket.AF_UNIX) as control:
        control.settimeout(4)
        control.connect(str(path))
        _, uid, _ = struct.unpack("3i", control.getsockopt(socket.SOL_SOCKET, socket.SO_PEERCRED, 12))
        if uid != os.geteuid():
            raise PreflightError("unexpected planned bridge peer owner")
        control.sendall(command.encode("ascii") + b"\n")
        with control.makefile("rb") as stream:
            raw = stream.readline(4097)
    if len(raw) > 4096:
        raise RuntimeFailure("planned bridge status is oversized")
    value = json.loads(raw)
    if value.get("schema") != "gptadmin.bootstrap-bridge/v1" or value.get("route_committed") is not True:
        raise RuntimeFailure("planned bridge has not proven that route changes survived persistence")
    return value


def planned_mcp_receipt(origin, token, task_id):
    protocol = "2026-07-28"
    payload = {"jsonrpc": "2.0", "id": 1, "method": "tasks/get", "params": {
        "taskId": task_id, "_meta": {"io.modelcontextprotocol/protocolVersion": protocol,
        "io.modelcontextprotocol/clientInfo": {"name": "managed-node-updater", "version": "1"},
        "io.modelcontextprotocol/clientCapabilities": {"extensions": {"io.modelcontextprotocol/tasks": {}}}}}}
    request = urllib.request.Request(origin + "/mcp", data=json.dumps(payload).encode(),
        headers={"Authorization": "Bearer " + token, "Content-Type": "application/json",
                 "Accept": "application/json, text/event-stream", "MCP-Protocol-Version": protocol,
                 "Mcp-Method": "tasks/get", "Mcp-Name": task_id})
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
    with opener.open(request, timeout=4) as response:
        raw = response.read(1024 * 1024 + 1)
    if len(raw) > 1024 * 1024:
        raise RuntimeFailure("planned MCP receipt exceeds the admission proof budget")
    reply = json.loads(raw)
    result = reply.get("result")
    if (reply.get("id") != 1 or not isinstance(result, dict) or result.get("taskId") != task_id
            or result.get("status") != "completed"):
        raise RuntimeFailure("planned MCP proof is not the existing completed receipt")
    metadata = dict(result.get("_meta", {}))
    metadata.pop("io.modelcontextprotocol/serverInfo", None)
    return dict(result, _meta=metadata)


class PlannedCapabilityChallenge:
    """One-use correlation for an enrolled capability probe, not admission authority."""

    def __init__(self, expected, *, wall=time.time, monotonic=time.monotonic):
        self._expected = json.dumps(expected, sort_keys=True)
        self._nonce = secrets.token_hex(16)
        self._expires = int(wall()) + 8
        self._deadline = monotonic() + 8
        self._monotonic = monotonic
        self._wall = wall
        self._consumed = False

    def request(self):
        return {"nonce": self._nonce, "expires_unix": self._expires,
                "expected": json.loads(self._expected)}

    def consume(self, proof):
        if self._consumed:
            raise PreflightError("planned capability challenge was already consumed")
        self._consumed = True
        if (self._monotonic() >= self._deadline or self._wall() >= self._expires
                or not isinstance(proof, dict)
                or proof.get("schema") != "gptadmin.planned-capability/v1"
                or proof.get("nonce") != self._nonce or proof.get("expires_unix") != self._expires
                or json.dumps(proof.get("identity"), sort_keys=True) != self._expected
                or proof.get("exact_local_completed_receipt") is not True
                or proof.get("local_write_admission_fence") is not True):
            raise PreflightError("planned capability proof does not match the live challenge")
        return True


def read_managed_planned_record(layout, name):
    path = layout.state(name) / "managed-planned.json"
    if not os.path.lexists(path):
        return None
    if path.is_symlink() or not path.is_file():
        raise PreflightError("managed planned receipt is not a trusted file")
    info = path.stat()
    if info.st_uid != os.geteuid() or info.st_mode & 0o077 or info.st_size > 8192:
        raise PreflightError("managed planned receipt is not owner-private")
    try:
        values = json.loads(path.read_bytes())
        if values.get("schema") != "gptadmin.managed-planned/v1":
            raise ValueError()
        return values
    except (ValueError, AttributeError):
        raise PreflightError("managed planned receipt is invalid") from None


def planned_active_slot(record, revision):
    if not record:
        return None
    phase = record.get("phase")
    if phase == "committed":
        values = {k: record.get("candidate_" + k) for k in ("unit", "pid", "invocation", "origin")}
        commit = record.get("target_commit")
    elif phase == "rolled-back":
        values = record.get("restored_slot")
        commit = record.get("previous_commit")
        if values is None:
            return None
    else:
        raise PreflightError("unfinished planned handoff requires operator recovery; no automatic retry")
    if (commit != revision or not isinstance(values, dict)
            or not re.fullmatch(r"gptadmin-node-standby-[a-f0-9]{24}\.service", str(values.get("unit")))
            or type(values.get("pid")) is not int or values["pid"] <= 0
            or not re.fullmatch(r"[a-f0-9]{32}", str(values.get("invocation")))
            or not re.fullmatch(r"http://127\.0\.0\.1:[1-9][0-9]{0,4}", str(values.get("origin")))):
        raise PreflightError("managed active slot does not match the installed revision")
    return values


def inspect_planned_unit(runner, slot, binary):
    current = service_identity(runner, slot["unit"])
    invocation = systemctl(runner, "show", slot["unit"], "-p", "InvocationID", "--value").stdout.strip()
    if (not current["active"] or current["pid"] != slot["pid"]
            or current["executable"] != str(binary.resolve()) or invocation != slot["invocation"]):
        raise PreflightError("managed slot identity changed; no implicit restart")
    return current


def check_planned_topology(layout, runner, name, current, previous_commit, env, token, profile, task_id):
    public, control = read_planned_profile(profile)
    if not isinstance(task_id, str) or not re.fullmatch(r"[A-Za-z0-9._:-]{1,160}", task_id):
        raise PreflightError("planned update requires an existing receipt ID")
    journal = layout.state(name) / "managed-planned.json"
    record = read_managed_planned_record(layout, name)
    slot = planned_active_slot(record, previous_commit)
    if (layout.opt_root / "pending-previous").exists():
        raise PreflightError("a prior legacy update owns the lifecycle")
    origin = slot["origin"] if slot else origin_from_env(env)
    unit = slot["unit"] if slot else layout.unit_instance(name)
    identity = (inspect_planned_unit(runner, slot, current / "bin/gptadmin-node")
                if slot else service_identity(runner, unit))
    if (not identity["active"] or identity["executable"] != str((current / "bin/gptadmin-node").resolve())
            or Path(f"/proc/{identity['pid']}").stat().st_uid != os.geteuid()
            or origin == public):
        raise PreflightError("installed writer does not match the owner-controlled process and slot")
    mode = planned_bridge_request(control, "status")
    if mode.get("mode") != "forward" or mode.get("upstream") != origin.removeprefix("http://"):
        raise PreflightError("public ingress is not proven to forward to the installed writer")
    status, version = http_json("GET", public + "/version", timeout=3)
    if status != 200 or version.get("git_commit") != previous_commit:
        raise PreflightError("public ingress does not prove the installed writer")
    return public, control, journal, origin, identity, planned_mcp_receipt(public, token, task_id), unit, slot


def planned_process_constraints(pid):
    """Prove the prepared process did not widen the supported runtime's scope."""
    root = Path(f"/proc/{pid}")
    fields = dict(line.split(":", 1) for line in (root / "status").read_text().splitlines() if ":" in line)
    keys = ("Uid", "Gid", "Groups", "CapInh", "CapPrm", "CapEff", "CapBnd",
            "CapAmb", "NoNewPrivs", "Seccomp")
    return (tuple(fields[key].strip() for key in keys),
            tuple(os.readlink(root / "ns" / key) for key in ("mnt", "user", "net", "ipc")),
            (root / "cwd").resolve(strict=True))


def require_planned_update_role(env):
    if env.get("GPTADMIN_AUTH_MODE", "writer") == "reader":
        # A profile declares an ingress, not proof that all live reader
        # ingress is exclusively gated or that its receipt path survives
        # executor drain. Do not silently use the ordinary restart path.
        raise PlannedReaderIncompatibility(
            "planned update cannot safely retire this reader: the installed history lane "
            "is not proven to survive drain and independent admission is not fenced"
        )


def wait_planned_writer_drain(status, drain, reason, read_status, *, deadline,
                              clock=time.monotonic, sleep=time.sleep):
    """Retry only a timed-out observation; a drain mutation has already run once."""
    names = ("active_submissions", "active_callbacks", "unfinished_executions", "outbox_pending")
    timeouts = 0

    def observe(http_status, snapshot):
        if (http_status != 200 or not isinstance(snapshot, dict)
                or snapshot.get("reason") != reason or snapshot.get("draining") is not True
                or type(snapshot.get("ready_to_stop")) is not bool):
            raise RuntimeFailure("previous planned writer drain status proof refused")
        counters = snapshot.get("counters")
        if (not isinstance(counters, dict)
                or any(type(counters.get(key)) is not int or counters[key] < 0 for key in names)):
            raise RuntimeFailure("previous planned writer drain status proof refused")
        pending = {key: counters[key] for key in names if counters[key] > 0}
        if snapshot["ready_to_stop"] == bool(pending):
            raise RuntimeFailure("previous planned writer drain status proof refused")
        return snapshot["ready_to_stop"], pending

    ready, pending = observe(status, drain)
    while True:
        remaining = deadline - clock()
        if remaining <= 0:
            raise RuntimeFailure(
                "previous planned writer drain deadline exhausted "
                f"(status_timeouts={timeouts}, last_verified_pending={pending!r})")
        if ready:
            return True
        sleep(min(.1, remaining))
        remaining = deadline - clock()
        if remaining <= 0:
            continue
        try:
            status, drain = read_status(min(.5, remaining))
        except TimeoutError:
            timeouts += 1
            continue
        except urllib.error.URLError as error:
            if not isinstance(error.reason, TimeoutError):
                raise
            timeouts += 1
            continue
        ready, pending = observe(status, drain)


def update_planned_process_owned(layout, runner, *, name, staging, manifest, current, env,
                                 token, profile, task_id, expected_revision, rollback=False):
    """Explicit process-owned writer cutover behind an existing durable bridge.

    This opt-in path never rewrites installed service definitions, coordinator
    settings, admission, or privileges. Existing installers stay on their
    historical lifecycle unless an administrator provisions the exact bridge.
    """
    require_planned_update_role(env)
    if socket_unit_path(name).exists():
        raise PreflightError("planned process-owned path cannot manage a socket-activated node")
    previous = _manifest_for_dir(current).get("git_commit")
    target = manifest.get("git_commit")
    if (expected_revision != previous or not isinstance(target, str) or target == previous
            or env.get("GPTADMIN_AUTH_MODE", "writer") != "writer"):
        raise PreflightError("planned handoff requires the pinned previous writer revision")
    public, control, journal, origin, old, original, unit, active_slot = check_planned_topology(
        layout, runner, name, current, previous, env, token, profile, task_id)
    env_files = [layout.env_file(name)]
    if name == "primary" and PRIMARY_BASE_ENV_FILE.is_file():
        env_files.insert(0, PRIMARY_BASE_ENV_FILE)
    constraints = planned_process_constraints(old["pid"])
    maximum = systemctl(runner, "show", unit, "-p", "MemoryMax", "--value").stdout.strip()
    if maximum != "infinity" and (not maximum.isdecimal() or int(maximum) <= 0):
        raise PreflightError("managed planned writer has an unsupported memory limit")
    memory_limit = min(int(maximum), 1024**3) if maximum != "infinity" else 1024**3
    # A release opts in through its own protected ingress profile. Preserve
    # caller uid, original environment and working directory; no new sudo.
    final = release_slot(layout, staging, target, rollback)
    restored_slot = None
    drain_reason = "managed-planned:" + target
    drain_attempted = False
    user_scope = getattr(runner, "planned_systemd_user_scope", False)

    def verify_route(url, revision):
        status, value = http_json("GET", url + "/version", timeout=3)
        return status == 200 and value.get("git_commit") == revision

    def hold():
        status = planned_bridge_request(control, "hold")
        end = time.monotonic() + 2
        while status.get("dialing") or status.get("forwarding"):
            if time.monotonic() >= end:
                return False
            time.sleep(.025)
            status = planned_bridge_request(control, "status")
        return status.get("mode") == "hold"

    def start_supervised(binary):
        node = ManagedPreparedProcess.launch(binary, env_files, user_scope=user_scope,
                                            working_dir=constraints[2],
                                            extra_properties=(f"MemoryMax={memory_limit}",))
        try:
            if planned_process_constraints(node.pid) != constraints:
                raise PreflightError("prepared service does not match the existing credentials and isolation")
            return node
        except Exception:
            node.stop()
            raise

    def prepare():
        return start_supervised(final / "bin/gptadmin-node")

    def old_serving():
        return verify_route(origin, previous)

    def pre_drain():
        nonlocal drain_attempted
        if service_identity(runner, unit) != old:
            return False
        status, drain = http_json("GET", origin + DRAIN_ENDPOINT, token=token, timeout=1)
        if status != 200 or drain.get("draining") is not False:
            raise RuntimeFailure(f"previous planned writer drain admission is unavailable (HTTP {status})")
        drain_attempted = True
        status, drain = http_json("POST", origin + DRAIN_ENDPOINT, token=token, timeout=1,
                                  body={"action": "begin", "reason": drain_reason})
        # The old Node still serves ordinary receipt reads throughout drain.
        # Start the short ingress queue only after the actual callback/task
        # flush; never stretch the clients' three-second handoff allowance.
        # This is deliberately before standby launch (whose own TTL is 30 s).
        # An already admitted 1250 queue long poll counts as a callback.
        return wait_planned_writer_drain(
            status, drain, drain_reason,
            lambda timeout: http_json("GET", origin + DRAIN_ENDPOINT, token=token, timeout=timeout),
            deadline=time.monotonic() + 75,
        )

    def undo_drain():
        if not drain_attempted:
            return True
        if service_identity(runner, unit) != old:
            return False
        status, snapshot = http_json("GET", origin + DRAIN_ENDPOINT, token=token, timeout=1)
        if status != 200:
            return False
        if snapshot.get("draining") is False:
            return True
        return snapshot.get("reason") == drain_reason and drain_cancel(origin, token)

    def retire():
        if service_identity(runner, unit) != old:
            raise RuntimeFailure("previous planned writer identity changed before retirement")
        status, drain = http_json("GET", origin + DRAIN_ENDPOINT, token=token, timeout=.5)
        if status != 200 or drain.get("reason") != drain_reason or drain.get("ready_to_stop") is not True:
            raise RuntimeFailure("previous writer no longer proves the prepared drain")
        return systemctl(runner, "stop", unit, timeout=15).returncode == 0

    def activate(candidate):
        if not candidate.alive():
            return False
        restore_ordered_legacy(layout, name, env, current, final)
        switch_current(layout, final, expected_revision=previous)
        return candidate.activate()

    def prove_candidate(candidate):
        wait_healthy(candidate.origin, target, timeout=3)
        wait_ordered_observer(layout, name, env, final, candidate.origin, candidate.pid)
        if not candidate.alive() or planned_mcp_receipt(candidate.origin, token, task_id) != original:
            return False
        upstream = candidate.origin.removeprefix("http://")
        return planned_bridge_request(control, "upstream " + upstream)["upstream"] == upstream

    def release():
        return planned_bridge_request(control, "release")["mode"] == "forward"

    def public_proof(candidate):
        if not (candidate.alive() and verify_route(public, target)
                and planned_mcp_receipt(public, token, task_id) == original):
            return False
        candidate.detach_controller()
        return candidate.alive()

    def restore_old():
        nonlocal origin, restored_slot
        now = current_target(layout)
        if now == final:
            restore_ordered_legacy(layout, name, env, final, current)
            switch_current(layout, current, expected_revision=target)
        elif now != current:
            return False
        if service_identity(runner, unit) == old:
            # A refusal may occur after starting drain but before any stop.
            # Do not cancel a different owner's drain or start a second writer.
            if not undo_drain():
                return False
            restored_slot = active_slot
        elif active_slot:
            # The prior writer's own transient invocation cannot be restarted
            # with a consumed activation pipe. Resume its verified binary as
            # a new supervised invocation while ingress remains held.
            restored = start_supervised(current / "bin/gptadmin-node")
            try:
                require_planned(restored.activate(), "previous planned writer did not activate")
                wait_healthy(restored.origin, previous, timeout=3)
                restored.detach_controller()
                origin = restored.origin
                restored_slot = {key: getattr(restored, key) for key in ("unit", "pid", "invocation", "origin")}
            except Exception:
                restored.stop()
                raise
        else:
            systemctl(runner, "start", unit, timeout=15)
        wait_healthy(origin, previous, timeout=3)
        if planned_mcp_receipt(origin, token, task_id) != original:
            return False
        endpoint = origin.removeprefix("http://")
        return planned_bridge_request(control, "upstream " + endpoint)["upstream"] == endpoint

    from types import SimpleNamespace
    steps = SimpleNamespace(prepare=prepare, old_serving=old_serving, pre_drain=pre_drain,
                            undo_drain=undo_drain, hold=hold, retire_old=retire,
                            activate=activate, verify_candidate=prove_candidate, release=release,
                            verify_public=public_proof, cancel_candidate=lambda c: c.stop(),
                            restore_old=restore_old)
    candidate = managed_planned_transaction(
        steps, lambda phase, node: persist_planned_phase(
            journal, phase, node, previous_commit=previous, target_commit=target,
            restored_slot=restored_slot or active_slot))
    atomic_link(layout.previous_link(), current, versions_root=layout.versions_root())
    return {"ok": True, "mode": "planned-process-owned", "name": name, "unit": candidate.unit,
            "pid": candidate.pid, "git_commit": target, "version_dir": final.name,
            "previous_dir": current.name}


def update_primary_socket_controller(layout: Layout, runner, *, staging: Path,
                                     manifest: dict, env: dict, token: str,
                                     expected_revision: str | None = None, rollback: bool = False,
                                     invitation=None, budget=None) -> dict:
    """Socket-primary release state machine. Caller owns lifecycle_lock."""
    origin = origin_from_env(env)
    if not socket_activation_enabled(runner, origin, token):
        raise PreflightError('primary writer is not running through the canonical socket')
    reconcile_stale_artifacts(layout, runner, env, token)
    recovered = reconcile_release(layout, runner, env, token)
    if recovered.get('action') == 'manual-required':
        raise RuntimeFailure('previous release requires manual recovery')
    require_current_revision(layout, expected_revision)
    current = current_target(layout)
    if current is None:
        raise PreflightError('primary release requires a current version')
    previous_manifest = _manifest_for_dir(current)
    previous_commit = str(previous_manifest.get('git_commit', ''))
    target_commit = str(manifest.get('git_commit', ''))
    if not re.fullmatch(r'[0-9a-f]{40}', previous_commit) or not re.fullmatch(r'[0-9a-f]{40}', target_commit):
        raise PreflightError('release commits are not canonical full SHA values')
    final = release_slot(layout, staging, target_commit, rollback)
    write_release_receipt(layout, {'phase': 'staged', 'previous_dir': current.name,
                                   'previous_commit': previous_commit,
                                   'target_dir': final.name, 'target_commit': target_commit})
    switched = False
    operation_id = 'node-release:' + target_commit
    restore_invitation = None
    try:
        transition_release(layout, 'canary', previous_dir=current.name,
                           previous_commit=previous_commit,
                           target_dir=final.name, target_commit=target_commit)
        canary = canary_candidate(final, target_commit, env)
        handoff = writer_handoff(origin, token, operation_id=operation_id,
                                 wait_seconds=75, lease_seconds=120)
        transition_release(layout, 'handoff', previous_dir=current.name,
                           previous_commit=previous_commit,
                           target_dir=final.name, target_commit=target_commit,
                           handoff=handoff, canary=canary)
        atomic_link(layout.previous_link(), current, versions_root=layout.versions_root())
        transition_release(layout, 'switching', previous_dir=current.name,
                           previous_commit=previous_commit,
                           target_dir=final.name, target_commit=target_commit,
                           handoff=handoff, canary=canary)
        switch_current(layout, final, expected_revision=previous_commit)
        switched = True
        transition_release(layout, 'starting', previous_dir=current.name,
                           previous_commit=previous_commit,
                           target_dir=final.name, target_commit=target_commit,
                           handoff=handoff, canary=canary)
        sync_cpu_budget(layout, runner, PRIMARY_SERVICE, final)
        systemctl(runner, 'stop', PRIMARY_SERVICE, timeout=SOCKET_STOP_TIMEOUT_SECS)
        if invitation:
            restore_invitation = stage_socket_invitation(layout, 'primary', env, invitation)
        restore_ordered_legacy(layout, 'primary', env, current, final)
        systemctl(runner, 'start', PRIMARY_SERVICE, timeout=SOCKET_START_TIMEOUT_SECS)
        version = wait_healthy(origin, target_commit)
        inherited = verify_inherited_socket(runner, origin, token,
                                            expected_commit=target_commit,
                                            expected_dir=final)
        wait_ordered_observer(layout, 'primary', env, final, origin, inherited['pid'])
        transition_release(layout, 'committed', previous_dir=current.name,
                           previous_commit=previous_commit,
                           target_dir=final.name, target_commit=target_commit,
                           canary=canary, handoff=handoff,
                           runtime={'version': version, 'inherited': inherited})
        return {'ok': True, 'mode': 'socket-primary', 'version_dir': final.name,
                'previous_dir': current.name, 'git_commit': target_commit}
    except (OSError, RuntimeFailure, PreflightError, urllib.error.URLError) as error:
        if budget is not None:
            budget.cleanup()
        unambiguous = current_target(layout) in (current, final)
        try:
            if switched or current_target(layout) != current:
                active = current_target(layout)
                active_commit = _manifest_for_dir(active).get('git_commit') if active else None
                switch_current(layout, current, expected_revision=active_commit)
            # Restarting the same previous writer is also the safe recovery for
            # a lost handoff response: PID 1 keeps the public socket queued.
            sync_cpu_budget(layout, runner, PRIMARY_SERVICE, current)
            systemctl(runner, 'stop', PRIMARY_SERVICE, check=False,
                      timeout=SOCKET_STOP_TIMEOUT_SECS)
            if restore_invitation:
                restore_invitation()
            if switched:
                restore_ordered_legacy(layout, 'primary', env, final, current)
            systemctl(runner, 'start', PRIMARY_SERVICE,
                      timeout=SOCKET_START_TIMEOUT_SECS)
            wait_healthy(origin, previous_commit)
            restored = verify_inherited_socket(runner, origin, token,
                                               expected_commit=previous_commit,
                                               expected_dir=current)
            wait_ordered_observer(layout, 'primary', env, current, origin, restored['pid'])
            atomic_link(layout.previous_link(), current,
                        versions_root=layout.versions_root())
            transition_release(layout, 'rolled-back', previous_dir=current.name,
                               previous_commit=previous_commit,
                               target_dir=final.name, target_commit=target_commit,
                               error=str(error))
        except (OSError, RuntimeFailure, PreflightError, urllib.error.URLError) as rollback_error:
            transition_release(layout, 'manual-required', previous_dir=current.name,
                               previous_commit=previous_commit,
                               target_dir=final.name, target_commit=target_commit,
                               error=str(error), rollback_error=str(rollback_error))
            raise RuntimeFailure(f'primary release and rollback failed: {rollback_error}') from None
        if (unambiguous and isinstance(error, UpdateDeadlineExceeded)
                and restored.get('handoff', {}).get('state') == 'idle'):
            try:
                emit_socket_deadline_rollback(layout, 'primary', current, previous_commit,
                                              target_commit, 'socket-primary', origin, token)
            except (OSError, ValueError, RuntimeFailure, PreflightError):
                pass
        raise RuntimeFailure(f'primary release rolled back: {error}') from None


def update_socket_controller(layout: Layout, runner, *, name: str, staging: Path,
                             manifest: dict, env: dict, token: str,
                             expected_revision: str | None = None, rollback: bool = False,
                             invitation=None, budget=None) -> dict:
    """Release any named node through its systemd-owned listening socket."""
    restore_invitation = None
    if name == 'primary':
        return update_primary_socket_controller(layout, runner, staging=staging,
                                                manifest=manifest, env=env, token=token,
                                                expected_revision=expected_revision, rollback=rollback,
                                                invitation=invitation, budget=budget)
    origin = origin_from_env(env)
    if not socket_unit_ready_for(runner, name, env):
        raise PreflightError(f'{name} is not running through its canonical socket')
    reconcile_stale_artifacts(layout, runner, env, token)
    recovered = reconcile_release(layout, runner, env, token)
    if recovered.get('action') == 'manual-required':
        raise RuntimeFailure('previous release requires manual recovery')
    require_current_revision(layout, expected_revision)
    current = current_target(layout)
    if current is None:
        raise PreflightError(f'{name} release requires a current version')
    previous_manifest = _manifest_for_dir(current)
    previous_commit = str(previous_manifest.get('git_commit', ''))
    target_commit = str(manifest.get('git_commit', ''))
    final = release_slot(layout, staging, target_commit, rollback)
    write_release_receipt(layout, {'phase': 'staged', 'instance': name,
                                   'previous_dir': current.name, 'previous_commit': previous_commit,
                                   'target_dir': final.name, 'target_commit': target_commit})
    switched = False
    operation_id = f'node-release:{name}:{target_commit}'
    unit = layout.unit_instance(name)
    try:
        transition_release(layout, 'canary', instance=name, previous_dir=current.name, previous_commit=previous_commit,
                           target_dir=final.name, target_commit=target_commit)
        canary = canary_candidate(final, target_commit, env)
        handoff = writer_handoff(origin, token, operation_id=operation_id, wait_seconds=30, lease_seconds=120)
        transition_release(layout, 'handoff', instance=name, previous_dir=current.name, previous_commit=previous_commit,
                           target_dir=final.name, target_commit=target_commit, handoff=handoff, canary=canary)
        atomic_link(layout.previous_link(), current, versions_root=layout.versions_root())
        transition_release(layout, 'switching', instance=name, previous_dir=current.name, previous_commit=previous_commit,
                           target_dir=final.name, target_commit=target_commit, handoff=handoff, canary=canary)
        switch_current(layout, final, expected_revision=previous_commit)
        switched = True
        transition_release(layout, 'starting', instance=name, previous_dir=current.name, previous_commit=previous_commit,
                           target_dir=final.name, target_commit=target_commit, handoff=handoff, canary=canary)
        sync_cpu_budget(layout, runner, unit, final)
        systemctl(runner, 'stop', unit, timeout=SOCKET_STOP_TIMEOUT_SECS)
        if invitation:
            restore_invitation = stage_socket_invitation(layout, name, env, invitation)
        restore_ordered_legacy(layout, name, env, current, final)
        systemctl(runner, 'start', unit, timeout=SOCKET_START_TIMEOUT_SECS)
        version = wait_healthy(origin, target_commit)
        inherited = verify_inherited_socket_for(runner, name, env, origin, token, target_commit, final)
        wait_ordered_observer(layout, name, env, final, origin, inherited['pid'])
        transition_release(layout, 'committed', instance=name, previous_dir=current.name, previous_commit=previous_commit,
                           target_dir=final.name, target_commit=target_commit, canary=canary, handoff=handoff,
                           runtime={'version': version, 'inherited': inherited})
        return {'ok': True, 'mode': 'socket', 'name': name, 'version_dir': final.name,
                'previous_dir': current.name, 'git_commit': target_commit}
    except (OSError, RuntimeFailure, PreflightError, urllib.error.URLError) as error:
        if budget is not None:
            budget.cleanup()
        unambiguous = current_target(layout) in (current, final)
        try:
            if switched or current_target(layout) != current:
                active = current_target(layout)
                switch_current(layout, current, expected_revision=_manifest_for_dir(active).get('git_commit') if active else None)
            sync_cpu_budget(layout, runner, unit, current)
            systemctl(runner, 'stop', unit, check=False, timeout=SOCKET_STOP_TIMEOUT_SECS)
            if restore_invitation:
                restore_invitation()
            if switched:
                restore_ordered_legacy(layout, name, env, final, current)
            systemctl(runner, 'start', unit, timeout=SOCKET_START_TIMEOUT_SECS)
            wait_healthy(origin, previous_commit)
            restored = verify_inherited_socket_for(runner, name, env, origin, token, previous_commit, current)
            wait_ordered_observer(layout, name, env, current, origin, restored['pid'])
            atomic_link(layout.previous_link(), current, versions_root=layout.versions_root())
            transition_release(layout, 'rolled-back', instance=name, previous_dir=current.name, previous_commit=previous_commit,
                               target_dir=final.name, target_commit=target_commit, error=str(error))
        except (OSError, RuntimeFailure, PreflightError, urllib.error.URLError) as rollback_error:
            transition_release(layout, 'manual-required', instance=name, previous_dir=current.name, previous_commit=previous_commit,
                               target_dir=final.name, target_commit=target_commit, error=str(error), rollback_error=str(rollback_error))
            raise RuntimeFailure(f'release and rollback failed: {rollback_error}') from None
        if (unambiguous and isinstance(error, UpdateDeadlineExceeded)
                and restored.get('handoff', {}).get('state') == 'idle'):
            try:
                emit_socket_deadline_rollback(layout, name, current, previous_commit,
                                              target_commit, 'socket', origin, token)
            except (OSError, ValueError, RuntimeFailure, PreflightError):
                pass
        raise RuntimeFailure(f'release rolled back: {error}') from None

def select_rollback_dir(versions_root: Path, current: Path | None, explicit: str | None) -> Path:
    """--to picks a named version dir; otherwise the most recently used other version."""
    if explicit:
        candidate = versions_root / explicit
        if not candidate.is_dir():
            raise RuntimeFailure(f'rollback target not found: {explicit}')
        return candidate
    best = None
    best_key = None
    for entry in sorted(versions_root.iterdir()):
        if not entry.is_dir() or entry.name.startswith('.'):
            continue
        if current is not None and os.path.realpath(entry) == os.path.realpath(current):
            continue
        key = (entry.stat().st_mtime_ns, entry.name)
        if best_key is None or key > best_key:
            best, best_key = entry, key
    if best is None:
        raise RuntimeFailure('no previous version directory is available for rollback')
    return best


def quote_env_value(value) -> str:
    text = str(value)
    return '"' + text.replace('\\', '\\\\').replace('"', '\\"') + '"'


def render_env_file(values: dict) -> str:
    """Render the systemd EnvironmentFile; known keys first, then any preserved extras."""
    lines = []
    emitted = set()
    for key in ENV_KEY_ORDER:
        if key in values:
            lines.append(f'{key}={quote_env_value(values[key])}')
            emitted.add(key)
    for key in sorted(set(values) - emitted):
        lines.append(f'{key}={quote_env_value(values[key])}')
    return '\n'.join(lines) + '\n'


def parse_env_file(path: Path) -> dict:
    values = {}
    for line in path.read_text().splitlines():
        line = line.strip()
        if not line or line.startswith('#') or line.startswith(';') or '=' not in line:
            continue
        key, _, value = line.partition('=')
        value = value.strip()
        if len(value) >= 2 and value[0] == '"' and value[-1] == '"':
            value = value[1:-1].replace('\\"', '"').replace('\\\\', '\\')
        values[key.strip()] = value
    return values


def write_env_file(path: Path, values: dict) -> None:
    atomic_write(path, render_env_file(values), 0o600)


def merge_preserving(existing: dict, fresh: dict) -> dict:
    """Re-install merge: non-empty configured values win, empty/missing ones take fresh values."""
    merged = dict(fresh)
    for key, value in existing.items():
        if value != '':
            merged[key] = value
    return merged


def user_home(user: str) -> str:
    try:
        return pwd.getpwnam(user).pw_dir
    except KeyError as error:
        raise PreflightError(f'default OS user {user!r} does not exist') from None


def regular_users() -> list[str]:
    """Login accounts a person uses: uid >= 1000, existing home, real shell."""
    found = []
    for entry in pwd.getpwall():
        if entry.pw_uid >= 1000 and entry.pw_name != 'nobody' and os.path.isdir(entry.pw_dir) \
                and not entry.pw_shell.endswith(('nologin', 'false')):
            found.append(entry.pw_name)
    return found


def resolve_default_user(environ: dict, user_exists=None, regulars=None) -> str:
    """Account for ordinary node commands. Order: explicit choice, the invoking
    non-root user (install.sh exports SHELLMCP_DEFAULT_USER from SUDO_USER), the
    only regular account on the machine; root only when the machine has no
    regular user. Root stays reachable via run_as_user=root or sudo."""
    if user_exists is None:
        def user_exists(name):
            try:
                pwd.getpwnam(name)
                return True
            except KeyError:
                return False
    for key in ('GPTADMIN_NODE_DEFAULT_USER', 'SHELLMCP_DEFAULT_USER', 'SUDO_USER'):
        name = (environ.get(key) or '').strip()
        if name and name != 'root' and user_exists(name):
            return name
    candidates = (regulars or regular_users)() if callable(regulars) or regulars is None else list(regulars)
    return candidates[0] if len(candidates) == 1 else 'root'


def build_env_values(*, name: str, layout: Layout, bind_host: str, bind_port: int,
                     token: str, admin_password: str | None, public_origin: str | None,
                     node_public_url: str | None, seed: str | None, peers: str | None,
                     default_user: str, default_home: str) -> dict:
    state_dir = layout.state(name)
    config_dir = layout.config(name)
    values = {
        'SHELL_TOKEN': token,
        'CTL_TOKEN': token,
        'GPTADMIN_HUB_HOST': bind_host,
        'GPTADMIN_HUB_PORT': str(bind_port),
        'GPTADMIN_ROOT': str(layout.current_link()),
        'GPTADMIN_CONFIG_DIR': str(config_dir),
        'GPTADMIN_ENV_FILE': str(config_dir / 'gptadmin.env'),
        'GPTADMIN_AUTH_MODE': 'reader',
        'SHELL_NAME': name,
        'SHELL_IDENTITY_DIR': str(state_dir),
        'SHELL_SPOOL_DIR': str(layout.spool_dir(name)),
        'SHELL_OUTBOX_DIR': str(layout.outbox_dir(name)),
        'SHELL_DEFAULT_USER': default_user,
        'SHELL_DEFAULT_CWD': default_home,
        'SHELL_DEFAULT_HOME': default_home,
        'SHELLMCP_SELF_REPAIR_DISABLE': '1',
        'ROOTD_AUTO_UPDATE': '0',
        'SHELL_SERVICE_NAME': layout.unit_instance(name),
        'ROOTD_SERVICE_NAME': layout.unit_instance(name),
        'GPTADMIN_NODE_IDENTITY': str(layout.identity_file(name)),
        'GPTADMIN_NODE_SEED': seed or '',
        'GPTADMIN_NODE_PEERS': peers or '',
        # GPTADMIN_AUTH_SOURCE_ID is the writer's local server_id. The reader
        # binary refuses to boot without it; the value lands after join succeeds
        # because only then is the writer identity trustworthy.
        'GPTADMIN_AUTH_SOURCE_ID': '',
    }
    if admin_password:
        values['ADMIN_PASSWORD'] = admin_password
    if public_origin:
        values['PUBLIC_ORIGIN'] = public_origin
    if node_public_url:
        values['GPTADMIN_NODE_PUBLIC_URL'] = node_public_url
    return values


def render_unit_template(layout: Layout) -> str:
    return f'''[Unit]
Description=Bez Hands Full %i
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=root
EnvironmentFile=-{layout.config_root}/%i/grepmesh-browser.env
EnvironmentFile={layout.config_root}/%i/gptadmin.env
Environment=CREDENTIALS_DIRECTORY={layout.config_root}/credentials
Delegate=cpu memory
Environment=GPTADMIN_NODE_BUDGET=1
ExecStart={layout.opt_root}/current/bin/gptadmin-node
Restart=on-failure
RestartSec=3
# Measured Node fleet budget: ~10-40 MiB working set, one CPU, no swap.
# The cgroup holds the Node process together with its enrolled MCP readers
# and any child a queued command spawns, so the budget must cover the whole
# unit, not the Go process alone.
# Fleet incident inc_328f10cc837045a483589e03f11ca681: with MemoryHigh=128M
# the unit went over the soft limit, the kernel reclaimed under the Go runtime,
# its threads parked in D on mem_cgroup_handle_over_high and the peer endpoints
# stopped answering HTTP (curl 28) although TCP was still accepted.
# Fleet incident inc_5c970f384c434be694086fee29c66087: the profile-scoped
# Chrome bridge MCP (origin/main e1a25541) added several Chrome processes
# (~100-250 MiB RSS each) next to the codex app-server reader, so the real
# working set of the unit grew to ~850 MiB while MemoryHigh was still 768M.
# The same throttle parked the Node threads in D on mem_cgroup_handle_over_high
# again: /healthz answered only after ~4s and / never answered, which made the
# peer endpoint quorum88-node.bezrabotnyi.com fail with curl 28 on every route.
# GOMEMLIMIT must stay clearly below MemoryHigh, otherwise Go keeps growing
# the heap into the cgroup throttle instead of collecting in time.
# MemoryHigh is sized for the measured reader fleet (Node + codex app-server +
# Chrome bridge sessions) with headroom for growth; MemoryMax remains the
# hard limit for the entire service.
MemoryHigh=3072M
MemoryMax=6144M
MemorySwapMax=0
# Node sets independent one-core quotas on hub and work.
TasksMax=1024
IOWeight=10
Environment=GOMAXPROCS=1
# Go's soft target leaves room below the cgroup soft limit for non-Go memory
# and children. MemoryMax remains the hard limit for the entire service.
Environment=GOMEMLIMIT=640MiB
TimeoutStartSec=30s
# SIGTERM stops active groups and preserves receipts (binary contract)
TimeoutStopSec=120
KillSignal=SIGTERM

[Install]
WantedBy=multi-user.target
'''


def write_unit_template(layout: Layout) -> None:
    atomic_write(layout.unit_path, render_unit_template(layout), 0o644)


# ---------------------------------------------------------------------------
# Node HTTP: health, drain, membership
# ---------------------------------------------------------------------------


def origin_from_env(env: dict) -> str:
    def setting(keys, default):
        return next((env[key].strip() for key in keys if env.get(key, '').strip()), default)

    # Match Hub.FromEnv precedence, including installations with only HUB_BIND.
    host = setting(('GPTADMIN_HUB_HOST', 'HUB_HOST', 'HUB_BIND'), DEFAULT_BIND[0])
    port = setting(('GPTADMIN_HUB_PORT', 'HUB_PORT', 'PORT'), str(DEFAULT_BIND[1]))
    if host == '0.0.0.0':
        host = '127.0.0.1'
    elif ':' in host:
        if host.startswith('[') and host.endswith(']'):
            host = host[1:-1]
        address = ipaddress.IPv6Address(host)
        host = f'[{"::1" if address.is_unspecified else address}]'
    return f'http://{host}:{port}'


def read_admin_token(layout: Layout, name: str, env: dict) -> str:
    """CTL_TOKEN first (amended contract), then owner.credential, then legacy ADMIN_PASSWORD."""
    token = env.get('CTL_TOKEN') or env.get('ADMIN_PASSWORD')
    if not token:
        credential = layout.owner_credential(name)
        if credential.is_file():
            token = credential.read_text().strip()
    if not token:
        raise PreflightError(f'no CTL_TOKEN/owner.credential found for node {name!r}')
    return token


def is_ordered_health(health) -> bool:
    """True for the ordered-mesh /healthz body, which publishes no voter identity.

    An ordered-mesh node has no Raft voter, so it answers {"ok":true} alone.
    The shape is exact: an owner_local body also carries "ok":true, but beside
    its identity fields.
    """
    return (isinstance(health, dict) and health.get('ok') is True and
            (set(health) == {'ok'} or health.get('mesh_mode') == 'ordered'))


def wait_healthy(origin: str, expected_commit: str, timeout: float = HEALTH_TIMEOUT_SECS,
                 *, verify_voter=None) -> dict:
    """Wait for the expected version and the appropriate local readiness."""
    deadline = time.monotonic() + timeout
    detail = 'no response yet'
    while time.monotonic() < deadline:
        remaining = max(0.5, deadline - time.monotonic())
        try:
            status, health = http_json('GET', origin + '/healthz', timeout=min(3.0, remaining))
            follower_ready = (
                status == 503 and verify_voter is not None and bool(expected_commit)
                and isinstance(health, dict) and health.get('role') == 'follower'
                and health.get('replica_ready') is True and health.get('baseline_ready') is True
                and isinstance(health.get('leader_id'), str) and bool(health['leader_id'])
                and health['leader_id'] != health.get('node_id')
            )
            if 200 <= status < 300 or follower_ready:
                vstatus, version = http_json('GET', origin + '/version', timeout=min(3.0, remaining))
                if 200 <= vstatus < 300 and isinstance(version, dict):
                    health_mode = health.get('quorum_mode') if isinstance(health, dict) else None
                    version_mode = version.get('quorum_mode')
                    # An ordered-mesh node publishes no mode and no identity, so
                    # its own health body is what says which contract applies.
                    ordered = is_ordered_health(health)
                    # An empty expectation accepts any healthy build (unknown old manifest).
                    if expected_commit and version.get('git_commit') != expected_commit:
                        detail = f'/version git_commit={version.get("git_commit")!r}, expected {expected_commit!r}'
                    elif verify_voter is not None and (follower_ready or health_mode or version_mode or ordered) and (
                        (not health_mode and not ordered) or health_mode != version_mode or not verify_voter(health)
                    ):
                        detail = 'quorum identity or service executable did not match the local node'
                    else:
                        return version
                else:
                    detail = f'/version returned HTTP {vstatus}'
            else:
                detail = f'/healthz returned HTTP {status}'
        except (OSError, urllib.error.URLError) as error:
            detail = type(error).__name__
        time.sleep(min(0.5, max(0.05, deadline - time.monotonic())))
    raise RuntimeFailure(f'node at {origin} did not become healthy within {timeout:.0f}s ({detail})')


def wait_managed_healthy(origin: str, expected_commit: str, runner, unit: str, slot: Path) -> dict:
    # A legacy installation listening only on a specific interface retains its
    # existing health contract. Replica readiness is accepted only on loopback.
    if urllib.parse.urlsplit(origin).hostname not in ('127.0.0.1', 'localhost', '::1'):
        return wait_healthy(origin, expected_commit)

    def verify_voter(health):
        identity = service_identity(runner, unit)
        if (not identity['active'] or not identity['pid']
                or identity['executable'] != os.path.realpath(slot / 'bin' / 'gptadmin-node')):
            return False
        if is_ordered_health(health):
            # An ordered-mesh node publishes no voter identity, so the running
            # executable of the expected slot is the identity to prove.
            return service_identity(runner, unit) == identity
        proc = Path('/proc') / str(identity['pid'])
        try:
            env = dict(item.split(b'=', 1) for item in (proc / 'environ').read_bytes().split(b'\0') if b'=' in item)
            config_path = Path(os.fsdecode(env[b'GPTADMIN_QUORUM_CONFIG_FILE'].strip()))
            config = json.loads((proc / 'cwd' / config_path).read_text())
            if not all(config.get(key) and config[key] == health.get(key) for key in ('node_id', 'cluster_id')):
                return False
            if health.get('role') == 'follower' and not any(
                peer.get('id') == health['leader_id'] for peer in config.get('peers', [])
            ):
                return False
            return service_identity(runner, unit) == identity
        except (OSError, ValueError, KeyError, AttributeError, TypeError):
            return False

    return wait_healthy(origin, expected_commit, verify_voter=verify_voter)


def ordered_observer_running(pid, slot, name):
    # The supervisor may fork from any Go thread, not just the thread-group leader.
    proc = Path('/proc') / str(pid)
    if not pid or (proc / 'exe').resolve() != slot / 'bin/gptadmin-node':
        return False
    for children in (proc / 'task').glob('*/children'):
        try:
            for child in children.read_text().split():
                if (Path('/proc') / child / 'exe').resolve() == slot / 'bin' / name:
                    return True
        except FileNotFoundError:
            continue
    return False


def wait_ordered_observer(layout, name, env, slot, origin, pid):
    if env.get('GPTADMIN_MESH_MODE', 'ordered') != 'ordered':
        return
    config = Path(env.get('GPTADMIN_CONFIG_DIR') or layout.config(name))
    settings = Path(env.get('GPTADMIN_ORDERED_CONFIG_FILE') or config / 'ordered.json')
    if not settings.exists() and not (config / 'ordered-mesh').exists():
        return
    pin, _, node_id, installed = ordered_installation(config, None, env)
    if not installed or not installed[0].get('observer_config'):
        raise RuntimeFailure('missing managed ordered observer configuration')
    observer = 'meshd' if installed[0].get('mesh_socket') else 'mesh-node'
    legacy = (_manifest_for_dir(slot).get('build_version') or 0) < 1271
    if not isinstance(installed[2].get('roster_file'), str):
        raise RuntimeFailure('ordered observer has no signed roster path')
    roster = Path(installed[2]['roster_file'])
    deadline = time.monotonic() + HEALTH_TIMEOUT_SECS
    while time.monotonic() < deadline:
        status, health = http_json('GET', origin + '/healthz', timeout=3)
        detail = health.get('ordered') if isinstance(health, dict) else None
        if (status == 200 and is_ordered_health(health) and isinstance(detail, dict)
                and health.get('node_id') == node_id and detail.get('observer') == observer
                and detail.get('status_fresh') is True and ordered_observer_running(pid, slot, observer)):
            if detail.get('roster_member') is True and (legacy or (
                    detail.get('roster_limited') is False and type(detail.get('roster_serial')) is int
                    and detail['roster_serial'] > 0)):
                return
            # A guarded site switches its readers before the signing writer. They
            # may only wait in limited mode; the site verifies v2 after its writer.
            if (env.get('_SITE_READER_PENDING') is True and detail.get('roster_limited') is True
                    and detail.get('writable') is False and detail.get('roster_serial') == 0
                    and not roster.with_name('domain.key').exists()
                    and 'version' in verified_membership(slot / 'bin/mesh-roster', roster, pin)):
                return
        time.sleep(.5)
    raise RuntimeFailure(f'packaged {observer} did not confirm fresh signed membership for the installed identity')


def drain_begin(origin: str, token: str) -> bool:
    """Start node drain; returns False (with a warning) for binaries without the endpoint."""
    status, payload = http_json('POST', origin + DRAIN_ENDPOINT, token=token, body={'action': 'begin'}, timeout=DRAIN_HTTP_TIMEOUT_SECS)
    if status == 404:
        print('warning: node does not implement drain (old binary); continuing without drain', file=sys.stderr)
        return False
    if not 200 <= status < 300:
        raise RuntimeFailure(f'drain begin failed: HTTP {status} {payload!r}')
    return True


LEGACY_FOLLOWER_DRAIN_REVISION = '90f89e96e6fac91dafc267a2b280086cb9c17fc8'


def normalize_legacy_follower_drain(payload: object, current_manifest: dict | None) -> dict | None:
    """Correct only build 1145's known synthetic follower count in one fenced snapshot.

    This exact unified-node revision wires the local executor counters before
    serving. Its empty begin reason can produce this fallback reason only when
    NodeDrainStatus adds one synthetic unfinished execution after counting real
    local work. Retain the original response as the compatibility receipt.
    """
    if (not isinstance(current_manifest, dict)
            or current_manifest.get('schema') != PACKAGE_SCHEMA
            or current_manifest.get('platform') != 'linux'
            or current_manifest.get('build_version') != 1145
            or current_manifest.get('git_commit') != LEGACY_FOLLOWER_DRAIN_REVISION):
        return None
    if (not isinstance(payload, dict) or payload.get('draining') is not True
            or payload.get('ready_to_stop') is not False
            or payload.get('reason') != 'quorum follower in-flight task verification unavailable'):
        return None
    expected = {'active_submissions': 0, 'active_callbacks': 0,
                'unfinished_executions': 1, 'outbox_pending': 0}
    counters = payload.get('counters')
    if (not isinstance(counters, dict) or set(counters) != set(expected)
            or any(type(counters[key]) is not int or counters[key] != value
                   for key, value in expected.items())):
        return None
    return {
        'normalized_ready_to_stop': True,
        'normalization': 'build_1145_synthetic_follower_execution',
        'git_commit': LEGACY_FOLLOWER_DRAIN_REVISION,
        'build_version': 1145,
        'raw_status': payload,
    }


def drain_wait_ready(origin: str, token: str, wait_secs: float,
                     poll_interval: float = DRAIN_POLL_INTERVAL_SECS, *,
                     current_manifest: dict | None = None) -> dict:
    """Poll drain status until ready_to_stop or timeout (caller must then cancel + abort)."""
    deadline = time.monotonic() + wait_secs
    while True:
        remaining = deadline - time.monotonic()
        if remaining <= 0:
            break
        try:
            status, payload = http_json('POST', origin + DRAIN_ENDPOINT, token=token,
                                        body={'action': 'status'}, timeout=min(DRAIN_HTTP_TIMEOUT_SECS, max(0.1, remaining)))
        except (TimeoutError, urllib.error.URLError):
            # Status is a read: retry it within the overall drain deadline.
            # Do not turn one busy snapshot into an uncertain cancel/restart.
            time.sleep(min(poll_interval, max(0, deadline - time.monotonic())))
            continue
        if status == 404:
            print('warning: drain endpoint disappeared; continuing', file=sys.stderr)
            return {'skipped': True}
        if not 200 <= status < 300:
            raise RuntimeFailure(f'drain status failed: HTTP {status}')
        if isinstance(payload, dict) and payload.get('ready_to_stop') is True:
            return payload
        normalized = normalize_legacy_follower_drain(payload, current_manifest)
        if normalized is not None:
            # Emit before switching current so a later update failure still
            # retains the original drain evidence in the manager's receipt.
            print(json.dumps({'event': 'node_drain_legacy_normalized', **normalized},
                             sort_keys=True), file=sys.stderr)
            return normalized
        time.sleep(max(0.01, min(poll_interval, deadline - time.monotonic())))
    raise RuntimeFailure(f'drain did not reach ready_to_stop within {wait_secs:.0f}s')


def drain_cancel(origin: str, token: str) -> bool:
    try:
        status, _ = http_json('POST', origin + DRAIN_ENDPOINT, token=token, body={'action': 'cancel'}, timeout=DRAIN_HTTP_TIMEOUT_SECS)
    except (OSError, urllib.error.URLError) as error:
        print(f'warning: drain cancel unreachable ({type(error).__name__})', file=sys.stderr)
        return False
    if status == 404:
        return True  # old binary without drain: nothing to cancel
    if not 200 <= status < 300:
        print(f'warning: drain cancel returned HTTP {status}', file=sys.stderr)
        return False
    return True


def prepare_update_drain(origin: str, token: str, wait_secs: float, require_drain: bool, budget: UpdateBudget, *,
                         current_manifest: dict | None = None, receipt: dict | None = None) -> bool:
    """Enter a verified drain, cancelling it if an admission response is lost."""
    active = False
    try:
        active = drain_begin(origin, token)
        if not active and require_drain:
            raise RuntimeFailure('automatic update requires the supported drain endpoint')
        if active:
            disposition = drain_wait_ready(origin, token, wait_secs, current_manifest=current_manifest)
            if disposition.get('skipped') and require_drain:
                raise RuntimeFailure('drain readiness unavailable; automatic update refused')
            if receipt is not None:
                receipt.update(disposition)
        return active
    except Exception as error:
        budget.cleanup()
        if not drain_cancel(origin, token):
            raise RuntimeFailure('drain admission failed and cancel is unverified; manual recovery required') from None
        # A confirmed begin finished before cancel. A lost begin response may
        # still arrive after cancel, so it must retain the existing hold.
        if active and isinstance(error, TimeoutError):
            try:
                status, state = http_json('POST', origin + DRAIN_ENDPOINT, token=token,
                                          body={'action': 'status'}, timeout=DRAIN_HTTP_TIMEOUT_SECS)
            except (OSError, urllib.error.URLError):
                raise RuntimeFailure('drain cancel is unverified; manual recovery required') from None
            if status != 200 or not isinstance(state, dict) or state.get('draining') is not False:
                raise RuntimeFailure('drain cancel is unverified; manual recovery required') from None
            raise RuntimeFailure('drain status timed out; cancellation confirmed; retryable') from None
        raise


def local_lan_ip(host: str, port: int) -> str | None:
    """Best-effort local source address toward host:port (UDP connect sends no packets)."""
    sock = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    try:
        sock.connect((host, port))
        return sock.getsockname()[0]
    except OSError:
        return None
    finally:
        sock.close()


def fallback_lan_ip() -> str | None:
    try:
        return socket.gethostbyname(socket.gethostname())
    except OSError:
        return None


# ---------------------------------------------------------------------------
# Join / grant (mesh membership)
# ---------------------------------------------------------------------------


def build_join_body(identity: dict, name: str, endpoints: list[str], connect_to: str | None,
                    manifest: dict | None, ordered_node_id: str | None = None) -> dict:
    """Membership join payload. Sends node_key (dispatch contract) AND node_key_hash (writer
    contract sha256 hex); the server consumes the field its schema expects."""
    node_key = identity.get('node_key') or ''
    build = {}
    if manifest:
        build = {'git_commit': manifest.get('git_commit'), 'build_version': manifest.get('build_version')}
    body = {
        'node_id': identity.get('node_id'),
        'node_key': node_key,
        'node_key_hash': hashlib.sha256(node_key.encode()).hexdigest() if node_key else None,
        'name': name,
        'endpoints': list(endpoints),
        'connect_to': connect_to,
        'capabilities': list(NODE_CAPABILITIES),
        'build': build,
    }
    if ordered_node_id:
        body['ordered_node_id'] = ordered_node_id
    if not body['node_key_hash']:
        body.pop('node_key_hash')
    if not connect_to:
        body.pop('connect_to')
    return body


def membership_target(name: str) -> str:
    """Instance names are bare; the membership API speaks shell:<name> targets."""
    return name if name.startswith('shell:') else 'shell:' + name


def ordered_key(value) -> str:
    if not isinstance(value, str) or not re.fullmatch('[0-9a-f]{64}', value.strip()):
        raise PreflightError('expected a 32-byte lowercase hex ordered public key')
    return value.strip()


def load_observer_toml(raw: str) -> dict:
    """Read meshd.toml. Python before 3.11 has no TOML reader of its own (Ubuntu
    22.04), and only the plain top-level strings of this file are used here."""
    for reader in ('tomllib', 'tomli'):
        try:
            return importlib.import_module(reader).loads(raw)
        except ModuleNotFoundError:
            continue
    values = {}
    for line in raw.splitlines():
        if line.lstrip().startswith('['):
            break
        match = re.fullmatch(r'\s*([A-Za-z0-9_-]+)\s*=\s*("(?:[^"\\]|\\.)*")\s*(?:#.*)?', line)
        if match:
            values[match[1]] = json.loads(match[2])
    return values


def ordered_settings(config: Path, supplied: str | None, env: dict):
    pin, key, node_id, _ = ordered_installation(config, supplied, env)
    return pin, key, node_id


def ordered_installation(config: Path, supplied: str | None, env: dict):
    pin = ordered_key(supplied) if supplied is not None else None
    path = config / 'ordered-mesh' / 'domain.key.pub'
    if path.is_symlink() or path.parent.is_symlink():
        raise PreflightError('unsafe ordered domain pin path')
    if path.exists():
        local = ordered_key(path.read_text())
        if pin and pin != local:
            raise PreflightError('ordered domain pin differs from installed root')
        pin = local
    # On existing observers the runtime reads its root from the observer config.
    key = config / 'ordered-mesh' / 'node.key'
    node_id = None
    installation = None
    settings = Path(env.get('GPTADMIN_ORDERED_CONFIG_FILE') or config / 'ordered.json')
    if settings.exists():
        try:
            cfg = json.loads(settings.read_text())
            source = cfg.get('observer_config')
            if not source or (not cfg.get('mesh_socket') and cfg.get('node_config')):
                source = cfg.get('node_config')
            if not source:
                raise PreflightError('existing ordered configuration has no roster observer')
            raw = Path(source).read_text()
            if raw.lstrip().startswith('{'):
                observer = json.loads(raw)
            else:
                observer = load_observer_toml(raw)
            installed = ordered_key(observer.get('domain_pubkey'))
            key = Path(observer.get('key_path') or key)
            node_id = ordered_key(cfg.get('node_id'))
            installation = (cfg, Path(source), observer)
        except (ValueError, AttributeError, TypeError, ImportError, OSError) as exc:
            raise PreflightError('cannot read installed ordered observer pin') from exc
        if pin and pin != installed:
            raise PreflightError('ordered domain pin differs from configured observer')
        pin = installed
    return pin, key, node_id, installation


def ordered_tool(tool, *args):
    try:
        result = subprocess.run([tool, *args], capture_output=True, timeout=5, check=True)
    except (OSError, subprocess.SubprocessError) as exc:
        raise PreflightError(f'packaged mesh-roster {args[0]} failed; check installed identity and independent domain pin') from exc
    return result.stdout


def installed_public_key(tool, key):
    # keygen creates a missing seed and .pub. Never let it write to installed state.
    if key.is_symlink() or not key.is_file() or key.stat().st_size != 32:
        raise PreflightError(f'missing or invalid installed ordered key: {key}')
    with tempfile.TemporaryDirectory(prefix='node-key-check-') as tmp:
        alias = Path(tmp) / 'key'
        alias.symlink_to(key.resolve(strict=True))
        return ordered_key(ordered_tool(tool, 'keygen', '--key', alias).decode('ascii'))


def verified_membership(tool, path, pin):
    if path.is_symlink() or not path.is_file():
        raise PreflightError(f'missing or unsafe signed ordered roster: {path}')
    try:
        payload = json.loads(ordered_tool(tool, 'verify', path, '--pubkey', pin))
        ids = [ordered_key(row['node_id']) for row in payload['nodes']]
        if not payload['domain_id'] or len(ids) != len(set(ids)):
            raise ValueError
        return payload
    except (KeyError, ValueError, TypeError) as exc:
        raise PreflightError('invalid verified ordered roster') from exc


def preflight_ordered_upgrade(slot, config, env, invitation=None, supplied_pin=None, *, archive=None):
    if env.get('GPTADMIN_MESH_MODE', 'ordered') != 'ordered':
        if invitation is not None:
            raise PreflightError('ordered invitation requires ordered mode')
        return
    settings = Path(env.get('GPTADMIN_ORDERED_CONFIG_FILE') or config / 'ordered.json')
    for variable, name in (('GPTADMIN_MESHD_BIN', 'meshd'), ('GPTADMIN_MESH_NODE_BIN', 'mesh-node'),
                           ('GPTADMIN_MESH_ROSTER_BIN', 'mesh-roster')):
        if env.get(variable) and Path(env[variable]) != slot.parent.parent / 'current' / 'bin' / name:
            raise PreflightError(f'{variable} bypasses the managed Full release; remove the override')
    if not os.path.lexists(settings) and not os.path.lexists(config / 'ordered-mesh') and invitation is None:
        if env.get('GPTADMIN_ORDERED_CONFIG_FILE') or env.get('GPTADMIN_ORDERED_INVITATION'):
            raise PreflightError('configured ordered installation is missing; restore it before upgrading')
        return
    for name in ORDERED_PACKAGE_FILES:
        verify_elf_binary(slot / name)
    tool = slot / 'bin/mesh-roster'
    pin, key, node_id, installed = ordered_installation(config, supplied_pin, env)
    if not pin or (installed is None and (invitation is None or os.path.lexists(settings))):
        raise PreflightError('restore the installed ordered observer and independent domain pin before upgrading')
    old = None
    if installed:
        cfg, source, observer = installed
        if not cfg.get('observer_config'):
            raise PreflightError('external ordered observer has no managed observer configuration')
        if not all(isinstance(observer.get(k), str) and observer[k] for k in ('key_path', 'roster_file', 'roster_cache')):
            raise PreflightError('ordered upgrade requires explicit key, signed roster and cache paths')
        if installed_public_key(tool, key) != node_id:
            raise PreflightError('installed ordered key differs from configured node identity')
        path, cache = Path(observer['roster_file']), Path(observer['roster_cache'])
        floor = source.with_name('roster.confirmed.json')
        if len({p.resolve() for p in (path, cache, floor)}) != 3:
            raise PreflightError('ordered roster, cache and confirmation must be distinct')
        old = verified_membership(tool, path, pin)
        if not any(row['node_id'] == node_id for row in old['nodes']) and invitation is None:
            raise PreflightError('installed identity is absent from signed ordered membership')
        for prior in (cache, floor):
            if os.path.lexists(prior):
                evidence = verified_membership(tool, prior, pin)
                if evidence['domain_id'] != old['domain_id']:
                    raise PreflightError('installed ordered cache belongs to a different domain')
        # The Hub migrates under its publication lock. Readers recover the signed
        # revision over enrolled transports; never publish a local candidate list.
        signer = path.with_name('domain.key')
        if 'version' in old and os.path.lexists(signer) and installed_public_key(tool, signer) != pin:
            raise PreflightError('legacy ordered signer differs from independently pinned domain')
        if archive is not None and 'version' in old:
            backup = archive
            if backup.is_symlink() or backup.resolve() in {p.resolve() for p in (path, cache, floor, key, signer)}:
                raise PreflightError('unsafe legacy ordered roster archive')
            raw = path.read_bytes()
            if os.path.lexists(backup):
                prior = verified_membership(tool, backup, pin)
                if prior != old and (prior.get('domain_id') != old['domain_id'] or prior.get('version', 0) >= old['version'] or 'serial' in prior):
                    raise PreflightError('legacy ordered roster archive conflicts with installed membership')
            with tempfile.TemporaryDirectory(prefix='node-archive-') as tmp:
                snapshot = Path(tmp) / 'signed.json'
                snapshot.write_bytes(raw)
                if verified_membership(tool, snapshot, pin) != old:
                    raise PreflightError('signed ordered membership changed during archival')
            atomic_write(backup, raw, 0o600)
    if invitation is not None:
        try:
            invite = json.loads(invitation)
            if ordered_key(invite['domain_pubkey']) != pin:
                raise PreflightError('ordered invitation differs from independently pinned domain')
            with tempfile.TemporaryDirectory(prefix='node-invitation-') as tmp:
                signed = Path(tmp) / 'signed.json'
                signed.write_text(json.dumps(invite['envelope']))
                new = verified_membership(tool, signed, pin)
        except (ValueError, KeyError, TypeError) as exc:
            raise PreflightError('invalid signed ordered invitation') from exc
        if (new.get('format') != 'mesh-roster/2' or (old and old['domain_id'] != new['domain_id'])
                or (node_id and not any(row['node_id'] == node_id for row in new['nodes']))):
            raise PreflightError('expected a signed v2 invitation for this domain and identity')


def legacy_policy(payload):
    revision = {'format', 'version', 'issued_at_hlc', 'serial', 'issued_at', 'expires_at',
                'max_staleness', 'revoked_nodes', 'successor_root_pk', 'successor_sig'}
    return json.dumps({k: v for k, v in payload.items() if k not in revision}, sort_keys=True)


def restore_ordered_legacy(layout, name, env, newer, target, *, dry_run=False):
    """1270 cannot decode v2. Restore only equivalent signed bytes, never erase the v2 floor."""
    if (env.get('GPTADMIN_MESH_MODE', 'ordered') != 'ordered' or not newer
            or (_manifest_for_dir(newer).get('build_version') or 0) < 1271
            or (_manifest_for_dir(target).get('build_version') or 0) >= 1271):
        return
    config = Path(env.get('GPTADMIN_CONFIG_DIR') or layout.config(name))
    pin, _, node_id, installed = ordered_installation(config, None, env)
    if not installed:
        return
    _, source, observer = installed
    tool = newer / 'bin/mesh-roster'
    if not all(isinstance(observer.get(k), str) and observer[k] for k in ('roster_file', 'roster_cache')):
        raise PreflightError('rollback requires installed signed roster and cache paths')
    path, cache = Path(observer['roster_file']), Path(observer['roster_cache'])
    floor = source.with_name('roster.confirmed.json')
    current = verified_membership(tool, path, pin)
    backup = layout.state(name) / 'ordered-roster.v1.json'
    if 'version' in current:
        backup = path
    elif not backup.exists():
        backup = path.with_name(path.name + '.v1')
    if not backup.exists() and env.get('GPTADMIN_ORDERED_INVITATION'):
        # An original 1270 reader retains its signed invitation even when its
        # older updater did not yet archive the roster before the first switch.
        try:
            invite = json.loads(Path(env['GPTADMIN_ORDERED_INVITATION']).read_bytes())
            raw = json.dumps(invite['envelope']).encode()
        except (KeyError, TypeError, ValueError) as exc:
            raise PreflightError('cannot recover original signed v1 invitation') from exc
    else:
        if backup.is_symlink() or not backup.is_file():
            raise PreflightError('cannot roll back without the original signed v1 roster')
        raw = backup.read_bytes()
    with tempfile.TemporaryDirectory(prefix='node-rollback-') as tmp:
        snapshot = Path(tmp) / 'signed.json'
        snapshot.write_bytes(raw)
        legacy = verified_membership(tool, snapshot, pin)
        for entry in ORDERED_PACKAGE_FILES:
            verify_elf_binary(target / entry)
        # 1270 prints a text receipt on success, not the verified JSON payload.
        ordered_tool(target / 'bin/mesh-roster', 'verify', snapshot, '--pubkey', pin)
    if 'version' not in legacy or not any(row['node_id'] == node_id for row in legacy['nodes']):
        raise PreflightError('rollback needs the original signed v1 roster containing this identity')
    for evidence in (path, cache, floor):
        if not os.path.lexists(evidence):
            continue
        seen = verified_membership(tool, evidence, pin)
        if 'version' in seen and seen['version'] < legacy['version'] and seen['domain_id'] == legacy['domain_id']:
            continue
        if (seen.get('revoked_nodes') or seen.get('successor_root_pk') or legacy_policy(seen) != legacy_policy(legacy)
                or ('version' in seen and seen != legacy) or ('serial' in seen and seen['serial'] <= legacy['version'])):
            raise PreflightError('rollback to v1 would discard signed membership, revocations or root rotation')
        if 'serial' in seen and not seen['issued_at'] <= time.time() < min(
                seen['expires_at'], seen['issued_at'] + seen['max_staleness']):
            raise PreflightError('rollback cannot restore grants from a limited ordered roster')
    if not dry_run:
        if cache.exists() and 'serial' in verified_membership(tool, cache, pin):
            atomic_write(cache, raw, 0o600)
        if path != backup:
            atomic_write(path, raw, 0o600)


def save_ordered_pin(config: Path, pin: str) -> bool:
    path = config / 'ordered-mesh' / 'domain.key.pub'
    path.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
    if path.parent.is_symlink() or path.is_symlink():
        raise PreflightError('unsafe ordered domain pin path')
    try:
        fd = os.open(path, os.O_CREAT | os.O_WRONLY | os.O_EXCL, 0o600)
    except FileExistsError:
        if ordered_key(path.read_text()) != pin:
            raise PreflightError('ordered domain pin changed during join')
        return False
    with os.fdopen(fd, 'w') as handle:
        handle.write(pin + '\n')
    return True


def ordered_join_keys(current: Path | None, config: Path, env: dict, supplied: str | None):
    roster = current / 'bin' / 'mesh-roster' if current else None
    key = config / 'ordered-mesh' / 'node.key'
    if not roster or not roster.is_file() or env.get('GPTADMIN_MESH_MODE', 'ordered') != 'ordered':
        if supplied is not None or key.exists() or (key.parent / 'domain.key.pub').exists():
            raise PreflightError('ordered join requires the installed mesh-roster tool and ordered mode')
        return None, None
    pin, key, configured_id = ordered_settings(config, supplied, env)
    if configured_id and not key.is_file():
        raise PreflightError('configured ordered node key is missing; restore it before joining')
    key.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
    result = subprocess.run([str(roster), 'keygen', '--key', str(key)], capture_output=True, text=True)
    if result.returncode:
        raise PreflightError('cannot prepare ordered node key; no grant submitted')
    node_id = ordered_key(result.stdout)
    if configured_id and node_id != configured_id:
        raise PreflightError('ordered node key differs from the configured identity')
    return node_id, pin


def save_ordered_invitation(config: Path, env: dict, invitation: str) -> None:
    path = config / 'ordered-invitation.json'
    atomic_write(path, invitation.strip() + '\n', 0o600)
    env['GPTADMIN_ORDERED_INVITATION'] = str(path)


def stage_socket_invitation(layout, name, env, invitation):
    config = Path(env.get('GPTADMIN_CONFIG_DIR') or layout.config(name))
    path = config / 'ordered-invitation.json'
    env_path = layout.env_file(name).resolve(strict=True)
    previous = path.read_bytes() if path.exists() else None
    env_bytes = env_path.read_bytes()
    values = parse_env_file(env_path)

    def undo():
        atomic_write(env_path, env_bytes, 0o600)
        if previous is None:
            path.unlink(missing_ok=True)
        else:
            atomic_write(path, previous, 0o600)

    try:
        save_ordered_invitation(config, values, invitation)
        write_env_file(env_path, values)
    except Exception:
        undo()
        raise
    return undo


def perform_join(origin: str, grant: str, identity_path: Path, name: str, endpoints: list[str],
                 connect_to: str | None, manifest: dict | None,
                 ordered_node_id: str | None = None, *, config: Path | None = None,
                 pin: str | None = None) -> dict:
    """Join via the hub; on 409 writer redirect retry once against writer_url and persist it."""
    identity = ensure_identity(identity_path)
    body = build_join_body(identity, membership_target(name), endpoints, connect_to, manifest, ordered_node_id)
    final_origin = origin.rstrip('/')
    if ordered_node_id:
        if config is None:
            raise PreflightError('ordered join requires an installed node configuration')
        if pin:
            body['ordered_domain_pubkey'] = pin
        if urllib.parse.urlsplit(final_origin).scheme == 'https':
            for attempt in range(2):
                status, probe = http_json('POST', final_origin + JOIN_ENDPOINT + '-preflight', token=grant,
                                          body=body, allow_redirects=False, timeout=JOIN_REGISTRATION_TIMEOUT_SECS)
                if attempt or status != 409 or not isinstance(probe, dict) or not probe.get('writer_url'):
                    break
                final_origin = validate_origin(str(probe['writer_url']), 'writer_url redirect')
                if urllib.parse.urlsplit(final_origin).scheme != 'https':
                    raise PreflightError('ordered writer redirect requires HTTPS')
            if status != 200 or not isinstance(probe, dict):
                raise PreflightError(f'ordered join preflight failed: HTTP {status}')
            if probe.get('ordered') is False and not pin:
                body.pop('ordered_node_id')
            elif probe.get('ordered') is True:
                remote = ordered_key(probe.get('ordered_domain_pubkey'))
                if pin and remote != pin:
                    raise PreflightError('writer domain differs from independently pinned root')
                pin = remote
            else:
                raise PreflightError('writer did not confirm ordered enrollment')
        elif not pin:
            raise PreflightError('ordered join needs HTTPS preflight or --ordered-domain-pubkey HEX')
        if pin:
            save_ordered_pin(config, pin)
            body['ordered_domain_pubkey'] = pin
    status, payload = http_json('POST', final_origin + JOIN_ENDPOINT, token=grant, body=body,
                                timeout=JOIN_REGISTRATION_TIMEOUT_SECS, allow_redirects=False)
    if not ordered_node_id and status == 409 and isinstance(payload, dict) and payload.get('writer_url'):
        final_origin = validate_origin(str(payload['writer_url']), 'writer_url redirect')
        status, payload = http_json('POST', final_origin + JOIN_ENDPOINT, token=grant, body=body,
                                    timeout=JOIN_REGISTRATION_TIMEOUT_SECS, allow_redirects=False)
    if not 200 <= status < 300:
        raise RuntimeFailure(f'join at {final_origin} failed: HTTP {status} {payload!r}')
    invitation = payload.get('ordered_invitation') if isinstance(payload, dict) else None
    if pin and (not isinstance(invitation, str) or not invitation.strip()):
        raise RuntimeFailure('ordered join did not return a signed invitation')
    if not pin and invitation is not None:
        raise RuntimeFailure('unexpected invitation without an independently pinned domain')
    # writer_id pins the member's control-snapshot source; the join response
    # is the only trustworthy place to learn it.
    updates = {'writer_url': final_origin}
    if isinstance(payload, dict) and payload.get('writer_id'):
        updates['writer_id'] = str(payload['writer_id'])
    merge_identity(identity_path, updates)
    return payload if isinstance(payload, dict) else {}


def manifest_summary(version_dir: Path) -> dict | None:
    manifest_path = version_dir / 'manifest.json'
    if not manifest_path.is_file():
        return None
    try:
        manifest = json.loads(manifest_path.read_text())
    except ValueError:
        return None
    if not isinstance(manifest, dict):
        return None
    return {key: manifest.get(key) for key in
            ('schema', 'git_commit', 'build_version', 'platform', 'arch', 'node_cpu_leaves')}


def validate_primary_current(version_dir: Path, live_version: dict) -> None:
    """Adopt only a current pointer whose package exactly matches the live primary."""
    manifest_path = version_dir / 'manifest.json'
    binary = version_dir / 'bin' / 'gptadmin-node'
    if (version_dir.is_symlink() or manifest_path.is_symlink() or not manifest_path.is_file()
            or binary.is_symlink() or not binary.is_file()):
        raise PreflightError('existing primary Full current package is incomplete or unsafe')
    try:
        manifest = json.loads(manifest_path.read_text())
    except (OSError, ValueError):
        raise PreflightError('existing primary Full current manifest is invalid') from None
    if (not isinstance(manifest, dict) or manifest.get('schema') != PACKAGE_SCHEMA
            or manifest.get('source_dirty') is not False
            or manifest.get('git_commit') != live_version.get('git_commit')
            or manifest.get('build_version') != live_version.get('build_version')
            or manifest.get('platform') != 'linux' or manifest.get('arch') != host_arch()):
        raise PreflightError('existing primary Full current package does not match the live primary')
    files = manifest.get('files')
    if not isinstance(files, dict):
        raise PreflightError('existing primary Full manifest has invalid file entries')
    entry = files.get('bin/gptadmin-node')
    data = binary.read_bytes()
    if (not isinstance(entry, dict) or entry.get('size') != len(data)
            or entry.get('sha256') != hashlib.sha256(data).hexdigest()):
        raise PreflightError('existing primary Full binary does not match its manifest')
    verify_elf_binary(binary)


# ---------------------------------------------------------------------------
# Instance helpers
# ---------------------------------------------------------------------------


def configured_names(layout: Layout) -> list[str]:
    if not layout.config_root.is_dir():
        return []
    return sorted(entry.name for entry in layout.config_root.iterdir()
                  if (entry / 'gptadmin.env').is_file())


def resolve_instance_name(name: str | None, layout: Layout) -> str:
    if name:
        validate_name(name)
        if not layout.env_file(name).is_file():
            raise PreflightError(f'node {name!r} is not installed here (no env file)')
        return name
    names = configured_names(layout)
    if len(names) == 1:
        return names[0]
    if not names:
        raise UsageError('no installed node instance found; pass --name')
    raise UsageError(f'multiple installed instances found ({", ".join(names)}); pass --name')


def read_installed_env(layout: Layout, name: str) -> dict:
    env_path = layout.env_file(name)
    if not env_path.is_file():
        raise PreflightError(f'node {name!r} is not installed here (no env file at {env_path})')
    env = parse_env_file(PRIMARY_BASE_ENV_FILE) if name == 'primary' and PRIMARY_BASE_ENV_FILE.is_file() else {}
    env.update(parse_env_file(env_path))
    return env


def instruction_set_rpc(origin, token, arguments):
    code = 'return await mcp.call("hub","instruction_sets",' + json.dumps(arguments, ensure_ascii=True) + ');'
    payload = {'jsonrpc': '2.0', 'id': 1, 'method': 'tools/call',
               'params': {'name': 'exec', 'arguments': {'code': code}}}
    class NoRedirect(urllib.request.HTTPRedirectHandler):
        def redirect_request(self, *unused):
            return None
    for attempt in range(2):
        req = urllib.request.Request(origin + '/mcp', data=json.dumps(payload).encode(),
            headers={'Authorization': 'Bearer ' + token, 'Content-Type': 'application/json',
                     'Accept': 'application/json', 'MCP-Protocol-Version': '2026-07-28',
                     'Mcp-Method': 'tools/call', 'Mcp-Name': 'exec'})
        try:
            with urllib.request.build_opener(urllib.request.ProxyHandler({}), NoRedirect()).open(req, timeout=HTTP_CALL_TIMEOUT_SECS) as response:
                raw = response.read(4 * 1024 * 1024 + 1)
        except urllib.error.HTTPError as error:
            raise PreflightError(f'Hub MCP rejected request (HTTP {error.code}); no fallback attempted') from None
        if len(raw) > 4 * 1024 * 1024:
            raise PreflightError('Hub MCP response too large')
        try:
            rpc = json.loads(raw)
            result = rpc['result']['structuredContent']
            if rpc.get('id') != 1 or rpc.get('error'):
                raise ValueError()
            if (attempt == 0 and result.get('executed') is False and
                    isinstance(result.get('error'), dict) and result['error'].get('code') == 'instructions_required' and
                    isinstance(result.get('instructions'), str) and result['instructions'].strip() and
                    isinstance(result.get('context'), str) and result['context']):
                payload['params']['arguments']['context'] = result['context']
                continue
            if result['status'] != 'completed' or not isinstance(result['result'], dict):
                raise ValueError()
            return result['result']
        except (ValueError, KeyError, TypeError):
            raise PreflightError('Hub MCP returned an invalid or unsuccessful response') from None
    raise PreflightError('Hub MCP instruction context was rejected')


def cmd_instruction_set(args, layout: Layout, runner: Runner) -> None:
    require_root()
    if args.action == 'list':
        if args.set_id is not None or args.text is not None or args.yes:
            raise UsageError('list accepts only --name')
    elif not args.set_id or args.set_id == 'default' or any(c in args.set_id for c in '/\\%\x00\r\n'):
        raise UsageError('an explicit named, non-default instruction set is required')
    if args.action == 'append' and (not args.yes or not args.text or not args.text.strip()):
        raise UsageError('append requires --yes and nonempty --text')
    name = resolve_instance_name(args.name, layout)
    env = read_installed_env(layout, name)
    origin = origin_from_env(env)
    if urllib.parse.urlsplit(origin).hostname not in ('127.0.0.1', 'localhost', '::1'):
        raise PreflightError('local owner access requires a loopback Full listener')
    token = read_admin_token(layout, name, env)
    if args.action == 'list':
        result = instruction_set_rpc(origin, token, {'action': 'list'})
        items = result.get('instruction_sets')
        if not isinstance(items, list) or not all(isinstance(item, dict) and item.get('id') for item in items):
            raise PreflightError('instruction set list unavailable')
        print(json.dumps(result, ensure_ascii=False))
        return
    before = instruction_set_rpc(origin, token, {'action': 'get', 'id': args.set_id})
    if before.get('id') != args.set_id or not isinstance(before.get('content'), str) or not isinstance(before.get('etag'), str) or not before['etag'] or before['etag'] == '*':
        raise PreflightError('named instruction set identity or revision unavailable')
    if args.action == 'show':
        print(json.dumps(before, ensure_ascii=False)); return
    text = args.text.strip()
    content = before['content']
    if text in content:
        print(json.dumps({'unchanged': True, 'id': args.set_id}, ensure_ascii=False)); return
    updated = content + ('\n\n' if content else '') + text
    instruction_set_rpc(origin, token, {'action': 'update', 'id': args.set_id, 'etag': before['etag'], 'content': updated})
    after = instruction_set_rpc(origin, token, {'action': 'get', 'id': args.set_id})
    if after.get('id') != args.set_id or after.get('content') != updated:
        raise RuntimeFailure('instruction readback differs; inspect before retrying')
    print(json.dumps({'id': args.set_id, 'updated': True, 'etag': after.get('etag')}, ensure_ascii=False))


def cmd_client_access(args, layout: Layout, runner: Runner) -> None:
    """Use the installed owner credential and the Full's normal access API."""
    require_root()
    name = resolve_instance_name(args.name, layout)
    env = read_installed_env(layout, name)
    origin = origin_from_env(env)
    if urllib.parse.urlsplit(origin).hostname not in ('127.0.0.1', 'localhost', '::1'):
        raise PreflightError('local owner access requires a loopback Full listener')
    ident = args.connection
    if not ident or ident in ('.', '..') or len(ident.encode()) > 256 or any(c in ident for c in '/\\%\x00\r\n'):
        raise UsageError('invalid connection identifier')
    token = read_admin_token(layout, name, env)
    path = '/admin/api/client-access/' + urllib.parse.quote(ident, safe='')

    class NoRedirect(urllib.request.HTTPRedirectHandler):
        def redirect_request(self, *unused):
            return None

    def request(method, body=None, query=''):
        headers = {'Accept': 'application/json', 'Authorization': 'Bearer ' + token}
        data = json.dumps(body).encode() if body is not None else None
        if data is not None:
            headers['Content-Type'] = 'application/json'
        req = urllib.request.Request(origin + path + query, data=data, headers=headers, method=method)
        opener = urllib.request.build_opener(urllib.request.ProxyHandler({}), NoRedirect())
        try:
            with opener.open(req, timeout=HTTP_CALL_TIMEOUT_SECS) as response:
                status, raw = response.status, response.read(4 * 1024 * 1024 + 1)
        except urllib.error.HTTPError as error:
            status, raw = error.code, error.read(4 * 1024 * 1024 + 1)
            error.close()
        try:
            result = json.loads(raw) if len(raw) <= 4 * 1024 * 1024 else None
        except (ValueError, UnicodeDecodeError):
            result = None
        if status != 200 or not isinstance(result, dict) or result.get('ok') is not True:
            code = result.get('error', '') if isinstance(result, dict) else ''
            raise PreflightError(f'Full access API rejected request (HTTP {status}, {code}); no fallback attempted')
        return result

    if args.action == 'show' and args.request_key:
        receipt = request('GET', query='?' + urllib.parse.urlencode({'request_key': args.request_key}))
        if receipt.get('client_id') != ident or receipt.get('request_key') != args.request_key:
            raise PreflightError('receipt does not match the requested connection and key')
        print(json.dumps(receipt, ensure_ascii=False, sort_keys=True)); return
    before = request('GET')
    access, capabilities = before.get('access'), before.get('capabilities')
    if not isinstance(access, dict) or access.get('client_id') != ident or not isinstance(capabilities, dict):
        raise PreflightError('Full returned an invalid connection identity')
    if args.action == 'show':
        print(json.dumps(before, ensure_ascii=False, sort_keys=True)); return
    if not args.yes or not args.request_key:
        raise UsageError('changes require --yes and a unique --request-key')
    if args.action == 'assign' and (not args.profile or not args.level):
        raise UsageError('assign requires --profile and --level')
    if args.action == 'undo' and not args.operation:
        raise UsageError('undo requires --operation')
    revision = access.get('binding_revision')
    if type(revision) is not int or revision < 0 or capabilities.get('atomic_access') is not True:
        raise PreflightError('authoritative access revision is unavailable')
    body = {'binding_revision': revision, 'request_key': args.request_key, 'confirm': True}
    if args.action == 'assign':
        profiles = capabilities.get('available_profiles', [])
        if not isinstance(profiles, list) or not isinstance(capabilities.get('allowed_levels'), list):
            raise PreflightError('Full returned invalid access capabilities')
        matches = [p for p in profiles if isinstance(p, dict) and p.get('id') == args.profile]
        if args.level not in capabilities.get('allowed_levels', []) or len(matches) != 1 or type(matches[0].get('version')) is not int:
            raise PreflightError('requested profile or level is unavailable; owner reconnect may be required')
        body.update(level=args.level, profile_id=args.profile, profile_version=matches[0]['version'])
    else:
        body['undo_of'] = args.operation
    result = request('PUT', body)
    if (result.get('outcome') != 'applied' or result.get('client_id') != ident or
            result.get('request_key') != args.request_key or not result.get('operation_id')):
        raise RuntimeFailure('access result was not verified; inspect the request key before retrying')
    after = request('GET')
    if after.get('access') != result.get('current_access'):
        raise RuntimeFailure('access readback differs; inspect the operation before retrying')
    print(json.dumps(result, ensure_ascii=False, sort_keys=True))


# ---------------------------------------------------------------------------
# Commands
# ---------------------------------------------------------------------------


def pin_pending_switch(layout, current):
    """Keep the old writer recoverable even if killed before health readback."""
    pin = layout.opt_root/'pending-previous'
    if os.path.lexists(pin):
        raise PreflightError('previous switch requires recovery')
    if current is not None:
        pin.symlink_to(current.resolve(strict=True))
    return pin


def cmd_install(args, layout: Layout, runner: Runner) -> None:
    require_root()
    layout.opt_root.mkdir(parents=True, exist_ok=True)
    with lifecycle_lock(layout):
        return install_locked(args, layout, runner)


def install_locked(args, layout: Layout, runner: Runner) -> None:
    validate_name(args.name)
    if getattr(args, 'join_grant_stdin', False):
        if args.join_grant is not None:
            raise UsageError('--join-grant and --join-grant-stdin are mutually exclusive')
        args.join_grant = read_join_grant_stdin()
    if bool(args.join_url) != bool(args.join_grant):
        raise UsageError('--join-url and --join-grant must be given together')
    if getattr(args, 'ordered_domain_pubkey', None) is not None and not args.join_url:
        raise UsageError('--ordered-domain-pubkey requires --join-url')
    if args.join_url:
        validate_origin(args.join_url, '--join-url')
    if args.public_origin:
        validate_origin(args.public_origin, '--public-origin')
    node_public_url = validate_node_public_url(args.node_public_url) if args.node_public_url else None
    if args.seed_peers:
        try:
            json.loads(args.seed_peers)
        except ValueError as error:
            raise UsageError(f'--seed-peers must be valid JSON: {error}') from None
    require_root()
    bind_host, bind_port = parse_bind(args.bind)
    arch = host_arch()
    env_path = layout.env_file(args.name)
    existing_env = parse_env_file(env_path) if env_path.is_file() else None
    if existing_env is None and not port_is_free(bind_host, bind_port):
        raise PreflightError(f'bind address {bind_host}:{bind_port} is already in use')
    check_disk_floor(layout.opt_root, 'install root')
    check_disk_floor(layout.state_root, 'state root')

    versions_root = layout.versions_root()
    staging = versions_root / f'.staging-{secrets.token_hex(12)}'
    manifest = verify_and_extract(Path(args.package), arch, staging, layout=layout)
    verify_elf_binary(staging / 'bin' / 'gptadmin-node')

    installed = read_installed_env(layout, args.name) if existing_env else None
    if installed and manifest['build_version'] >= 1271:
        preflight_ordered_upgrade(staging, Path(installed.get('GPTADMIN_CONFIG_DIR') or layout.config(args.name)),
                                  installed, archive=layout.state(args.name) / 'ordered-roster.v1.json')
    refresh_installed_helpers(staging)
    if not confirm(args.yes, f'Install Bez Hands Full {args.name!r} (commit {manifest.get("git_commit")})? [y/N] '):
        shutil.rmtree(staging, ignore_errors=True)
        raise UsageError('install aborted; pass --yes for non-interactive installs')

    prior_target = current_target(layout)
    final = next_version_dir(versions_root, manifest['git_commit'])
    os.rename(staging, final)
    unit = layout.unit_instance(args.name)
    new_listener = args.name != 'primary' and existing_env is None
    listener_installed = False
    pending = pin_pending_switch(layout, prior_target)
    try:
        # The unit's ExecStart resolves through the current symlink; switch it
        # before the first start or systemd spawns against a missing binary.
        switch_current(layout, final)
        layout.spool_dir(args.name).mkdir(parents=True, exist_ok=True)
        layout.outbox_dir(args.name).mkdir(parents=True, exist_ok=True)
        identity = ensure_identity(layout.identity_file(args.name))
        token = (existing_env or {}).get('CTL_TOKEN') or secrets.token_hex(32)
        admin_password = args.admin_password or (existing_env or {}).get('ADMIN_PASSWORD')
        if existing_env:
            if args.bind is None:
                bind_host = existing_env.get('GPTADMIN_HUB_HOST') or bind_host
                bind_port = int(existing_env.get('GPTADMIN_HUB_PORT') or bind_port)
            public_origin = args.public_origin if args.public_origin is not None else existing_env.get('PUBLIC_ORIGIN')
            if node_public_url is None:
                node_public_url = existing_env.get('GPTADMIN_NODE_PUBLIC_URL') or None
            seed = args.join_url if args.join_url is not None else existing_env.get('GPTADMIN_NODE_SEED', '')
            peers = args.seed_peers if args.seed_peers is not None else existing_env.get('GPTADMIN_NODE_PEERS', '')
        else:
            public_origin = args.public_origin
            seed = args.join_url or ''
            peers = args.seed_peers or ''
        values = build_env_values(
            name=args.name, layout=layout, bind_host=bind_host, bind_port=bind_port, token=token,
            admin_password=admin_password, public_origin=public_origin, seed=seed, peers=peers,
            node_public_url=node_public_url,
            default_user=(du := resolve_default_user(os.environ)), default_home=user_home(du))
        if existing_env:
            values = merge_preserving(existing_env, values)
        elif existing_env is None:
            values['GPTADMIN_INSTRUCTION_EDITION'] = 'bezhands'
        if args.node_public_url is not None:
            values['GPTADMIN_NODE_PUBLIC_URL'] = node_public_url
        write_env_file(env_path, values)
        write_secret_file(layout.owner_credential(args.name), token)
        write_unit_template(layout)
        systemctl(runner, 'daemon-reload')
        systemctl(runner, 'enable', unit)
        # Join precedes the first start: a reader node cannot boot without the
        # writer identity the join writes into node-identity.json. The env file
        # is rewritten after join so GPTADMIN_AUTH_SOURCE_ID lands, then the
        # service restarts to pick it up.
        joined = None
        if args.join_url:
            parsed = urllib.parse.urlsplit(args.join_url)
            join_host, join_port = parsed.hostname, parsed.port or (443 if parsed.scheme == 'https' else 80)
            lan_ip = local_lan_ip(join_host, join_port) or fallback_lan_ip()
            endpoints = [f'http://{lan_ip}:{bind_port}'] if lan_ip else []
            config = Path(values.get('GPTADMIN_CONFIG_DIR') or layout.config(args.name))
            ordered_node_id, pin = ordered_join_keys(final, config, values, getattr(args, 'ordered_domain_pubkey', None))
            joined = perform_join(args.join_url, args.join_grant, layout.identity_file(args.name),
                                  args.name, endpoints, lan_ip, manifest, ordered_node_id, config=config, pin=pin)
            post_env = read_installed_env(layout, args.name)
            writer_id = str((joined or {}).get('writer_id') or '').strip()
            if writer_id:
                post_env['GPTADMIN_AUTH_SOURCE_ID'] = writer_id
            invitation = (joined or {}).get('ordered_invitation')
            if isinstance(invitation, str) and invitation.strip():
                save_ordered_invitation(config, post_env, invitation)
            write_env_file(env_path, post_env)
        if new_listener:
            if any(p.exists() for p in node_socket_files(args.name, values)):
                raise PreflightError('listener files already exist; inspect before installing')
            install_node_socket_activation(runner, args.name, values)
            listener_installed = True
        systemctl(runner, 'restart' if existing_env else 'start', unit)
        origin = origin_from_env(values)
        wait_healthy(origin, manifest['git_commit'])
        wait_ordered_observer(layout, args.name, values, final, origin, service_identity(runner, unit)['pid'])
        if new_listener:
            verify_inherited_socket_for(runner, args.name, values, origin, token, manifest['git_commit'], final)
        if prior_target:
            atomic_link(layout.previous_link(), prior_target)
            pending.unlink()
    except (RuntimeFailure, PreflightError, OSError) as error:
        # Keep nothing half-installed, but never touch an existing state directory.
        systemctl(runner, 'stop', unit, check=False)
        if listener_installed:
            remove_node_socket_activation(runner, args.name, values)
        systemctl(runner, 'disable', unit, check=False)
        if prior_target is not None and prior_target.is_dir():
            try:
                if installed:
                    restore_ordered_legacy(layout, args.name, installed, final, prior_target)
                switch_current(layout, prior_target)
                pending.unlink(missing_ok=True)
                systemctl(runner, 'restart', unit, check=False)
            except (OSError, RuntimeFailure):
                pass
        elif current_target(layout) is not None and \
                os.path.realpath(layout.current_link()) == str(Path(os.path.realpath(final))):
            layout.current_link().unlink(missing_ok=True)
        # A failed stop or restore can leave this release live. Reclaim only
        # through the next serialized reservation after a fresh reference scan.
        raise RuntimeFailure(f'install failed: {error}') from None

    print(json.dumps({
        'ok': True, 'command': 'install', 'name': args.name, 'unit': unit,
        'version_dir': final.name, 'git_commit': manifest.get('git_commit'),
        'build_version': manifest.get('build_version'), 'bind': f'{bind_host}:{bind_port}',
        'node_id': identity.get('node_id'), 'joined': joined is not None,
    }, sort_keys=True))


def cmd_status(args, layout: Layout, runner: Runner) -> None:
    requested_name = getattr(args, 'name', None)
    name = resolve_instance_name(requested_name, layout) if requested_name else 'primary'
    unit = layout.unit_instance(name)
    versions = sorted(entry.name for entry in layout.versions_root().iterdir()
                      if entry.is_dir() and not entry.name.startswith('.')) \
        if layout.versions_root().is_dir() else []
    current = current_target(layout)
    record = read_managed_planned_record(layout, name)
    slot = planned_active_slot(record, _manifest_for_dir(current).get('git_commit')) if record and current else None
    if slot:
        unit = slot['unit']
    active = enabled = 'unknown'
    result = systemctl(runner, 'is-active', unit, check=False)
    if result.returncode == 0:
        active = result.stdout.strip()
    result = systemctl(runner, 'is-enabled', unit, check=False)
    if result.returncode == 0:
        enabled = result.stdout.strip()

    env = {}
    if layout.env_file(name).is_file():
        env = parse_env_file(layout.env_file(name))
    origin = slot['origin'] if slot else origin_from_env(env)
    health = {'origin': origin, 'healthz': None, 'version': None}
    try:
        status, _ = http_json('GET', origin + '/healthz')
        health['healthz'] = status
        if 200 <= status < 300:
            vstatus, version = http_json('GET', origin + '/version')
            if 200 <= vstatus < 300:
                health['version'] = version
    except (OSError, urllib.error.URLError) as error:
        health['error'] = type(error).__name__

    identity_info = None
    identity_path = layout.identity_file(name)
    if identity_path.is_file():
        try:
            identity = json.loads(identity_path.read_text())
            identity_info = {'node_id': str(identity.get('node_id', ''))[:8] + '…',
                             'created': identity.get('created'),
                             'writer_url': identity.get('writer_url')}
        except ValueError:
            identity_info = {'error': 'identity file is not valid JSON'}

    membership = None
    token = env.get('CTL_TOKEN') or env.get('ADMIN_PASSWORD')
    if token:
        try:
            status, payload = http_json('GET', origin + NODES_ENDPOINT, token=token)
            if 200 <= status < 300:
                membership = payload
            else:
                membership = {'http_status': status}
        except (OSError, urllib.error.URLError) as error:
            membership = {'error': type(error).__name__}

    drain = {'draining': None}
    try:
        token = read_admin_token(layout, name, env)
        status, payload = http_json('GET', origin + DRAIN_ENDPOINT, token=token)
        if status == 200 and isinstance(payload, dict) and type(payload.get('draining')) is bool:
            drain = payload
    except (PreflightError, OSError, urllib.error.URLError, ValueError):
        pass

    print(json.dumps({
        'name': name, 'unit': unit,
        'versions': versions,
        'current': {'dir': current.name, 'path': str(current), 'manifest': manifest_summary(current)}
        if current else None,
        'service': {'active': active, 'enabled': enabled},
        'health': health,
        'identity': identity_info,
        'membership': membership,
        'drain': drain,
    }, sort_keys=True))

def verify_ui_payload(version_dir: Path) -> tuple[Path, dict]:
    """Verify the current version's packaged admin UI against its manifest."""
    manifest_path = version_dir / 'manifest.json'
    try:
        manifest = json.loads(manifest_path.read_text())
    except (OSError, ValueError):
        raise PreflightError('current Full manifest is unavailable or invalid') from None
    if manifest.get('schema') != PACKAGE_SCHEMA or not re.fullmatch(
            r'[0-9a-f]{40}', str(manifest.get('git_commit', ''))):
        raise PreflightError('current Full manifest is not a supported clean release')
    if manifest.get('source_dirty') is not False:
        raise PreflightError('admin UI publication requires a clean source package')
    files = manifest.get('files')
    if not isinstance(files, dict):
        raise PreflightError('current Full manifest has no file map')
    ui_files = {name: meta for name, meta in files.items() if name.startswith('public/admin/')}
    if 'public/admin/index.html' not in ui_files or len(ui_files) < 2:
        raise PreflightError('current Full package does not contain the complete admin UI')
    source = version_dir / 'public' / 'admin'
    if source.is_symlink() or not source.is_dir():
        raise PreflightError('current Full package admin UI directory is missing or unsafe')
    actual_files = set()
    for path in source.rglob('*'):
        if path.is_symlink():
            raise PreflightError('current Full package admin UI contains a symlink')
        if path.is_file():
            actual_files.add((Path('public/admin') / path.relative_to(source)).as_posix())
    if actual_files != set(ui_files):
        raise PreflightError('current Full package admin UI file set does not match its manifest')
    for name, meta in ui_files.items():
        if not isinstance(meta, dict) or not isinstance(meta.get('size'), int) or not re.fullmatch(
                r'[0-9a-f]{64}', str(meta.get('sha256', ''))):
            raise PreflightError('admin UI manifest has invalid file metadata')
        path = Path(name)
        if path.is_absolute() or '..' in path.parts or path.parts[:2] != ('public', 'admin'):
            raise PreflightError('admin UI manifest contains an unsafe path')
        target = version_dir / path
        if target.is_symlink() or not target.is_file():
            raise PreflightError(f'admin UI package file is missing or unsafe: {path.name}')
        try:
            size = target.stat().st_size
            digest = hashlib.sha256(target.read_bytes()).hexdigest()
        except OSError:
            raise PreflightError(f'cannot read admin UI package file: {path.name}') from None
        if size != meta.get('size') or digest != meta.get('sha256'):
            raise PreflightError(f'admin UI package file fails manifest verification: {path.name}')
    return source, manifest


def shellmcp_current_target(layout: Layout) -> Path | None:
    link = layout.shellmcp_current_link()
    if not link.is_symlink() and not link.exists():
        return None
    resolved = Path(os.path.realpath(link))
    return resolved if resolved.is_dir() else None


def atomic_symlink(target: Path, link: Path) -> None:
    link.parent.mkdir(parents=True, exist_ok=True)
    tmp = link.with_name(f'{link.name}.new-{os.getpid()}')
    if tmp.is_symlink() or tmp.exists():
        tmp.unlink()
    os.symlink(str(Path(os.path.realpath(target))), tmp)
    os.replace(tmp, link)


def shellmcp_dropin_text(layout: Layout) -> str:
    return ('[Service]\nExecStart=\nExecStart=' +
            str(layout.shellmcp_current_link() / 'bin' / 'shellmcp') + '\n')


def shellmcp_queue_mode(layout: Layout) -> bool:
    """Queue transports intentionally have no local HTTP listener."""
    env = parse_env_file(layout.shellmcp_env_file) if layout.shellmcp_env_file.is_file() else {}
    mode = env.get('SHELLMCP_MODE') or env.get('SHELL_MODE') or ''
    default_queue = '0' if mode == 'webhook' else '1'
    value = env.get('SHELLMCP_QUEUE', env.get('SHELL_QUEUE', default_queue))
    return str(value).strip().lower() in ('1', 'true', 'yes', 'on')


def shellmcp_version_url(layout: Layout) -> str | None:
    if shellmcp_queue_mode(layout):
        return None
    env = parse_env_file(layout.shellmcp_env_file) if layout.shellmcp_env_file.is_file() else {}
    host = env.get('SHELL_HOST') or env.get('SHELLMCP_HOST') or '127.0.0.1'
    port_text = env.get('SHELL_PORT') or env.get('SHELLMCP_PORT') or env.get('PORT') or '25900'
    if host in ('0.0.0.0', '::', ''):
        host = '127.0.0.1'
    if not re.fullmatch(r'[A-Za-z0-9.:-]{1,255}', host):
        raise PreflightError('ShellMCP environment has an invalid local listen address')
    try:
        port = int(port_text)
    except (ValueError, TypeError):
        raise PreflightError('ShellMCP environment has an invalid local port') from None
    if not 1 <= port <= 65535:
        raise PreflightError('ShellMCP environment has an invalid local port')
    if ':' in host and not host.startswith('['):
        host = '[' + host + ']'
    return f'http://{host}:{port}/version'


def shellmcp_live_version(layout: Layout) -> dict:
    url = shellmcp_version_url(layout)
    if url is None:
        raise PreflightError('queue-mode ShellMCP requires external Hub heartbeat readback')
    status, payload = http_json('GET', url, timeout=HTTP_CALL_TIMEOUT_SECS)
    if status != 200 or not isinstance(payload, dict) or payload.get('component') != 'shellmcp-go' \
            or payload.get('status') != 'ready':
        raise RuntimeFailure(f'ShellMCP version readback failed (HTTP {status})')
    return payload


def shellmcp_connection_refused(error: BaseException) -> bool:
    reason = getattr(error, 'reason', None)
    return isinstance(reason, OSError) and reason.errno == errno.ECONNREFUSED


def shellmcp_legacy_binary_digest(binary: Path | None = None) -> str:
    binary = Path(binary) if binary is not None else SHELLMCP_LEGACY_BINARY
    if binary.is_symlink() or not binary.is_file() or not os.access(binary, os.X_OK):
        raise PreflightError('legacy ShellMCP binary is not a regular executable')
    return digest_file(binary)


def verify_shellmcp_legacy_restore(layout: Layout, runner: Runner, expected_digest: str) -> dict:
    managed, contract = verify_shellmcp_service_contract(layout, runner)
    link = layout.shellmcp_current_link()
    if managed or link.exists() or link.is_symlink():
        raise RuntimeFailure('legacy ShellMCP package state was not restored')
    if shellmcp_legacy_binary_digest() != expected_digest:
        raise RuntimeFailure('legacy ShellMCP executable changed during package rollback')
    if shellmcp_queue_mode(layout):
        shellmcp_process_snapshot(layout, runner, SHELLMCP_LEGACY_BINARY, expected_digest)
    return contract


def shellmcp_systemctl_property(runner: Runner, unit: str, key: str) -> str:
    try:
        result = runner.run(['systemctl', 'show', unit, '-p', key, '--value'], timeout=10)
    except subprocess.TimeoutExpired:
        raise RuntimeFailure(f'systemd readback timed out for {unit} {key}') from None
    if result.returncode:
        raise PreflightError(f'cannot read active systemd property {key} for {unit}')
    return result.stdout.strip()


def shellmcp_environment_files_match(value: str, expected: Path) -> bool:
    body = value.strip()
    if body.startswith('{') and body.endswith('}'):
        body = body[1:-1].strip()
    entries = []
    offset = 0
    pattern = re.compile(r'([^\s{}]+)\s+\(ignore_errors=(yes|no)\)')
    while offset < len(body):
        while offset < len(body) and body[offset].isspace():
            offset += 1
        if offset == len(body):
            break
        match = pattern.match(body, offset)
        if not match:
            return False
        entries.append((match.group(1), match.group(2)))
        offset = match.end()
    return entries == [(str(expected), 'no')]


def shellmcp_execstart_matches(value: str, expected: str) -> bool:
    text = value.strip()
    if not (text.startswith('{') and text.endswith('}')):
        return False
    fields = [field.strip() for field in text[1:-1].split(';') if field.strip()]
    if fields[:3] != [f'path={expected}', f'argv[]={expected}', 'ignore_errors=no']:
        return False
    seen = set()
    metadata_patterns = {
        'start_time': r'.+',
        'stop_time': r'.+',
        'pid': r'\d+',
        'code': r'\((?:null|exited|killed|dumped)\)',
        'status': r'[^;]+',
    }
    for field in fields[3:]:
        key, separator, raw_value = field.partition('=')
        if not separator or key not in metadata_patterns or key in seen:
            return False
        if not re.fullmatch(metadata_patterns[key], raw_value):
            return False
        seen.add(key)
    return True


def verify_shellmcp_service_contract(layout: Layout, runner: Runner) -> tuple[bool, dict]:
    """Require the known active service and preserve its env/user/argument contract."""
    active = systemctl(runner, 'is-active', SHELLMCP_SERVICE, check=False)
    if active.returncode or active.stdout.strip() != 'active':
        raise PreflightError(f'{SHELLMCP_SERVICE} must already be active')
    user = shellmcp_systemctl_property(runner, SHELLMCP_SERVICE, 'User')
    env_files = shellmcp_systemctl_property(runner, SHELLMCP_SERVICE, 'EnvironmentFiles')
    exec_start = shellmcp_systemctl_property(runner, SHELLMCP_SERVICE, 'ExecStart')
    if user != 'root' or not shellmcp_environment_files_match(env_files, layout.shellmcp_env_file):
        raise PreflightError('active ShellMCP unit user or EnvironmentFile differs from the supported contract')
    dropin = layout.shellmcp_service_dropin
    if (dropin.exists() or dropin.is_symlink()) and (dropin.is_symlink() or not dropin.is_file()):
        raise PreflightError('ShellMCP package drop-in is not a regular file')
    managed = dropin.is_file()
    if managed and dropin.read_text() != shellmcp_dropin_text(layout):
        raise PreflightError('ShellMCP package drop-in exists with unexpected contents')
    expected = (str(layout.shellmcp_current_link() / 'bin' / 'shellmcp') if managed
                else str(SHELLMCP_LEGACY_BINARY))
    if not shellmcp_execstart_matches(exec_start, expected):
        raise PreflightError('active ShellMCP ExecStart differs from the supported no-argument binary contract')
    return managed, {'active': active.stdout.strip(), 'user': user,
                     'environment_file': str(layout.shellmcp_env_file), 'exec_start': expected}


def wait_shellmcp_version(layout: Layout, commit: str, build_version: int) -> dict:
    deadline = time.monotonic() + HEALTH_TIMEOUT_SECS
    last_error = 'no readback yet'
    while time.monotonic() < deadline:
        try:
            version = shellmcp_live_version(layout)
            if version.get('git_commit') == commit and version.get('build_version') == build_version:
                return version
            last_error = 'running service reports a different package version'
        except (OSError, urllib.error.URLError, RuntimeFailure) as error:
            last_error = str(error)
        time.sleep(0.5)
    raise RuntimeFailure(f'ShellMCP did not report the expected package version: {last_error}')


def shellmcp_version_manifest(version_dir: Path) -> dict:
    try:
        if version_dir.is_symlink() or not version_dir.is_dir():
            raise ValueError('unsafe ShellMCP version directory')
        manifest = json.loads((version_dir / 'manifest.json').read_text())
        if not isinstance(manifest, dict):
            raise ValueError('ShellMCP manifest is not an object')
        binary = version_dir / 'bin' / 'shellmcp'
        expected_sha = manifest.get('sha256')
        expected_size = manifest.get('size')
        if (manifest.get('schema') != PACKAGE_SCHEMA
                or not re.fullmatch(r'[0-9a-f]{40}', str(manifest.get('git_commit', '')))
                or type(manifest.get('build_version')) is not int or manifest['build_version'] < 1
                or not isinstance(expected_sha, str) or not re.fullmatch(r'[0-9a-f]{64}', expected_sha)
                or type(expected_size) is not int or expected_size < 1
                or not binary.is_file() or binary.is_symlink()
                or binary.stat().st_size != expected_size
                or digest_file(binary) != expected_sha):
            raise ValueError('invalid ShellMCP version binding')
    except (OSError, ValueError, TypeError):
        raise PreflightError(f'ShellMCP version directory is not manifest-verified: {version_dir.name}') from None
    verify_elf_binary(binary)
    return manifest


def digest_file(path: Path) -> str:
    digest = hashlib.sha256()
    with path.open('rb') as stream:
        for block in iter(lambda: stream.read(1024 * 1024), b''):
            digest.update(block)
    return digest.hexdigest()


def shellmcp_process_snapshot(layout: Layout, runner: Runner, expected_binary: Path,
                              expected_sha256: str) -> dict:
    """Prove the active service PID executes the exact package-owned binary."""
    active = systemctl(runner, 'is-active', SHELLMCP_SERVICE, check=False)
    if active.returncode or active.stdout.strip() != 'active':
        raise RuntimeFailure('ShellMCP service is not active')
    first_pid_text = shellmcp_systemctl_property(runner, SHELLMCP_SERVICE, 'MainPID')
    if not first_pid_text.isdigit() or int(first_pid_text) <= 0:
        raise RuntimeFailure('ShellMCP service has no active MainPID')
    pid = int(first_pid_text)
    process_exe = layout.shellmcp_proc_root / str(pid) / 'exe'
    try:
        link_target = os.readlink(process_exe)
        if link_target.endswith(' (deleted)'):
            raise RuntimeFailure('ShellMCP process executable is deleted')
        actual_path = process_exe.resolve(strict=True)
        expected_path = Path(expected_binary).resolve(strict=True)
        actual_sha256 = digest_file(process_exe)
    except OSError:
        raise RuntimeFailure('cannot read the active ShellMCP process executable') from None
    if actual_path != expected_path or actual_sha256 != expected_sha256:
        raise RuntimeFailure('active ShellMCP process differs from the verified package binary')
    second_pid_text = shellmcp_systemctl_property(runner, SHELLMCP_SERVICE, 'MainPID')
    if second_pid_text != first_pid_text:
        raise RuntimeFailure('ShellMCP MainPID changed during package readback')
    active_after = systemctl(runner, 'is-active', SHELLMCP_SERVICE, check=False)
    if active_after.returncode or active_after.stdout.strip() != 'active':
        raise RuntimeFailure('ShellMCP service stopped during package readback')
    return {'pid': pid, 'sha256': actual_sha256}


def wait_shellmcp_process(layout: Layout, runner: Runner, expected_binary: Path,
                          expected_sha256: str) -> dict:
    deadline = time.monotonic() + HEALTH_TIMEOUT_SECS
    while time.monotonic() < deadline:
        try:
            verify_shellmcp_service_contract(layout, runner)
            return shellmcp_process_snapshot(layout, runner, expected_binary, expected_sha256)
        except (RuntimeFailure, PreflightError, OSError):
            time.sleep(min(0.5, max(0.05, deadline - time.monotonic())))
    raise RuntimeFailure('ShellMCP queue-mode process did not match the verified package before the deadline')


def cmd_shellmcp_status(args, layout: Layout, runner: Runner) -> None:
    managed, contract = verify_shellmcp_service_contract(layout, runner)
    target = shellmcp_current_target(layout)
    if shellmcp_queue_mode(layout):
        package = None
        if managed:
            if target is None or target.parent != layout.shellmcp_versions_root():
                raise PreflightError('managed ShellMCP service has no package-owned current version')
            package = shellmcp_version_manifest(target)
            expected_binary = target / 'bin' / 'shellmcp'
            expected_sha256 = package['sha256']
        else:
            if target is not None or layout.shellmcp_current_link().exists() or layout.shellmcp_current_link().is_symlink():
                raise PreflightError('unmanaged ShellMCP service has conflicting package state')
            expected_binary = Path(contract['exec_start'])
            expected_sha256 = shellmcp_legacy_binary_digest(expected_binary)
        process = shellmcp_process_snapshot(layout, runner, expected_binary, expected_sha256)
        print(json.dumps({'ok': True, 'command': 'shellmcp status', 'managed': managed,
                          'current': target.name if target else None, 'package': package, 'service': contract,
                          'version': None, 'runtime_status': 'pending_external_hub_heartbeat',
                          'hub_heartbeat_required': True, 'process': process}, sort_keys=True))
        return
    version = shellmcp_live_version(layout)
    package = None
    if managed:
        if target is None or target.parent != layout.shellmcp_versions_root():
            raise PreflightError('managed ShellMCP service has no package-owned current version')
        package = shellmcp_version_manifest(target)
        if (version.get('git_commit') != package['git_commit']
                or version.get('build_version') != package['build_version']):
            raise RuntimeFailure('ShellMCP live version differs from its manifest-verified current package')
    print(json.dumps({'ok': True, 'command': 'shellmcp status', 'managed': managed,
                      'current': target.name if target else None, 'package': package, 'service': contract,
                      'version': version}, sort_keys=True))


def cmd_shellmcp_rollback(args, layout: Layout, runner: Runner) -> None:
    require_root()
    managed, contract = verify_shellmcp_service_contract(layout, runner)
    if not managed:
        raise PreflightError('ShellMCP package rollback requires a Full package managed installation')
    current = shellmcp_current_target(layout)
    if current is None:
        raise PreflightError('no current ShellMCP package is installed')
    if current.parent != layout.shellmcp_versions_root():
        raise PreflightError('ShellMCP current link does not point inside its version store')
    previous = shellmcp_version_manifest(current)
    target = select_rollback_dir(layout.shellmcp_versions_root(), current, args.to)
    target_manifest = shellmcp_version_manifest(target)
    queue_mode = shellmcp_queue_mode(layout)
    if queue_mode:
        live_before = None
        shellmcp_process_snapshot(layout, runner, current / 'bin' / 'shellmcp', previous['sha256'])
    else:
        try:
            live_before = shellmcp_live_version(layout)
        except (OSError, urllib.error.URLError, RuntimeFailure) as error:
            raise PreflightError(f'cannot verify current ShellMCP service before rollback: {error}') from None
    try:
        atomic_symlink(target, layout.shellmcp_current_link())
        systemctl(runner, 'restart', SHELLMCP_SERVICE)
        if queue_mode:
            live = None
            process = wait_shellmcp_process(layout, runner, target / 'bin' / 'shellmcp', target_manifest['sha256'])
        else:
            live = wait_shellmcp_version(layout, target_manifest['git_commit'], target_manifest['build_version'])
    except (RuntimeFailure, PreflightError, OSError, urllib.error.URLError) as error:
        try:
            atomic_symlink(current, layout.shellmcp_current_link())
            systemctl(runner, 'restart', SHELLMCP_SERVICE)
            if queue_mode:
                wait_shellmcp_process(layout, runner, current / 'bin' / 'shellmcp', previous['sha256'])
            else:
                restored = shellmcp_live_version(layout)
                if (restored.get('git_commit') != live_before.get('git_commit')
                        or restored.get('build_version') != live_before.get('build_version')):
                    raise RuntimeFailure('rollback recovery readback differs from the pre-rollback ShellMCP version')
        except (RuntimeFailure, PreflightError, OSError, urllib.error.URLError) as restore:
            raise RuntimeFailure(f'ShellMCP rollback failed ({error}); service recovery failed ({restore})') from None
        raise RuntimeFailure(f'ShellMCP rollback failed ({error}); current version restored and read back') from None
    result = {'ok': True, 'command': 'shellmcp rollback', 'version_dir': target.name,
              'previous_dir': current.name, 'previous_version': previous,
              'version': live, 'service': contract}
    if queue_mode:
        result.update({'runtime_status': 'pending_external_hub_heartbeat',
                       'hub_heartbeat_required': True, 'process': process})
    print(json.dumps(result, sort_keys=True))


def cmd_shellmcp_update(args, layout: Layout, runner: Runner) -> None:
    require_root()
    check_disk_floor(layout.shellmcp_opt_root, 'ShellMCP install root')
    managed, contract = verify_shellmcp_service_contract(layout, runner)
    previous_target = shellmcp_current_target(layout)
    queue_mode = shellmcp_queue_mode(layout)
    legacy_digest = None
    current_link = layout.shellmcp_current_link()
    if (not managed and previous_target is None and not current_link.exists()
            and not current_link.is_symlink() and contract['exec_start'] == str(SHELLMCP_LEGACY_BINARY)):
        try:
            legacy_digest = shellmcp_legacy_binary_digest()
        except PreflightError:
            legacy_digest = None
    previous_manifest = None
    if queue_mode:
        before = None
        if managed:
            if previous_target is None or previous_target.parent != layout.shellmcp_versions_root():
                raise PreflightError('managed ShellMCP service has no package-owned current version')
            previous_manifest = shellmcp_version_manifest(previous_target)
            shellmcp_process_snapshot(layout, runner, previous_target / 'bin' / 'shellmcp', previous_manifest['sha256'])
        elif legacy_digest is not None:
            shellmcp_process_snapshot(layout, runner, Path(contract['exec_start']), legacy_digest)
        else:
            raise PreflightError('queue-mode ShellMCP legacy process cannot be matched to its binary')
    else:
        try:
            before = shellmcp_live_version(layout)
        except (OSError, urllib.error.URLError, RuntimeFailure) as error:
            if legacy_digest is not None and shellmcp_connection_refused(error):
                before = None
            else:
                raise PreflightError(f'cannot verify current ShellMCP service before update: {error}') from None
        if managed:
            if previous_target is None or previous_target.parent != layout.shellmcp_versions_root():
                raise PreflightError('managed ShellMCP service has no package-owned current version')
            previous_manifest = shellmcp_version_manifest(previous_target)
            if (before.get('git_commit') != previous_manifest['git_commit']
                    or before.get('build_version') != previous_manifest['build_version']):
                raise PreflightError('ShellMCP live version differs from its current package; refusing update')
    versions_root = layout.shellmcp_versions_root()
    staging = versions_root / f'.staging-{os.getpid()}'
    if staging.is_symlink():
        staging.unlink()
    else:
        shutil.rmtree(staging, ignore_errors=True)
    staging.mkdir(parents=True, mode=0o700)
    final = None
    try:
        manifest = verify_and_extract(Path(args.package), host_arch(), staging, only={SHELLMCP_PACKAGE_FILE})
        binary = staging / SHELLMCP_PACKAGE_FILE
        verify_elf_binary(binary)
        final = next_version_dir(versions_root, manifest['git_commit'])
        final.mkdir(parents=True)
        (final / 'bin').mkdir()
        shutil.copyfile(binary, final / 'bin' / 'shellmcp')
        os.chmod(final / 'bin' / 'shellmcp', 0o755)
        (final / 'manifest.json').write_text(json.dumps({
            'schema': PACKAGE_SCHEMA, 'git_commit': manifest['git_commit'],
            'build_version': manifest['build_version'], 'source_dirty': False,
            'sha256': manifest['files'][SHELLMCP_PACKAGE_FILE]['sha256'],
            'size': manifest['files'][SHELLMCP_PACKAGE_FILE]['size'],
        }, sort_keys=True, indent=2) + '\n')
        shellmcp_version_manifest(final)
    except (RuntimeFailure, PreflightError, OSError):
        if final is not None:
            shutil.rmtree(final, ignore_errors=True)
        raise
    finally:
        shutil.rmtree(staging, ignore_errors=True)

    current_link = layout.shellmcp_current_link()
    dropin = layout.shellmcp_service_dropin
    previous_dropin = dropin.read_bytes() if dropin.is_file() else None
    if previous_dropin is not None and not managed:
        raise PreflightError('refusing an unmanaged ShellMCP service drop-in')
    try:
        atomic_symlink(final, current_link)
        atomic_write(dropin, shellmcp_dropin_text(layout), 0o644)
        systemctl(runner, 'daemon-reload')
        systemctl(runner, 'restart', SHELLMCP_SERVICE)
        if queue_mode:
            version = None
            process = wait_shellmcp_process(layout, runner, final / 'bin' / 'shellmcp', manifest['files'][SHELLMCP_PACKAGE_FILE]['sha256'])
        else:
            version = wait_shellmcp_version(layout, manifest['git_commit'], manifest['build_version'])
    except (RuntimeFailure, PreflightError, OSError, urllib.error.URLError) as error:
        rollback_error = None
        try:
            if previous_target is None:
                current_link.unlink(missing_ok=True)
            else:
                atomic_symlink(previous_target, current_link)
            if previous_dropin is None:
                dropin.unlink(missing_ok=True)
            else:
                atomic_write(dropin, previous_dropin.decode('utf-8'), 0o644)
            systemctl(runner, 'daemon-reload')
            systemctl(runner, 'restart', SHELLMCP_SERVICE)
            if queue_mode and previous_target is not None and previous_manifest is not None:
                wait_shellmcp_process(layout, runner, previous_target / 'bin' / 'shellmcp', previous_manifest['sha256'])
            elif before is None:
                verify_shellmcp_legacy_restore(layout, runner, legacy_digest)
            else:
                restored = shellmcp_live_version(layout)
                if (restored.get('git_commit') != before.get('git_commit')
                        or restored.get('build_version') != before.get('build_version')):
                    raise RuntimeFailure('rollback readback differs from the pre-update ShellMCP version')
        except (RuntimeFailure, PreflightError, OSError, urllib.error.URLError) as restore:
            rollback_error = str(restore)
        restored_legacy = before is None and previous_target is None
        detail = (f' ShellMCP rollback failed: {rollback_error}' if rollback_error else
                  ' legacy service restored and binary/unit verified' if restored_legacy else
                  ' previous version restored and read back')
        raise RuntimeFailure(f'ShellMCP update failed ({error});{detail}') from None
    result = {'ok': True, 'command': 'shellmcp update', 'previous': before, 'version': version,
              'bootstrapped_from_legacy': previous_target is None,
              'version_dir': final.name, 'service': contract}
    if queue_mode:
        result.update({'runtime_status': 'pending_external_hub_heartbeat',
                       'hub_heartbeat_required': True, 'process': process})
    print(json.dumps(result, sort_keys=True))


def cmd_proxy_route_status(args, layout: Layout, runner: Runner) -> None:
    path = layout.proxy_route_unit_path
    state = None
    if layout.proxy_route_state_file.is_file():
        try:
            state = json.loads(layout.proxy_route_state_file.read_text())
        except (OSError, ValueError):
            raise RuntimeFailure('proxy route package ownership state is unreadable') from None
    active = systemctl(runner, 'is-active', PROXY_ROUTE_SERVICE, check=False)
    enabled = systemctl(runner, 'is-enabled', PROXY_ROUTE_SERVICE, check=False)
    print(json.dumps({'ok': True, 'command': 'proxy-route status',
                      'installed': path.is_file() and not path.is_symlink(),
                      'managed': isinstance(state, dict) and state.get('schema') == 'gptadmin.proxy-route-package/v1',
                      'active': active.stdout.strip() if active.returncode == 0 else 'inactive',
                      'enabled': enabled.stdout.strip() if enabled.returncode == 0 else 'disabled',
                      'path': str(path)}, sort_keys=True))


def cmd_proxy_route_install(args, layout: Layout, runner: Runner) -> None:
    require_root()
    hub = systemctl(runner, 'is-active', PRIMARY_SERVICE, check=False)
    if hub.returncode or hub.stdout.strip() != 'active':
        raise PreflightError('fixed proxy route unit may only be installed on the active Hub host')
    staging = layout.opt_root / f'.proxy-route-staging-{os.getpid()}'
    if staging.is_symlink():
        staging.unlink()
    else:
        shutil.rmtree(staging, ignore_errors=True)
    staging.mkdir(parents=True, mode=0o700)
    try:
        manifest = verify_and_extract(Path(args.package), host_arch(), staging, only={PROXY_ROUTE_PACKAGE_FILE})
    except (RuntimeFailure, PreflightError, OSError):
        shutil.rmtree(staging, ignore_errors=True)
        raise
    if PROXY_ROUTE_PACKAGE_FILE not in manifest['files']:
        shutil.rmtree(staging, ignore_errors=True)
        raise PreflightError('package does not ship this distribution fixed proxy route unit')
    source = staging / PROXY_ROUTE_PACKAGE_FILE
    unit_text = source.read_text()
    target = layout.proxy_route_unit_path
    state_path = layout.proxy_route_state_file
    new_digest = manifest['files'][PROXY_ROUTE_PACKAGE_FILE]['sha256']
    old_text = target.read_text() if target.is_file() and not target.is_symlink() else None
    old_state = None
    if state_path.is_file():
        try:
            old_state = json.loads(state_path.read_text())
        except (OSError, ValueError):
            raise PreflightError('proxy route package ownership state is unreadable; refusing overwrite') from None
    if target.exists() or target.is_symlink():
        if target.is_symlink() or old_text is None:
            raise PreflightError('existing proxy route unit is not a regular file; refusing overwrite')
        if old_text != unit_text and not (isinstance(old_state, dict)
                and old_state.get('schema') == 'gptadmin.proxy-route-package/v1'
                and old_state.get('sha256') == hashlib.sha256(old_text.encode()).hexdigest()):
            raise PreflightError('existing proxy route unit is not owned by the Full package manager')
    try:
        atomic_write(target, unit_text, 0o644)
        atomic_write(state_path, json.dumps({'schema': 'gptadmin.proxy-route-package/v1',
                    'git_commit': manifest['git_commit'], 'sha256': new_digest}, sort_keys=True) + '\n', 0o600)
        systemctl(runner, 'daemon-reload')
        loaded = runner.run(['systemctl', 'show', PROXY_ROUTE_SERVICE,
                             '-p', 'FragmentPath', '--value'], timeout=10)
        if loaded.returncode or Path(loaded.stdout.strip()).resolve() != target.resolve():
            raise RuntimeFailure('systemd did not read back the installed fixed proxy unit path')
    except (RuntimeFailure, OSError) as error:
        if old_text is None:
            target.unlink(missing_ok=True)
        else:
            atomic_write(target, old_text, 0o644)
        if old_state is None:
            state_path.unlink(missing_ok=True)
        else:
            atomic_write(state_path, json.dumps(old_state, sort_keys=True) + '\n', 0o600)
        systemctl(runner, 'daemon-reload', check=False)
        raise RuntimeFailure(f'proxy route unit install rolled back ({error})') from None
    finally:
        shutil.rmtree(staging, ignore_errors=True)
    print(json.dumps({'ok': True, 'command': 'proxy-route install', 'installed': True,
                      'enabled_or_started': False, 'path': str(target),
                      'git_commit': manifest['git_commit'], 'sha256': new_digest}, sort_keys=True))


def publish_admin_ui(source: Path, public_root: Path, commit: str) -> dict:
    """Atomically publish verified static assets while preserving the old UI."""
    public_root = Path(public_root)
    if not public_root.is_dir() or public_root.is_symlink():
        raise PreflightError('configured public directory is missing or unsafe')
    destination = public_root / 'admin'
    if destination.is_symlink() or (destination.exists() and not destination.is_dir()):
        raise PreflightError('existing admin UI destination is not a regular directory')
    index_hash = hashlib.sha256((source / 'index.html').read_bytes()).hexdigest()
    staging = public_root / f'.admin-ui-staging-{commit}-{os.getpid()}'
    if staging.exists():
        raise PreflightError('admin UI staging path already exists')
    switched = False
    previous = None
    try:
        shutil.copytree(source, staging)
        if destination.is_dir():
            retain_admin_ui_assets(destination / 'assets', staging / 'assets')
        for root, dirs, files in os.walk(staging):
            os.chmod(root, 0o755)
            for directory in dirs:
                os.chmod(Path(root) / directory, 0o755)
            for filename in files:
                path = Path(root) / filename
                if path.is_symlink() or not path.is_file():
                    raise PreflightError('admin UI source contains an unsafe entry')
                os.chmod(path, 0o644)
        if destination.exists():
            rename_exchange(staging, destination)
            switched = True
            previous = staging
        else:
            os.replace(staging, destination)
            switched = True
    except Exception:
        if staging.exists() and not switched:
            shutil.rmtree(staging, ignore_errors=True)
        raise
    return {'path': str(destination), 'previous': str(previous) if previous is not None else None,
            'git_commit': commit, 'index_sha256': index_hash}


def retain_admin_ui_assets(previous_assets: Path, candidate_assets: Path) -> None:
    """Keep old fingerprinted URLs resolvable after an index/asset tree exchange."""
    if not previous_assets.exists():
        return
    if previous_assets.is_symlink() or not previous_assets.is_dir():
        raise PreflightError('existing admin UI assets directory is unsafe')
    if candidate_assets.is_symlink() or not candidate_assets.is_dir():
        raise PreflightError('candidate admin UI assets directory is unsafe')
    for source in sorted(previous_assets.rglob('*')):
        if source.is_symlink():
            raise PreflightError('existing admin UI assets contain an unsafe entry')
        if not source.is_file():
            continue
        relative = source.relative_to(previous_assets)
        target = candidate_assets / relative
        target.parent.mkdir(parents=True, exist_ok=True)
        if target.exists():
            try:
                same = hashlib.sha256(source.read_bytes()).digest() == hashlib.sha256(target.read_bytes()).digest()
            except OSError:
                raise PreflightError(f'cannot compare retained admin UI asset: {relative.as_posix()}') from None
            if not same:
                raise PreflightError(f'admin UI asset name has conflicting contents: {relative.as_posix()}')
            continue
        try:
            shutil.copyfile(source, target)
        except OSError:
            raise PreflightError(f'cannot retain previous admin UI asset: {relative.as_posix()}') from None


def restore_admin_ui(receipt: dict, commit: str) -> None:
    """Exchange the previous static directory back without removing /admin."""
    destination = Path(receipt['path'])
    previous = Path(receipt['previous']) if receipt.get('previous') else None
    if previous is not None:
        rename_exchange(previous, destination)
        return
    empty = destination.with_name(f'.admin-ui-empty-{commit}-{os.getpid()}')
    if empty.exists():
        raise PreflightError('admin UI rollback placeholder already exists')
    empty.mkdir(mode=0o755)
    try:
        rename_exchange(empty, destination)
    except Exception:
        empty.rmdir()
        raise


def rename_exchange(left: Path, right: Path) -> None:
    """Linux atomic path exchange. Fail closed when RENAME_EXCHANGE is absent."""
    if not sys.platform.startswith('linux'):
        raise PreflightError('atomic admin UI replacement requires Linux renameat2')
    try:
        renameat2 = ctypes.CDLL(None, use_errno=True).renameat2
    except AttributeError:
        raise PreflightError('atomic admin UI replacement requires renameat2') from None
    renameat2.argtypes = [ctypes.c_int, ctypes.c_char_p, ctypes.c_int, ctypes.c_char_p, ctypes.c_uint]
    renameat2.restype = ctypes.c_int
    result = renameat2(-100, os.fsencode(left), -100, os.fsencode(right), 2)
    if result != 0:
        error = ctypes.get_errno()
        raise OSError(error, os.strerror(error), f'{left} <-> {right}')


def cmd_ui_publish(args, layout: Layout, runner: Runner) -> None:
    require_root()
    name = resolve_instance_name(getattr(args, 'name', None), layout)
    if name != 'primary':
        raise UsageError('admin UI publication is supported only for the primary node')
    current = current_target(layout)
    if current is None:
        raise PreflightError('no current Full package is installed')
    source, manifest = verify_ui_payload(current)
    env = read_installed_env(layout, name)
    public_root = Path(env.get('GPTADMIN_PUBLIC_DIR') or (Path(env.get('GPTADMIN_ROOT') or '.') / 'public'))
    receipt = publish_admin_ui(source, public_root, manifest['git_commit'])
    receipt['asset_count'] = sum(1 for _ in source.rglob('*') if _.is_file())
    print(json.dumps({'ok': True, 'command': 'ui-publish', **receipt}, sort_keys=True))


def channel_update_script() -> Path:
    for base in (Path(__file__).resolve().parent, HELPER_INSTALL_DIR):
        candidate = base / 'gptadmin_node_autoupdate.py'
        if candidate.is_file() and not candidate.is_symlink():
            return candidate
    raise PreflightError('the fleet updater script is not installed next to the node manager')


def run_channel_update(args) -> None:
    """Skip-the-wait: hand the run to the very code the update timer runs, so
    the enrolled channel, its selection and every check are identical."""
    if getattr(args, 'name', None):
        raise UsageError('a channel update applies every enrolled instance; omit --name')
    result = subprocess.run([sys.executable, str(channel_update_script())], check=False)
    raise SystemExit(result.returncode)


def require_planned_argument_pair(args):
    has_profile = getattr(args, 'planned_profile', None) is not None
    has_receipt = getattr(args, 'planned_receipt', None) is not None
    if has_profile != has_receipt:
        raise UsageError('planned updates require both --planned-profile and --planned-receipt')


def require_startable_with_leftovers(runner: Runner, unit: str) -> None:
    """Agent commands outlive the Node, and systemd never starts a unit with
    SendSIGKILL=no while one of them is alive: neither the new release nor the
    previous one would come up. Refuse while the current Node still serves."""
    result = runner.run(['systemctl', 'show', unit, '-p', 'SendSIGKILL', '--value'], timeout=10)
    if not result.returncode and (result.stdout or '').strip() == 'no':
        raise PreflightError(f'{unit} has SendSIGKILL=no, so it would not start again while agent commands run: '
                             'remove that setting from its drop-ins and run systemctl daemon-reload')


def cmd_update(args, layout: Layout, runner: Runner) -> None:
    require_planned_argument_pair(args)
    if getattr(args, 'package', None) is None:
        if getattr(args, 'ordered_invitation', None) is not None or getattr(args, 'ordered_domain_pubkey', None) is not None:
            raise UsageError('ordered invitations require an explicit --package')
        if getattr(args, 'planned_profile', None) is not None or getattr(args, 'planned_receipt', None) is not None:
            raise UsageError('planned updates require an explicit --package; refusing channel fallback')
        run_channel_update(args)
        return
    require_root()
    with lifecycle_lock(layout):
        with UpdateBudget(getattr(args, 'operation_deadline_secs', None)) as budget:
            return update_with_budget(args, layout, runner, budget)


def update_with_budget(args, layout: Layout, runner: Runner, budget: UpdateBudget) -> None:
    require_root()
    expected_revision = getattr(args, 'expected_revision', None)
    require_current_revision(layout, expected_revision)
    name = resolve_instance_name(args.name, layout)
    env = read_installed_env(layout, name)
    if getattr(args, 'planned_profile', None) is not None:
        require_planned_update_role(env)
    prior = read_managed_planned_record(layout, name)
    if prior and getattr(args, 'planned_profile', None) is None:
        if prior.get('phase') != 'rolled-back' or prior.get('restored_slot') is not None:
            raise PreflightError('active planned slot requires the explicit planned lifecycle')
    requested_node_url = getattr(args, 'node_public_url', None)
    if requested_node_url is not None:
        requested_node_url = validate_node_public_url(requested_node_url)
        if not getattr(args, 'require_drain', False):
            raise UsageError('--node-public-url updates require --require-drain')
    requested_legacy_origins = getattr(args, 'legacy_public_origins', None)
    if requested_legacy_origins is not None:
        requested_legacy_origins = validate_legacy_public_origins(requested_legacy_origins)
        if not getattr(args, 'require_drain', False):
            raise UsageError('--legacy-public-origins updates require --require-drain')
    requested_ordered_invitation = getattr(args, 'ordered_invitation', None)
    config = Path(env.get('GPTADMIN_CONFIG_DIR') or layout.config(name))
    supplied_pin = getattr(args, 'ordered_domain_pubkey', None)
    if supplied_pin is not None and requested_ordered_invitation is None:
        raise UsageError('--ordered-domain-pubkey requires --ordered-invitation')
    ordered_invitation = None
    if requested_ordered_invitation is not None:
        pin, _, _ = ordered_settings(config, supplied_pin, env)
        if not pin:
            raise PreflightError('ordered invitation requires an installed root or --ordered-domain-pubkey HEX')
        source = Path(requested_ordered_invitation)
        if source.is_symlink() or not source.is_file() or source.stat().st_size > 256 * 1024:
            raise PreflightError('ordered invitation is missing, unsafe or too large')
        ordered_invitation = source.read_text(encoding='utf-8').strip()
        if not ordered_invitation:
            raise PreflightError('ordered invitation is empty')
    token = read_admin_token(layout, name, env)
    origin = origin_from_env(env)
    current = current_target(layout)
    if current is None:
        raise PreflightError('no current version installed; run install first')
    previous_manifest = manifest_summary(current) or {}
    require_startable_with_leftovers(runner, layout.unit_instance(name))
    arch = host_arch()
    check_disk_floor(layout.opt_root, 'install root')

    snapshot = deadline_preflight_snapshot(layout, runner, name, current, previous_manifest)
    staging_owner = {}
    staging = None
    reuse_slot = None
    try:
        # Preflight: full digest + ELF verification into a staging dir (no install mutation yet).
        versions_root = layout.versions_root()
        staging = versions_root / f'.staging-{secrets.token_hex(12)}'
        if os.path.lexists(staging):
            raise PreflightError('candidate staging path already exists')
        extraction = {'staging_owner': staging_owner} if snapshot is not None else {}
        manifest = verify_and_extract(Path(args.package), arch, staging, layout=layout, **extraction)
        verify_elf_binary(staging / 'bin' / 'gptadmin-node')
        if manifest['build_version'] >= 1271:
            preflight_ordered_upgrade(staging, config, env, ordered_invitation, supplied_pin,
                                      archive=layout.state(name) / 'ordered-roster.v1.json')
            if getattr(args, 'site_reader_pending', False) and env.get('GPTADMIN_AUTH_MODE') == 'reader':
                env = {**env, '_SITE_READER_PENDING': True}
        if (previous_manifest.get('build_version') or 0) >= 1271 > manifest['build_version']:
            raise PreflightError('use managed rollback for a pre-v2 Full version')
        new_commit = manifest['git_commit']
        has_admin_ui = any(name.startswith('public/admin/') for name in manifest.get('files', {}))
        if has_admin_ui:
            verify_ui_payload(staging)
        if getattr(args, 'planned_profile', None) is None:
            try:
                reuse_slot = reusable_release_slot(layout, name, manifest)
            except (UpdateDeadlineExceeded, UpdateInterrupted):
                raise
            except (OSError, RuntimeFailure, PreflightError):
                capture_completed_staging_owner(layout, staging, staging_owner)
                cleanup_deadline_staging(layout, staging, staging_owner)
                raise
            if reuse_slot is not None:
                capture_completed_staging_owner(layout, staging, staging_owner)
                if not cleanup_deadline_staging(layout, staging, staging_owner):
                    raise PreflightError('cannot remove redundant verified staging safely')
                staging_owner.clear()
                staging = None

    except UpdateDeadlineExceeded:
        budget.cleanup()
        if snapshot is not None and cleanup_deadline_staging(layout, staging, staging_owner):
            emit_deadline_no_replacement(layout, runner, name, origin, token, current,
                                         previous_manifest, snapshot, args.package)
        raise

    planned_profile = getattr(args, 'planned_profile', None)
    if planned_profile is not None:
        if requested_node_url or requested_legacy_origins or requested_ordered_invitation:
            raise PreflightError("planned update cannot change authorization, route URLs or the roster")
        result = update_planned_process_owned(
            layout, runner, name=name, staging=staging, manifest=manifest, current=current, env=env,
            token=token, profile=planned_profile, task_id=getattr(args, 'planned_receipt', None),
            expected_revision=expected_revision)
        print(json.dumps(result, sort_keys=True))
        return

    # The host's helpers must match the package that is about to become
    # current. Refresh them from the verified staging before any live
    # mutation, so a helper that cannot be written fails the update closed.
    candidate_slot = reuse_slot or staging
    try:
        refresh_installed_helpers(candidate_slot)
    except UpdateDeadlineExceeded:
        budget.cleanup()
        if snapshot is not None and cleanup_deadline_staging(layout, staging, staging_owner):
            emit_deadline_no_replacement(layout, runner, name, origin, token, current,
                                         previous_manifest, snapshot, args.package)
        raise

    # Never fall back to a stop/start update if the configured listener is down.
    if socket_unit_path(name).is_file():
        if ordered_invitation and not ordered_settings(config, None, env)[0]:
            raise PreflightError('socket update requires a previously installed ordered domain pin')
        # Existing-slot promotion is exactly the same read-only path used by
        # managed rollback; no candidate bytes or explicit rollback link change.
        if reuse_slot is not None and reusable_release_slot(layout, name, manifest) != reuse_slot:
            raise PreflightError('verified candidate reuse identity changed')
        existing = {'rollback': True} if reuse_slot is not None else {}
        result = update_socket_controller(layout, runner, name=name, staging=candidate_slot,
                                           manifest=manifest, env=env, token=token,
                                           expected_revision=expected_revision, invitation=ordered_invitation,
                                           budget=budget, **existing)
        print(json.dumps(result, sort_keys=True))
        return

    # Existing primary installs also need lifecycle migration. Reload before
    # drain/restart so stopping the old process cannot invoke legacy HA hooks.
    if name == 'primary':
        prepare_primary_dropin()
        systemctl(runner, 'daemon-reload')

    unit = layout.unit_instance(name)
    env_path = layout.env_file(name).resolve(strict=True)
    previous_env_text = env_path.read_text() if any(value is not None for value in (
        requested_node_url, requested_legacy_origins, requested_ordered_invitation)) else None
    invitation_path = config / 'ordered-invitation.json'
    previous_invitation = invitation_path.read_bytes() if invitation_path.is_file() else None
    created_pin = False
    drain_receipt: dict = {}
    # The compatibility correction is limited to the exact installed unified
    # node revision pinned by the existing compare-and-swap contract.
    drain_manifest = previous_manifest if expected_revision == LEGACY_FOLLOWER_DRAIN_REVISION else None
    drain_active = prepare_update_drain(origin, token, args.wait_secs,
                                        getattr(args, 'require_drain', False), budget,
                                        current_manifest=drain_manifest, receipt=drain_receipt)

    final = None
    env_updated = False
    ui_receipt = None
    pending = None
    try:
        require_current_revision(layout, expected_revision)
        pending = pin_pending_switch(layout, current)
        if reuse_slot is None:
            final = next_version_dir(versions_root, new_commit)
            os.rename(staging, final)
        else:
            if reusable_release_slot(layout, name, manifest) != reuse_slot:
                raise PreflightError('verified candidate reuse identity changed')
            final = reuse_slot
        if any(value is not None for value in (
                requested_node_url, requested_legacy_origins, requested_ordered_invitation)):
            updated_env = parse_env_file(env_path)
            if requested_node_url is not None:
                updated_env['GPTADMIN_NODE_PUBLIC_URL'] = requested_node_url
            if requested_legacy_origins is not None:
                updated_env['GPTADMIN_LEGACY_PUBLIC_ORIGINS'] = requested_legacy_origins
            if ordered_invitation is not None:
                created_pin = save_ordered_pin(config, pin)
                save_ordered_invitation(config, updated_env, ordered_invitation)
            write_env_file(env_path, updated_env)
            env_updated = True
        switch_current(layout, final, expected_revision=expected_revision)
        sync_cpu_budget(layout, runner, unit, final)
        systemctl(runner, 'restart', unit)
        wait_managed_healthy(origin, new_commit, runner, unit, final)
        wait_ordered_observer(layout, name, env, final, origin, service_identity(runner, unit)['pid'])
        if name == 'primary' and has_admin_ui:
            ui_source, ui_manifest = verify_ui_payload(final)
            public_root = Path(env.get('GPTADMIN_PUBLIC_DIR') or (Path(env.get('GPTADMIN_ROOT') or '.') / 'public'))
            ui_receipt = publish_admin_ui(ui_source, public_root, ui_manifest['git_commit'])
        atomic_link(layout.previous_link(), current)
        pending.unlink()
    except (RuntimeFailure, PreflightError, OSError) as error:
        budget.cleanup()
        if current_target(layout) != final:
            # Never overwrite or restart a newer deployment after a failed CAS.
            # Cancel only our unchanged runtime's drain, not a peer's runtime.
            if current_target(layout) == current:
                if pending is not None:
                    pending.unlink(missing_ok=True)
                if env_updated and previous_env_text is not None:
                    atomic_write(env_path, previous_env_text, 0o600)
                if ordered_invitation is not None:
                    if created_pin:
                        (config / 'ordered-mesh' / 'domain.key.pub').unlink(missing_ok=True)
                    if previous_invitation is None:
                        invitation_path.unlink(missing_ok=True)
                    else:
                        atomic_write(invitation_path, previous_invitation, 0o600)
                if drain_active:
                    drain_cancel(origin, token)
            raise RuntimeFailure(f'update aborted before current switch: {error}') from None
        # Roll back only the candidate we actually installed.
        rollback_note = ''
        try:
            require_current_revision(layout, new_commit)
            if ui_receipt is not None:
                restore_admin_ui(ui_receipt, new_commit)
            if env_updated and previous_env_text is not None:
                atomic_write(env_path, previous_env_text, 0o600)
            if ordered_invitation is not None:
                if created_pin:
                    (config / 'ordered-mesh' / 'domain.key.pub').unlink(missing_ok=True)
                if previous_invitation is None:
                    invitation_path.unlink(missing_ok=True)
                else:
                    atomic_write(invitation_path, previous_invitation, 0o600)
            switch_current(layout, current, expected_revision=new_commit)
            pending.unlink(missing_ok=True)
            sync_cpu_budget(layout, runner, unit, current)
            if (previous_manifest.get('build_version') or 0) < 1271 <= manifest['build_version']:
                systemctl(runner, 'stop', unit, timeout=SOCKET_STOP_TIMEOUT_SECS)
                restore_ordered_legacy(layout, name, env, final, current)
            systemctl(runner, 'restart', unit)
            wait_managed_healthy(origin, previous_manifest.get('git_commit') or '', runner, unit, current)
            wait_ordered_observer(layout, name, env, current, origin, service_identity(runner, unit)['pid'])
            if not drain_cancel(origin, token):
                raise RuntimeFailure('rollback drain cancel unverified')
        except (RuntimeFailure, PreflightError, OSError) as rollback_error:
            rollback_note = f' ROLLBACK ALSO FAILED: {rollback_error}'
        error_text, reuse_proof = str(error), True
        if not rollback_note:
            # Persist the exact failed candidate identity before authorizing
            # another retry; legacy has no terminal socket release journal.
            try:
                write_deadline_candidate_record(layout, name, current, final, manifest)
            except (OSError, RuntimeFailure, PreflightError) as proof_error:
                # The old release is serving and verified. Without the proof the
                # same candidate is only unpacked again, nobody has to step in.
                reuse_proof = False
                error_text = f'{error_text}; candidate reuse proof not recorded: {proof_error}'
        if not rollback_note and reuse_proof and isinstance(error, UpdateDeadlineExceeded):
            print(json.dumps({'ok':False,'command':'update','name':name,
                'reason':'verified_deadline_rollback','target_commit':new_commit,
                'restored_commit':previous_manifest['git_commit'],
                'version_dir':current.name,'rollback_verified':True}, sort_keys=True))
        raise RuntimeFailure(
            f'update to {final.name if final else new_commit} failed ({error_text});{rollback_note} '
            f'{"rolled back to " + current.name if not rollback_note else "manual recovery required"}') from None
    budget.cleanup()
    if not drain_cancel(origin, token):
        raise RuntimeFailure('new version healthy but drain cancel unverified; manual recovery required')
    print(json.dumps({
        'ok': True, 'command': 'update', 'name': name, 'unit': unit,
        'version_dir': final.name, 'previous_dir': current.name,
        'git_commit': new_commit, 'build_version': manifest.get('build_version'),
        'node_public_url': requested_node_url, 'admin_ui': ui_receipt, 'drain': drain_receipt,
    }, sort_keys=True))


def cmd_rollback(args, layout: Layout, runner: Runner) -> None:
    require_planned_argument_pair(args)
    require_root()
    expected_revision = getattr(args, 'expected_revision', None)
    if getattr(args, 'planned_profile', None) is not None and expected_revision is None:
        raise UsageError('planned rollback requires --expected-revision of the current installed release')
    with lifecycle_lock(layout):
        require_current_revision(layout, expected_revision)
        return rollback_locked(args, layout, runner)


def rollback_locked(args, layout, runner):
    name = resolve_instance_name(args.name, layout)
    env = read_installed_env(layout, name)
    if getattr(args, 'planned_profile', None) is not None:
        require_planned_update_role(env)
    token = read_admin_token(layout, name, env)
    origin = origin_from_env(env)
    current = current_target(layout)
    if current is None:
        raise PreflightError('no current version installed; nothing to roll back')
    require_startable_with_leftovers(runner, layout.unit_instance(name))
    previous = layout.previous_link()
    if not args.to and previous.is_symlink() and previous.resolve() != current:
        target = previous.resolve(strict=True)
        if target.parent != layout.versions_root().resolve():
            raise PreflightError('invalid previous release')
    else:
        target = select_rollback_dir(layout.versions_root(), current, args.to)
    if os.path.realpath(target) == os.path.realpath(current):
        raise UsageError(f'{target.name} is already the current version')
    target_manifest = manifest_summary(target) or {}
    checked_release(target, allow_adoption=True)
    if target_manifest.get('schema') != PACKAGE_SCHEMA or not parse_build_version(target_manifest.get('build_version')):
        raise PreflightError('invalid rollback release identity')
    config = Path(env.get('GPTADMIN_CONFIG_DIR') or layout.config(name))
    if (target_manifest.get('build_version') or 0) >= 1271:
        preflight_ordered_upgrade(target, config, env, archive=layout.state(name) / 'ordered-roster.v1.json')
    restore_ordered_legacy(layout, name, env, current, target, dry_run=True)
    planned_profile = getattr(args, 'planned_profile', None)
    if planned_profile is not None:
        result = update_planned_process_owned(
            layout, runner, name=name, staging=target, manifest=target_manifest, current=current, env=env,
            token=token, profile=planned_profile, task_id=getattr(args, 'planned_receipt', None),
            expected_revision=getattr(args, 'expected_revision', None), rollback=True)
        print(json.dumps({**result, 'command': 'rollback'}, sort_keys=True))
        return
    prior = read_managed_planned_record(layout, name)
    if prior and (prior.get('phase') != 'rolled-back' or prior.get('restored_slot') is not None):
        raise PreflightError('active planned slot requires explicit planned rollback')
    unit = layout.unit_instance(name)
    if socket_unit_path(name).is_file():
        result = update_socket_controller(layout, runner, name=name, staging=target,
            manifest=target_manifest, env=env, token=token, rollback=True,
            expected_revision=_manifest_for_dir(current)['git_commit'])
        print(json.dumps({**result, 'command': 'rollback', 'unit': unit}, sort_keys=True))
        return
    pending = pin_pending_switch(layout, current)
    # A caller that names the revision it installed gets a compare-and-swap.
    switch_current(layout, target, expected_revision=getattr(args, 'expected_revision', None))
    try:
        sync_cpu_budget(layout, runner, unit, target)
        if (target_manifest.get('build_version') or 0) < 1271 <= (_manifest_for_dir(current).get('build_version') or 0):
            systemctl(runner, 'stop', unit, timeout=SOCKET_STOP_TIMEOUT_SECS)
            restore_ordered_legacy(layout, name, env, current, target)
        systemctl(runner, 'restart', unit)
        wait_managed_healthy(origin, target_manifest.get('git_commit') or '', runner, unit, target)
        wait_ordered_observer(layout, name, env, target, origin, service_identity(runner, unit)['pid'])
        atomic_link(layout.previous_link(), current)
        pending.unlink()
    except (RuntimeFailure, PreflightError, OSError) as error:
        try:
            switch_current(layout, current)
            pending.unlink(missing_ok=True)
            sync_cpu_budget(layout, runner, unit, current)
            systemctl(runner, 'restart', unit)
        except (RuntimeFailure, OSError):
            pass
        raise RuntimeFailure(f'rollback to {target.name} failed: {error}') from None
    drain_cancel(origin, token)
    print(json.dumps({
        'ok': True, 'command': 'rollback', 'name': name, 'unit': unit,
        'version_dir': target.name, 'previous_dir': current.name,
        'git_commit': target_manifest.get('git_commit'),
    }, sort_keys=True))


# ---------------------------------------------------------------------------
# site-upgrade: readers first behind one local writer drain fence, writer last
# ---------------------------------------------------------------------------


RECOVERY_POLL_INTERVAL_SECS = 1.0

# Every file path and key name the guarded site upgrade depends on.
SITE_UPGRADE_SPEC = {
    'reader_state_file': 'auth-continuity/state.json',  # under layout.config(name)
    'writer_identity_file': 'shellmcp_identity.json',   # under layout.state(name)
    'state_keys': ('writer_id', 'read_only', 'pending', 'generation'),
    'identity_key': 'server_id',
    'member_row_prefix': 'shell:',
    'member_row_keys': ('outbound_ws', 'routing_ready'),
    'nodes_endpoint': '/admin/api/nodes',
}


def _site_reader_state(layout: Layout, name: str) -> Path:
    return layout.config(name) / SITE_UPGRADE_SPEC['reader_state_file']


def _site_writer_identity(layout: Layout, name: str) -> Path:
    return layout.state(name) / SITE_UPGRADE_SPEC['writer_identity_file']


def read_site_json(path: Path) -> dict | None:
    try:
        value = json.loads(path.read_text())
    except (OSError, ValueError):
        return None
    return value if isinstance(value, dict) else None


def classify_site_roles(layout: Layout, names: list[str]) -> dict[str, str]:
    """Reader: a writer seed, or continuity state marked read-only.

    The writer also carries an auth-continuity state file (read_only false on
    the real 1247 stand), so the file's flag decides; only its absence with no
    seed is a plain local writer.
    """
    roles = {}
    for name in names:
        try:
            env = read_installed_env(layout, name)
        except PreflightError:
            raise PreflightError(
                f'active node {name!r} has no installed env; cannot classify reader/writer') from None
        path = _site_reader_state(layout, name)
        present = path.is_file()
        state = read_site_json(path) if present else None
        if env.get('GPTADMIN_NODE_SEED', '').strip():
            roles[name] = 'reader'
        elif not present:
            roles[name] = 'writer'
        elif isinstance(state, dict) and type(state.get('read_only')) is bool:
            roles[name] = 'reader' if state['read_only'] else 'writer'
        else:
            raise PreflightError(
                f'node {name!r} has an unreadable auth-continuity state; cannot classify reader/writer')
    return roles


def site_upgrade_order(roles: dict[str, str]) -> dict:
    readers = sorted(name for name, role in roles.items() if role == 'reader')
    writers = sorted(name for name, role in roles.items() if role == 'writer')
    if readers and len(writers) != 1:
        raise PreflightError('no authorized local writer fence; coordinated upgrade required')
    return {'readers': readers, 'writers': writers}


def target_revision_mismatch(manifest: dict, target_revision: str) -> str | None:
    commit = manifest.get('git_commit')
    if commit == target_revision:
        return None
    return f'package git_commit {commit!r} does not match --target-revision {target_revision!r}'


def site_snapshot_problems(snapshot: dict) -> list[str]:
    """Validate the pre-switch auth-continuity and identity observations."""
    problems = []
    for label, expected_read_only in (('reader_state', True), ('writer_state', False)):
        state = snapshot.get(label)
        if not isinstance(state, dict):
            problems.append(f'{label} is unreadable')
            continue
        if not isinstance(state.get('writer_id'), str) or not state['writer_id']:
            problems.append(f'{label}.writer_id is not a string')
        if type(state.get('read_only')) is not bool or state.get('read_only') is not expected_read_only:
            problems.append(f'{label}.read_only is not {expected_read_only}')
        if type(state.get('pending')) is not bool:
            problems.append(f'{label}.pending is not a boolean')
        generation = state.get('generation')
        if type(generation) is not int or generation < 1:
            problems.append(f'{label}.generation is not a positive integer')
    identity = snapshot.get('writer_identity')
    if (not isinstance(identity, dict) or not isinstance(identity.get('server_id'), str)
            or not identity.get('server_id')):
        problems.append('writer_identity.server_id is not a string')
    return problems


def reader_reconnected(state, *, writer_server_id: str, generation: int) -> bool:
    return (isinstance(state, dict)
            and state.get('writer_id') == writer_server_id
            and state.get('read_only') is True
            and state.get('pending') is False
            and type(state.get('generation')) is int
            and state['generation'] == generation)


def member_row_connected(rows, member_name: str) -> bool:
    matches = [row for row in rows if isinstance(row, dict) and row.get('name') == member_name]
    return (len(matches) == 1
            and all(matches[0].get(key) is True for key in SITE_UPGRADE_SPEC['member_row_keys']))


def current_commit(layout: Layout) -> str | None:
    current = current_target(layout)
    return (manifest_summary(current) or {}).get('git_commit') if current else None


def writer_drain_active(origin: str, token: str) -> bool:
    try:
        status, payload = http_json('GET', origin + DRAIN_ENDPOINT, token=token, timeout=5)
    except (OSError, urllib.error.URLError):
        raise PreflightError('writer drain status is unreachable; refusing to upgrade without a verified fence') from None
    return status == 200 and isinstance(payload, dict) and payload.get('draining') is True


def wait_reader_recovery(layout: Layout, name: str, writer_origin: str, writer_token: str, *,
                         writer_server_id: str, generation: int, recovery_secs: float) -> None:
    deadline = time.monotonic() + recovery_secs
    member = SITE_UPGRADE_SPEC['member_row_prefix'] + name
    while True:
        state = read_site_json(_site_reader_state(layout, name))
        try:
            status, payload = http_json('GET', writer_origin + SITE_UPGRADE_SPEC['nodes_endpoint'],
                                        token=writer_token, timeout=5)
        except (OSError, urllib.error.URLError):
            status, payload = 0, None
        rows = payload.get('nodes') if isinstance(payload, dict) else None
        if (status == 200 and isinstance(rows, list)
                and reader_reconnected(state, writer_server_id=writer_server_id, generation=generation)
                and member_row_connected(rows, member)):
            return
        remaining = deadline - time.monotonic()
        if remaining <= 0:
            raise RuntimeFailure(
                f'reader {name!r} did not reconnect to the writer within {recovery_secs:.0f}s')
        time.sleep(min(RECOVERY_POLL_INTERVAL_SECS, max(0.01, remaining)))


def update_site_node(args, layout: Layout, runner: Runner, name: str, expected_revision: str, *, reader=False) -> None:
    namespace = argparse.Namespace(package=args.package, expected_revision=expected_revision,
                                   name=name, wait_secs=args.wait_secs, require_drain=True,
                                   node_public_url=None, legacy_public_origins=None,
                                   ordered_invitation=None, site_reader_pending=reader,
                                   operation_deadline_secs=args.operation_deadline_secs)
    cmd_update(namespace, layout, runner)
    print(json.dumps({'step': 'updated', 'name': name, 'expected_revision': expected_revision},
                     sort_keys=True), flush=True)


def upgrade_reader_behind_writer(args, layout: Layout, runner: Runner,
                                 reader: str, writer: str) -> None:
    """Fence the writer, update one reader, prove reconnection, release the fence.

    The fence is marked ours by entering the try: only a confirmed
    drain_begin reaches the finally, so every exit path cancels exactly
    our own fence and never another owner's drain.
    """
    reader_env = read_installed_env(layout, reader)
    writer_env = read_installed_env(layout, writer)
    writer_origin = origin_from_env(writer_env)
    writer_token = read_admin_token(layout, writer, writer_env)
    snapshot = {'reader_state': read_site_json(_site_reader_state(layout, reader)),
                'writer_state': read_site_json(_site_reader_state(layout, writer)),
                'writer_identity': read_site_json(_site_writer_identity(layout, writer))}
    problems = site_snapshot_problems(snapshot)
    if problems:
        raise PreflightError('auth-continuity snapshot invalid: ' + '; '.join(problems))
    if writer_drain_active(writer_origin, writer_token):
        raise PreflightError(
            f'writer {writer!r} is already draining; another owner\'s drain is never cleared')
    if not drain_begin(writer_origin, writer_token):
        raise RuntimeFailure(f'writer {writer!r} did not grant the drain fence; coordinated upgrade required')
    try:
        ready = drain_wait_ready(writer_origin, writer_token, args.writer_fence_secs)
        if ready.get('ready_to_stop') is not True:
            raise RuntimeFailure(f'writer {writer!r} drain fence did not reach ready_to_stop')
        print(json.dumps({'step': 'writer-fenced', 'reader': reader, 'writer': writer}, sort_keys=True), flush=True)
        expected = current_commit(layout)
        if not isinstance(expected, str):
            raise PreflightError('no current version installed; run install first')
        prior_slot = current_target(layout).name
        # The existing update switches and restores inside its own transaction: a
        # failure here is already undone (or nothing was switched), so it is re-raised as is.
        update_site_node(args, layout, runner, reader, expected, reader=True)
        try:
            wait_reader_recovery(layout, reader, writer_origin, writer_token,
                                 writer_server_id=snapshot['writer_identity']['server_id'],
                                 generation=snapshot['reader_state']['generation'],
                                 recovery_secs=args.recovery_secs)
        except Exception:
            # Undo only the switch this command made: current must still be the target it
            # installed, and the rollback runs under the lifecycle lock like any other.
            if current_commit(layout) != args.target_revision:
                raise RuntimeFailure(
                    f'current revision is no longer {args.target_revision!r} after reader {reader!r} '
                    'failed to recover; rollback skipped, manual recovery required') from None
            cmd_rollback(argparse.Namespace(name=reader, to=prior_slot,
                                            expected_revision=args.target_revision), layout, runner)
            raise
        print(json.dumps({'step': 'reader-recovered', 'name': reader}, sort_keys=True), flush=True)
    finally:
        if not drain_cancel(writer_origin, writer_token):
            raise RuntimeFailure('writer fence release unverified; manual recovery required')
    print(json.dumps({'step': 'writer-released', 'writer': writer}, sort_keys=True), flush=True)


def cmd_site_upgrade(args, layout: Layout, runner: Runner) -> None:
    """Guarded whole-site upgrade in the measured safe order (reader 502 evidence, 1247 stand)."""
    require_root()
    if not re.fullmatch(r'[0-9a-f]{40}', args.target_revision):
        raise UsageError('--target-revision must be a full lowercase Git commit SHA')
    plan = site_upgrade_order(classify_site_roles(layout, active_node_names(runner)))
    staging = layout.versions_root() / f'.staging-{secrets.token_hex(12)}'
    try:
        manifest = verify_and_extract(Path(args.package), host_arch(), staging, layout=layout)
        mismatch = target_revision_mismatch(manifest, args.target_revision)
        if mismatch:
            raise PreflightError(mismatch)
    finally:
        shutil.rmtree(staging, ignore_errors=True)
    summary = {'command': 'site-upgrade', 'dry_run': bool(args.dry_run),
               'target_revision': args.target_revision, 'readers': plan['readers'],
               'writers': plan['writers'], 'order': plan['readers'] + plan['writers']}
    # One JSON object per line, flushed: the stand correlates the steps with systemd live.
    print(json.dumps({'step': 'plan', **summary}, sort_keys=True), flush=True)
    if args.dry_run:
        print(json.dumps({'ok': True, **summary}, sort_keys=True), flush=True)
        return
    for reader in plan['readers']:
        upgrade_reader_behind_writer(args, layout, runner, reader, plan['writers'][0])
    for writer in plan['writers']:
        expected = current_commit(layout)
        if not isinstance(expected, str):
            raise PreflightError('no current version installed; run install first')
        update_site_node(args, layout, runner, writer, expected)
    if manifest['build_version'] >= 1271:
        for reader in plan['readers']:
            env = read_installed_env(layout, reader)
            identity = service_identity(runner, layout.unit_instance(reader))
            slot = Path(identity['executable']).parent.parent
            if _manifest_for_dir(slot).get('git_commit') != args.target_revision:
                raise RuntimeFailure('reader no longer runs the target release')
            wait_ordered_observer(layout, reader, env, slot, origin_from_env(env), identity['pid'])
    print(json.dumps({'ok': True, 'dry_run': False, **summary}, sort_keys=True), flush=True)


def cmd_uninstall(args, layout: Layout, runner: Runner) -> None:
    require_root()
    if args.purge and not args.purge_and_delete_data:
        raise UsageError('--purge requires typed confirmation flag --purge-and-delete-data')
    name = resolve_instance_name(args.name, layout)
    unit = layout.unit_instance(name)
    if name != 'primary' and socket_unit_path(name).is_file():
        remove_node_socket_activation(runner, name, read_installed_env(layout, name))
    systemctl(runner, 'stop', unit, check=False)
    systemctl(runner, 'disable', unit, check=False)
    removed = {'versions': False, 'current_link': False, 'unit_template': False,
               'state': False, 'config': False}
    remaining = [candidate for candidate in configured_names(layout) if candidate != name]
    if not remaining:
        # Code versions are shared machine-wide; remove them only with the last instance.
        if layout.versions_root().is_dir():
            shutil.rmtree(layout.versions_root(), ignore_errors=True)
            removed['versions'] = True
        if layout.current_link().is_symlink() or layout.current_link().exists():
            layout.current_link().unlink()
            removed['current_link'] = True
        if layout.unit_path.is_file():
            layout.unit_path.unlink()
            removed['unit_template'] = True
        systemctl(runner, 'daemon-reload', check=False)
    if args.purge:
        shutil.rmtree(layout.state(name), ignore_errors=True)
        removed['state'] = True
        shutil.rmtree(layout.config(name), ignore_errors=True)
        removed['config'] = True
    print(json.dumps({'ok': True, 'command': 'uninstall', 'name': name,
                      'purged': bool(args.purge), 'removed': removed}, sort_keys=True))


def cmd_grant_issue(args, layout: Layout, runner: Runner) -> None:
    token = os.environ.get(args.admin_token_env, '').strip()
    if not token:
        raise UsageError(f'environment variable {args.admin_token_env} is empty; '
                         'export the writer owner bearer token first')
    writer_text = args.writer_url or os.environ.get('GPTADMIN_WRITER_URL', '')
    if not writer_text:
        raise UsageError('--writer-url is required (or export GPTADMIN_WRITER_URL)')
    writer = validate_origin(writer_text, '--writer-url')
    if args.ttl_mins <= 0 or args.ttl_mins > 24 * 60:
        raise UsageError('--ttl-mins must be between 1 and 1440')
    url = writer + GRANT_ENDPOINT
    body = {'name': membership_target(args.name), 'ttl_minutes': args.ttl_mins}
    if args.frp_relay_ipv4:
        body['frp_relay_ipv4'] = args.frp_relay_ipv4
    if args.frp_spaceweb_pool:
        if not args.frp_relay_ipv4:
            raise UsageError('--frp-spaceweb-pool requires an approved --frp-relay-ipv4')
        zone, name = args.frp_spaceweb_pool
        body['frp_spaceweb_pool'] = {'zone': zone.lower().rstrip('.'), 'name': name.lower().rstrip('.')}
    try:
        status, payload = http_json('POST', url, token=token, body=body, timeout=JOIN_HTTP_TIMEOUT_SECS)
    except (OSError, urllib.error.URLError) as error:
        raise RuntimeFailure(f'writer unreachable at {url} ({type(error).__name__}); '
                             'is the writer node up?') from None
    if not 200 <= status < 300:
        raise RuntimeFailure(f'grant issue failed at {url}: HTTP {status} {payload!r}')
    print(json.dumps(payload if payload is not None else {}, sort_keys=True))


def full_user_join_path(path: Path, home: Path) -> Path:
    if path.is_symlink() or not path.resolve().is_relative_to(home):
        raise PreflightError('user join paths must be confined to the installed user home')
    return path


def full_user_join_file(path: Path, home: Path) -> Path:
    path = full_user_join_path(path, home)
    if not path.is_file() or path.stat().st_uid != os.geteuid() or path.stat().st_mode & 0o022:
        raise PreflightError('user join requires a protected installed Full profile')
    return path


def full_user_join_build(install: Path, home: Path, env: dict) -> dict:
    marker_path = full_user_join_file(install / 'gptadmin_installed_build.json', home)
    try:
        marker = json.loads(marker_path.read_text())
        version = str(marker.get('build_version', ''))
        commit = marker.get('git_commit', '')
        pkg = urllib.parse.urlsplit(marker.get('package_url', ''))
        port = int(env.get('HUB_PORT') or DEFAULT_BIND[1])
    except (OSError, ValueError, TypeError, AttributeError):
        raise PreflightError('installed Full release metadata is invalid') from None
    if (not re.fullmatch(r'[1-9][0-9]*', version)
            or not isinstance(commit, str) or not re.fullmatch(r'[0-9a-f]{40}', commit)
            or not re.fullmatch(r'[0-9a-f]{64}', str(marker.get('sha256', '')))
            or pkg.scheme != 'https' or pkg.netloc != 'github.com' or pkg.query or pkg.fragment
            or not re.fullmatch(
                r'/megamen32/gptadmin_opensource/releases/download/v' + version
                + r'/bezhands-[a-z0-9]+-[a-z0-9]+-full[.]tar[.]gz', pkg.path)
            or not 1 <= port <= 65535):
        raise PreflightError('user join requires an official installed Full release marker')
    try:
        status, live = http_json('GET', f'http://127.0.0.1:{port}/version',
                                 timeout=3, allow_redirects=False)
    except OSError:
        raise PreflightError('cannot confirm the live user Full version') from None
    if (status != 200 or not isinstance(live, dict) or live.get('ok') is not True
            or str(live.get('build_version')) != version or live.get('git_commit') != commit):
        raise PreflightError('live user Full does not match the installed release marker')
    return {'build_version': version, 'git_commit': commit}


def stage_full_user_join(args, origin: str) -> None:
    if (os.geteuid() == 0 or os.environ.get('GPTADMIN_INSTALL_MODE') != 'user'
            or args.identity_file or args.bind_port or args.connect_to
            or not args.join_grant_stdin or args.grant or len(args.endpoint or []) != 1):
        raise UsageError('--stage-user requires user mode, --join-grant-stdin, explicit HTTPS endpoint, '
                         'and no identity, bind-port or connect-to override')
    origin = validate_node_public_url(origin)
    endpoints = [validate_node_public_url(ep) for ep in args.endpoint]
    home = Path.home().resolve()
    cfg = Path(os.environ.get('GPTADMIN_CONFIG_DIR') or home / '.config' / 'gptadmin')
    install = Path(os.environ.get('GPTADMIN_HOME') or home / '.local' / 'share' / 'gptadmin')
    env = parse_env_file(full_user_join_file(cfg / 'gptadmin.env', home))
    if env.get('GPTADMIN_INSTALL_ROLE') != 'node' or env.get('INSTALL_HUB') != 'true':
        raise PreflightError('user join staging requires an installed Full')
    build = full_user_join_build(install, home, env)
    directory = Path(env.get('SHELL_IDENTITY_DIR') or env.get('SHELLMCP_IDENTITY_DIR') or cfg)
    try:
        executor = json.loads(full_user_join_file(directory / 'shellmcp_identity.json', home).read_text())
    except (OSError, ValueError):
        raise PreflightError('cannot read installed executor identity') from None
    if (not isinstance(executor, dict) or executor.get('name') != args.name
            or not all(isinstance(executor.get(k), str) and executor[k] for k in ('server_id', 'fingerprint'))):
        raise PreflightError('join requires the installed executor name and identity')
    try:
        version_status, writer_build = http_json('GET', origin + '/version', timeout=3,
                                                 allow_redirects=False)
    except (OSError, HTTPException):
        raise PreflightError('cannot confirm the requested writer build; no grant submitted') from None
    if (version_status != 200 or not isinstance(writer_build, dict)
            or writer_build.get('ok') is not True
            or str(writer_build.get('build_version')) != build['build_version']
            or writer_build.get('git_commit') != build['git_commit']):
        raise PreflightError('writer must match the verified Full build; no grant submitted')
    grant = read_join_grant_stdin()
    root = full_user_join_path(home / '.local' / 'state' / 'gptadmin' / 'join-staging', home)
    root.mkdir(mode=0o700, parents=True, exist_ok=True)
    if root.stat().st_uid != os.geteuid() or root.stat().st_mode & 0o077:
        raise PreflightError('user join staging directory must be owner-only')
    stage = Path(tempfile.mkdtemp(prefix='join-', dir=root))
    identity_path = stage / 'node-identity.json'
    identity = ensure_identity(identity_path)
    name = membership_target(args.name)
    pending = {'status': 'outcome_unknown', 'activated': False, 'stage': str(stage),
               'node_id': identity['node_id'], 'name': name, 'writer_url': origin, 'build': build}
    # Persist the candidate before contacting the writer so a crash after a
    # consumed grant can be reconciled, rather than replayed.
    pending_path = stage / 'outcome-unknown.json'
    atomic_write(pending_path, json.dumps(pending, sort_keys=True) + '\n', 0o600)
    body = build_join_body(identity, name, endpoints, None, build)
    body.update(local_id=executor['server_id'], local_fingerprint=executor['fingerprint'])
    try:
        status, result = http_json('POST', origin + '/admin/api/nodes/join-user', token=grant, body=body,
                                   timeout=JOIN_REGISTRATION_TIMEOUT_SECS, allow_redirects=False)
    except (OSError, HTTPException):
        raise RuntimeFailure(f'owner join outcome unknown; do not retry the grant; candidate: {stage}') from None
    if status in (400, 401, 403, 404, 410, 422):
        shutil.rmtree(stage)
        raise RuntimeFailure(f'owner rejected user join: HTTP {status}; no activation attempted')
    writer_id = result.get('writer_id') if isinstance(result, dict) else None
    response_writer_url = result.get('writer_url') if isinstance(result, dict) else None
    if (status != 200 or not isinstance(result, dict) or not isinstance(writer_id, str)
            or not re.fullmatch(r'[a-zA-Z0-9_.:-]{1,128}', writer_id)
            or not isinstance(response_writer_url, str) or response_writer_url.rstrip('/') != origin
            or result.get('node_id') != identity['node_id'] or result.get('name') != name
            or result.get('state') != 'joining'
            or type(result.get('membership_revision')) is not int or result['membership_revision'] < 1):
        raise RuntimeFailure(f'owner join outcome unknown; do not retry the grant; candidate: {stage}')
    try:
        status, view = http_json('GET', origin + '/admin/api/nodes/membership', token=identity['node_key'],
                                 timeout=JOIN_REGISTRATION_TIMEOUT_SECS, allow_redirects=False)
    except (OSError, HTTPException):
        raise RuntimeFailure(f'owner join outcome unknown; do not retry the grant; candidate: {stage}') from None
    receipt = {**pending, 'status': 'staged', 'writer_id': writer_id,
               'endpoint': endpoints[0], 'local_id': body['local_id'], 'local_fingerprint': body['local_fingerprint'],
               'membership_revision': result['membership_revision'],
               'owner_grant_consumed': True}
    if status != 200 or not confirmed_user_member(view, receipt, 'joining'):
        raise RuntimeFailure(f'owner join outcome unknown; do not retry the grant; candidate: {stage}')
    merge_identity(identity_path, {'writer_id': writer_id, 'writer_url': origin})
    atomic_write(stage / 'receipt.json', json.dumps(receipt, sort_keys=True) + '\n', 0o600)
    pending_path.unlink()
    print(json.dumps(receipt, sort_keys=True))


def confirmed_user_member(view, receipt, state):
    membership = view.get('membership') if isinstance(view, dict) else None
    nodes = membership.get('nodes') if isinstance(membership, dict) else None
    if not isinstance(nodes, list):
        return False
    matches = [row for row in nodes if isinstance(row, dict) and row.get('node_id') == receipt['node_id']]
    return (len(matches) == 1 and matches[0].get('state') == state
            and all(matches[0].get(k) == receipt[k] for k in ('name', 'local_id', 'local_fingerprint'))
            and matches[0].get('endpoints') == [receipt['endpoint']]
            and membership.get('writer_id') == receipt['writer_id'] and type(view.get('revision')) is int
            and membership.get('revision') == view['revision'] >= receipt['membership_revision'])


def activation_candidate(stage: Path, cfg: Path, install: Path):
    home = Path.home().resolve()
    root = home / '.local/state/gptadmin/join-staging'
    if (stage.parent != root or stage.resolve() != stage or not stage.name.startswith('join-')
            or stage.stat().st_uid != os.geteuid() or stage.stat().st_mode & 0o077
            or (stage / 'outcome-unknown.json').exists()):
        raise PreflightError('invalid user join stage')
    receipt, identity = [json.loads(full_user_join_file(stage / filename, home).read_text())
                         for filename in ('receipt.json', 'node-identity.json')]
    env = parse_env_file(full_user_join_file(cfg / 'gptadmin.env', home))
    directory = Path(env.get('SHELL_IDENTITY_DIR') or env.get('SHELLMCP_IDENTITY_DIR') or cfg)
    executor = json.loads(full_user_join_file(directory / 'shellmcp_identity.json', home).read_text())
    origin = validate_node_public_url(identity['writer_url'])
    if (env.get('GPTADMIN_INSTALL_ROLE') != 'node' or env.get('INSTALL_HUB') != 'true'
            or receipt['status'] != 'staged' or receipt['activated'] is not False
            or receipt['owner_grant_consumed'] is not True or receipt['stage'] != str(stage)
            or type(receipt['membership_revision']) is not int or receipt['membership_revision'] < 1
            or any(identity[k] != receipt[k] for k in ('node_id', 'writer_id', 'writer_url'))
            or receipt['name'] != membership_target(executor['name'])
            or receipt['local_id'] != executor['server_id'] or receipt['local_fingerprint'] != executor['fingerprint']
            or receipt['build'] != full_user_join_build(install, home, env)):
        raise PreflightError('staged identity no longer matches the installed Full')
    status, view = http_json('GET', origin + '/admin/api/nodes/membership', token=identity['node_key'],
                             timeout=JOIN_REGISTRATION_TIMEOUT_SECS, allow_redirects=False)
    if status != 200 or not confirmed_user_member(view, receipt, 'joining'):
        raise PreflightError('writer no longer confirms the staged executor')
    status, build = http_json('GET', origin + '/version', timeout=3, allow_redirects=False)
    if (status != 200 or not isinstance(build, dict) or build.get('ok') is not True
            or str(build.get('build_version')) != receipt['build']['build_version']
            or build.get('git_commit') != receipt['build']['git_commit']):
        raise PreflightError('writer build changed since staging')
    return receipt, identity


def cmd_join(args, layout: Layout, runner: Runner) -> None:
    if getattr(args, 'stage_user', False) or args.identity_file:
        return join_node(args, layout)
    with lifecycle_lock(layout):
        return join_node(args, layout)


def join_node(args, layout: Layout) -> None:
    validate_name(args.name)
    origin = validate_origin(args.url, '--url')
    supplied_pin = getattr(args, 'ordered_domain_pubkey', None)
    if supplied_pin is not None and (args.identity_file or getattr(args, 'stage_user', False)):
        raise UsageError('--ordered-domain-pubkey requires an installed node')
    if getattr(args, 'stage_user', False):
        return stage_full_user_join(args, origin)
    if getattr(args, 'join_grant_stdin', False):
        if args.grant:
            raise UsageError('--grant and --join-grant-stdin are mutually exclusive')
        args.grant = read_join_grant_stdin()
    if not args.grant:
        raise UsageError('--grant or --join-grant-stdin is required')

    env = {} if args.identity_file else read_installed_env(layout, args.name)
    bind_port = int(args.bind_port or env.get('GPTADMIN_HUB_PORT') or DEFAULT_BIND[1])
    if not 1 <= bind_port <= 65535:
        raise UsageError('--bind-port must be between 1 and 65535')
    current = current_target(layout) if not args.identity_file else None
    manifest = manifest_summary(current) if current else None
    if args.endpoint:
        endpoints = [validate_origin(ep, '--endpoint') for ep in args.endpoint]
        connect_to = args.connect_to
    else:
        parsed = urllib.parse.urlsplit(origin)
        join_port = parsed.port or (443 if parsed.scheme == 'https' else 80)
        lan_ip = local_lan_ip(parsed.hostname, join_port) or fallback_lan_ip()
        if not lan_ip:
            raise PreflightError('could not determine the local LAN address; pass --endpoint explicitly')
        endpoints = [f'http://{lan_ip}:{bind_port}']
        connect_to = args.connect_to or lan_ip
    if connect_to:
        try:
            socket.inet_pton(socket.AF_INET6 if ':' in connect_to else socket.AF_INET, connect_to)
        except OSError:
            raise UsageError('--connect-to must be a literal IP address') from None

    identity_path = Path(args.identity_file) if args.identity_file else layout.identity_file(args.name)
    identity_path.parent.mkdir(parents=True, exist_ok=True, mode=0o700)
    env_path = layout.env_file(args.name) if not args.identity_file else None
    installed_env = parse_env_file(env_path) if env_path and env_path.is_file() else None
    config = Path(env.get('GPTADMIN_CONFIG_DIR') or layout.config(args.name)) if installed_env is not None else None
    ordered_id, pin = ordered_join_keys(current, config, env, supplied_pin) if config else (None, None)
    payload = perform_join(origin, args.grant, identity_path, args.name,
                           endpoints, connect_to, manifest, ordered_id, config=config, pin=pin)
    identity = json.loads(identity_path.read_text(encoding='utf-8'))
    if installed_env is not None:
        writer_id = str(identity.get('writer_id') or '').strip()
        writer_url = str(identity.get('writer_url') or '').strip()
        if writer_id:
            installed_env['GPTADMIN_AUTH_SOURCE_ID'] = writer_id
        if writer_url:
            installed_env['GPTADMIN_NODE_SEED'] = writer_url
        if payload.get('ordered_invitation'):
            save_ordered_invitation(config, installed_env, payload['ordered_invitation'])
        write_env_file(env_path, installed_env)
    print(json.dumps({'ok': True, 'command': 'join', 'name': args.name,
                      'writer_url': identity.get('writer_url'),
                      'writer_id': identity.get('writer_id'),
                      'membership': payload}, sort_keys=True))


ACTIVE_NODE_DISCOVERY_TIMEOUT = 30


def active_node_names(runner: Runner) -> list[str]:
    try:
        result = runner.run(['systemctl', 'list-units', 'gptadmin-node@*.service',
                             '--state=active', '--plain', '--no-legend'],
                            timeout=ACTIVE_NODE_DISCOVERY_TIMEOUT)
    except subprocess.TimeoutExpired as error:
        raise PreflightError(
            'active Bez Hands Full discovery exceeded its finite deadline; retry later'
        ) from error
    if result.returncode:
        raise RuntimeFailure('could not enumerate active Bez Hands Full instances')
    names = []
    for line in result.stdout.splitlines():
        unit = line.split()[0] if line.split() else ''
        if unit.startswith('gptadmin-node@') and unit.endswith('.service'):
            name = unit[len('gptadmin-node@'):-len('.service')]
            validate_name(name)
            names.append(name)
    if primary_unified_node(runner) and 'primary' not in names:
        names.append('primary')
    if not 1 <= len(names) <= 8 or len(names) != len(set(names)):
        raise PreflightError('automatic updates require 1..8 distinct active Bez Hands Full instances')
    return sorted(names)


def active_node_versions(layout: Layout, names: list[str]) -> dict[str, dict]:
    """Read the live source/version baseline for every explicitly enrolled process."""
    versions = {}
    for name in names:
        env = read_primary_effective_env() if name == 'primary' else read_installed_env(layout, name)
        status, version = http_json('GET', origin_from_env(env) + '/version')
        build = parse_build_version(version.get('build_version')) if isinstance(version, dict) else None
        if (status != 200 or not isinstance(version, dict) or version.get('name') != 'gptadmin-go-hub'
                or not re.fullmatch(r'[0-9a-f]{40}', str(version.get('git_commit', '')))
                or build is None):
            raise PreflightError(f'live Full version could not be verified for {name}')
        versions[name] = {'git_commit': version['git_commit'], 'build_version': build}
    return versions


def primary_unified_node(runner: Runner) -> bool:
    primary_env = PRIMARY_ENV_FILE.is_file() and not PRIMARY_ENV_FILE.is_symlink()
    base_env = PRIMARY_BASE_ENV_FILE.is_file() and not PRIMARY_BASE_ENV_FILE.is_symlink()
    if not primary_env and not base_env:
        return False
    if runner.run(['systemctl', 'is-active', PRIMARY_SERVICE], timeout=5).returncode:
        return False
    service = runner.run(['systemctl', 'show', PRIMARY_SERVICE, '-p', 'ExecStart', '--value'], timeout=5)
    supported_execs = (
        '/opt/gptadmin/bin/gptadmin-node',
        '/opt/gptadmin-node/current/bin/gptadmin-node',
    )
    if service.returncode or not any(path in service.stdout for path in supported_execs):
        return False
    env = read_primary_effective_env()
    status, version = http_json('GET', origin_from_env(env) + '/version')
    return (status == 200 and isinstance(version, dict)
            and version.get('name') == 'gptadmin-go-hub'
            and re.fullmatch(r'[0-9a-f]{40}', str(version.get('git_commit', ''))) is not None)


def prepare_primary_node(layout: Layout, runner: Runner) -> None:
    """Adopt the existing unified primary Full into the same version-pointer updater."""
    if not primary_unified_node(runner):
        return
    layout.opt_root.mkdir(parents=True, exist_ok=True)
    with lifecycle_lock(layout):
        return adopt_primary_locked(layout, runner)


def adopt_primary_locked(layout, runner):
    st = PRIMARY_ENV_FILE.stat()
    if st.st_uid != 0 or st.st_mode & 0o077:
        raise PreflightError('primary Full environment is not root-owned and private')
    if PRIMARY_BINARY.is_symlink() or not PRIMARY_BINARY.is_file() or PRIMARY_BINARY.stat().st_uid != 0:
        raise PreflightError('primary Full binary is not a protected regular file')
    env = read_primary_effective_env()
    if not (env.get('CTL_TOKEN') or env.get('ADMIN_PASSWORD')):
        raise PreflightError('primary Full lacks its local drain credential')
    status, version = http_json('GET', origin_from_env(env) + '/version')
    build = parse_build_version(version.get('build_version')) if isinstance(version, dict) else None
    if (status != 200 or not isinstance(version, dict) or version.get('name') != 'gptadmin-go-hub'
            or not re.fullmatch(r'[0-9a-f]{40}', str(version.get('git_commit', '')))
            or build is None):
        raise PreflightError('primary Full version could not be verified')
    version = {**version, 'build_version': build}
    version_dir = current_target(layout)
    if version_dir is not None:
        validate_primary_current(version_dir, version)
    else:
        versions = layout.versions_root()
        versions.mkdir(mode=0o755, parents=True, exist_ok=True)
        commit = version['git_commit']
        sources = [PRIMARY_BINARY]
        tools = [PRIMARY_BINARY.with_name(Path(entry).name) for entry in sorted(ORDERED_PACKAGE_FILES)]
        config = Path(env.get('GPTADMIN_CONFIG_DIR') or PRIMARY_BASE_ENV_FILE.parent)
        settings = Path(env.get('GPTADMIN_ORDERED_CONFIG_FILE') or config / 'ordered.json')
        if any(os.path.lexists(tool) for tool in tools) or (settings.exists() and env.get('GPTADMIN_MESH_MODE', 'ordered') == 'ordered'):
            for tool in tools:
                verify_elf_binary(tool)
                if tool.stat().st_uid != 0 or tool.stat().st_mode & 0o022:
                    raise PreflightError('unprotected primary ordered executable')
            sources.extend(tools)
        reserve_release(layout, 'adopted:' + commit)
        version_dir = next_version_dir(versions, commit)
        binary_dir = version_dir / 'bin'
        binary_dir.mkdir(parents=True, mode=0o755)
        files = {}
        for source in sources:
            dest = binary_dir / source.name
            shutil.copy2(source, dest)
            os.chmod(dest, 0o755)
            files['bin/' + dest.name] = {'sha256': hashlib.sha256(dest.read_bytes()).hexdigest(),
                                         'size': dest.stat().st_size}
        manifest = {
            'schema': PACKAGE_SCHEMA, 'git_commit': commit,
            'build_version': version['build_version'], 'platform': 'linux',
            'arch': host_arch(), 'source_dirty': False,
            'files': files,
        }
        atomic_write(version_dir / 'manifest.json', json.dumps(manifest, sort_keys=True) + '\n', 0o644)
        switch_current(layout, version_dir)
    config_dir = layout.config('primary')
    config_dir.mkdir(mode=0o700, parents=True, exist_ok=True)
    env_alias = layout.env_file('primary')
    if env_alias.exists() and not env_alias.is_symlink():
        if env_alias.read_bytes() != PRIMARY_ENV_FILE.read_bytes():
            raise PreflightError('primary Full manager environment already has a different owner')
    elif env_alias.is_symlink():
        if env_alias.resolve() != PRIMARY_ENV_FILE.resolve():
            raise PreflightError('primary Full manager environment symlink points elsewhere')
    else:
        os.symlink(PRIMARY_ENV_FILE, env_alias)
    prepare_primary_dropin()



def prepare_primary_dropin() -> None:
    """Preserve the established lifecycle hardening; socket migration is explicit."""
    dropin = ('[Unit]\nOnFailure=\n\n[Service]\nExecStop=\nExecStopPost=\n'
              'ExecStartPost=\nExecStart=\nExecStart=/opt/gptadmin-node/current/bin/gptadmin-node\n')
    legacy = '[Service]\nExecStart=\nExecStart=/opt/gptadmin-node/current/bin/gptadmin-node\n'
    if PRIMARY_DROPIN.exists() and PRIMARY_DROPIN.read_text() not in (legacy, dropin):
        raise PreflightError('primary auto-update service drop-in already has different contents')
    atomic_write(PRIMARY_DROPIN, dropin, 0o644)

def install_primary_socket_activation(runner) -> None:
    """Install only new canonical primary socket artifacts."""
    socket_dropin = ('[Unit]\nRequires=gptadmin-hub.socket\nAfter=gptadmin-hub.socket\n'
                     '\n[Service]\n'
                     '# The socket owns the port across the swap; the stop may use the\n'
                     '# whole graceful shutdown (in-flight long-polls up to 55s) without\n'
                     '# a client-visible error. KillMode=mixed keeps systemd from\n'
                     '# SIGTERMing running command children directly — the executor\n'
                     '# grace (GPTADMIN_SHUTDOWN_GRACE_SECS) finishes them instead.\n'
                     'KillMode=mixed\n'
                     'Environment=GPTADMIN_SHUTDOWN_GRACE_SECS=70\n'
                     'TimeoutStopSec=75\n')
    socket_dropin_path = PRIMARY_SOCKET_DROPIN
    if PRIMARY_DROPIN.parent != Path('/etc/systemd/system/gptadmin-hub.service.d'):
        socket_dropin_path = PRIMARY_DROPIN.parent / PRIMARY_SOCKET_DROPIN.name
    atomic_write(socket_dropin_path, socket_dropin, 0o644)
    socket_path = SOCKET_UNIT_PATH
    if PRIMARY_DROPIN.parent != Path('/etc/systemd/system/gptadmin-hub.service.d'):
        socket_path = PRIMARY_DROPIN.parent.parent / PRIMARY_SOCKET_UNIT
    if socket_path.exists() and socket_path.read_text() != PRIMARY_SOCKET_UNIT_TEXT:
        raise PreflightError('canonical socket template drift')
    atomic_write(socket_path, PRIMARY_SOCKET_UNIT_TEXT, 0o644)
    systemctl(runner, 'daemon-reload')


def node_socket_files(name: str, env: dict) -> dict[Path, str]:
    validate_name(name)
    if name == 'primary':
        raise PreflightError('primary uses its own socket controller')
    unit = socket_unit_name(name)
    socket_path = socket_unit_path(name)
    text = (f'[Unit]\nDescription=Bez Hands Full {name} listener\n\n[Socket]\n'
            f'Service=gptadmin-node@{name}.service\n'
            f'ListenStream={socket_bind(env)}\nBacklog=4096\nNoDelay=true\n\n'
            '[Install]\nWantedBy=sockets.target\n')
    dropin_dir = Path('/etc/systemd/system') / f'gptadmin-node@{name}.service.d'
    dropin = dropin_dir / 'zzzzzz-node-socket.conf'
    dropin_text = (f'[Unit]\nRequires={unit}\nAfter={unit}\n\n'
                   '[Service]\nKillMode=mixed\nTimeoutStopSec=75\nEnvironment=GPTADMIN_SHUTDOWN_GRACE_SECS=70\n')
    return {socket_path: text, dropin: dropin_text}


def install_node_socket_activation(runner, name: str, env: dict) -> None:
    """Prepare the listener without disturbing the current writer."""
    files = node_socket_files(name, env)
    for path, text in files.items():
        if path.is_symlink() or (path.exists() and path.read_text() != text):
            raise PreflightError(f'{path.name} exists with different contents')
    created = []
    try:
        for path, text in files.items():
            if not path.exists():
                path.parent.mkdir(parents=True, exist_ok=True)
                atomic_write(path, text, 0o644)
                created.append(path)
        systemctl(runner, 'daemon-reload')
    except Exception:
        for path in created:
            path.unlink(missing_ok=True)
        systemctl(runner, 'daemon-reload', check=False)
        raise


def remove_node_socket_activation(runner, name: str, env: dict) -> None:
    files = node_socket_files(name, env)
    if any(p.is_symlink() or not p.is_file() or p.read_text() != text for p, text in files.items()):
        raise PreflightError('listener configuration changed; refusing to remove it')
    systemctl(runner, 'stop', socket_unit_name(name), layout_unit_instance(name))
    for path in files:
        path.unlink()
    systemctl(runner, 'daemon-reload')


def layout_unit_instance(name: str) -> str:
    return 'gptadmin-hub.service' if name == 'primary' else f'gptadmin-node@{name}.service'


def read_primary_effective_env() -> dict:
    env = parse_env_file(PRIMARY_BASE_ENV_FILE) if PRIMARY_BASE_ENV_FILE.is_file() else {}
    env.update(parse_env_file(PRIMARY_ENV_FILE))
    return env


def parse_autoupdate_admission(stdout: str):
    """Report only a typed deferral from one systemd-attributed service record."""
    if len(stdout) > 8192:
        return None
    try:
        row = json.loads(stdout)
        if not isinstance(row, dict) or row.get('_SYSTEMD_UNIT') != AUTOUPDATE_SERVICE:
            return None
        invocation = row.get('_SYSTEMD_INVOCATION_ID')
        if not isinstance(invocation, str) or not re.fullmatch(r'[0-9a-f]{32}', invocation):
            return None
        message = row.get('MESSAGE')
        if not isinstance(message, str):
            return None
        event = json.loads(message)
    except ValueError:
        return None
    if not isinstance(event, dict) or event.get('admitted') is not False:
        return None
    reason = event.get('deferred')
    if reason not in ('protected_recovery_hold', 'native_update_busy', 'another_native_updater_active'):
        return None
    result = {'admitted': False, 'deferred': reason}
    voters = event.get('blocking_voters')
    if reason == 'protected_recovery_hold' and isinstance(voters,list) and 1 <= len(voters) <= 8:
        if all(isinstance(v,dict) and set(v)=={'node','manager_hold','legacy_hold'}
                and isinstance(v['node'],str) and re.fullmatch(r'[a-zA-Z0-9._-]{1,64}',v['node'])
                and type(v['manager_hold']) is bool and type(v['legacy_hold']) is bool
                and (v['manager_hold'] or v['legacy_hold']) for v in voters):
            if len({v['node'] for v in voters}) == len(voters):
                result['blocking_voters'] = voters
    return result


def last_autoupdate_admission(runner: Runner):
    # Read just the latest service-origin record from this boot. Never scan
    # backwards for an old success/deferral or treat systemd exit zero as an install.
    try:
        result = runner.run([
            'journalctl', '--boot', '--no-pager', '--lines=1', '--output=json',
            '--output-fields=MESSAGE,_SYSTEMD_UNIT,_SYSTEMD_INVOCATION_ID',
            '_SYSTEMD_UNIT=' + AUTOUPDATE_SERVICE,
        ], timeout=5)
    except (OSError, RuntimeFailure, subprocess.TimeoutExpired):
        return None
    return parse_autoupdate_admission(result.stdout) if result.returncode == 0 else None


def read_protected_update_record(path):
    """Read bounded owner-only status data. Absent is None; invalid is {}."""
    try:
        # The updater state directory is private, but do not follow a hostile
        # symlink or expose the raw durable receipt in status.
        parent = path.parent.lstat()
        if not stat.S_ISDIR(parent.st_mode) or parent.st_uid != os.geteuid() or parent.st_mode & 0o077:
            return {}
        fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
        with os.fdopen(fd, 'rb') as stream:
            st = os.fstat(stream.fileno())
            if not stat.S_ISREG(st.st_mode) or st.st_uid != os.geteuid() or st.st_mode & 0o077 or st.st_size > 65536:
                return {}
            raw = stream.read(65537)
        if len(raw) > 65536:
            return {}
        result = json.loads(raw)
        return result if isinstance(result, dict) else {}
    except FileNotFoundError:
        return None
    except (OSError, ValueError):
        return {}


def retry_status_for_display(record):
    if record is None:
        return None
    if (type(record.get('schema')) is not int or record['schema'] != 1
            or not isinstance(record.get('source'), str) or not re.fullmatch(r'[0-9a-f]{40}', record['source'])
            or record.get('reason') not in ('site_upgrade_plan_refused','busy_drain_cancelled_retry_on_next_timer','verified_deadline_rollback','verified_deadline_no_replacement','failed_update_restored','update_deadline_restored')
            or type(record.get('attempt')) is not int or not 1 <= record['attempt'] <= 2**31-1
            or type(record.get('last_attempt_at')) is not int or record['last_attempt_at'] < 0
            or type(record.get('next_retry_at')) is not int or not 600 <= record['next_retry_at'] - record['last_attempt_at'] <= 86400):
        return {'reason':'retry_state_unverified','retryable':False}
    return {k:record[k] for k in ('source','reason','attempt','last_attempt_at','next_retry_at')}


def protected_hold_status(record):
    if record is None:
        return None
    reason = record.get('reason')
    known = ('manager_update_failed_review_required','manager_cleanup_unverified',
             'manager_in_progress','manager_completed_readback_pending',
             'verified_runtime_but_helper_refresh_failed','site_upgrade_plan_refused')
    return {'protected':True,'reason':reason if reason in known else 'unknown'}


# Every step towards an older release would bring an updater without channel dev.
DEV_CHANNEL_MIN_BUILD = 1276


def autoupdate_config(existing: dict, names: list, live_versions: dict, channel) -> dict:
    """The enrolled updater settings; the current channel stays unless one is named."""
    channel = channel or existing.get('channel')
    return {
        'enabled': True,
        'names': names,
        'minimum_build_version': max(v['build_version'] for v in live_versions.values()),
        'minimum_sources': sorted({v['git_commit'] for v in live_versions.values()}),
        **({'channel': channel} if channel else {}),
    }


def cmd_autoupdate(args, layout: Layout, runner: Runner) -> None:
    """Manage the explicit opt-in to the verified public Full release channel."""
    require_root()
    action = args.action
    if getattr(args, 'channel', None) and action != 'enable':
        raise UsageError('--channel is only used with autoupdate enable')
    if AUTOUPDATE_CONFIG.is_symlink():
        raise PreflightError('automatic update config must not be a symlink')
    try:
        existing = json.loads(AUTOUPDATE_CONFIG.read_text()) if AUTOUPDATE_CONFIG.is_file() else {}
    except (OSError, ValueError):
        raise PreflightError('automatic update config is unreadable') from None
    if action == 'status':
        active = runner.run(['systemctl', 'is-active', AUTOUPDATE_TIMER], timeout=5)
        enabled = runner.run(['systemctl', 'is-enabled', AUTOUPDATE_TIMER], timeout=5)
        print(json.dumps({'enabled': existing.get('enabled') is True,
                          'names': existing.get('names', []),
                          'channel': existing.get('channel', 'stable'),
                          'timer_active': active.returncode == 0,
                          'timer_enabled': enabled.returncode == 0,
                          'last_observed_admission': last_autoupdate_admission(runner),
                          'retry_status': retry_status_for_display(read_protected_update_record(layout.state('autoupdate')/'retry.json')),
                          'protected_hold': protected_hold_status(read_protected_update_record(layout.state('autoupdate')/'hold.json'))}, sort_keys=True))
        return
    if action == 'disable':
        names = existing.get('names', [])
        if not isinstance(names, list) or any(not isinstance(n, str) for n in names):
            raise PreflightError('automatic update config has invalid instance names')
        atomic_write(AUTOUPDATE_CONFIG, json.dumps({'enabled': False, 'names': names}, sort_keys=True) + '\n', 0o600)
        runner.run(['systemctl', 'disable', '--now', AUTOUPDATE_TIMER], timeout=30)
        print(json.dumps({'enabled': False, 'names': names}, sort_keys=True))
        return
    if action == 'run':
        systemctl(runner, 'start', AUTOUPDATE_SERVICE,
                  timeout=AUTOUPDATE_SERVICE_TIMEOUT_SECS + 30)
        return
    if action != 'enable':
        raise UsageError('autoupdate action must be status, enable, disable or run')
    names = active_node_names(runner)
    live_versions = active_node_versions(layout, names)
    if (args.channel or existing.get('channel')) == 'dev' and any(
            entry['build_version'] < DEV_CHANNEL_MIN_BUILD for entry in live_versions.values()):
        raise PreflightError(f'channel dev starts at v{DEV_CHANNEL_MIN_BUILD}: update this Node to it first')
    source_dir = Path(__file__).resolve().parent
    helpers = (
        (AUTOUPDATE_MANAGER, source_dir / 'gptadmin_node_manage.py'),
        (AUTOUPDATE_PROBE, source_dir / 'gptadmin_node_probe.py'),
        (AUTOUPDATE_SCRIPT, source_dir / 'gptadmin_node_autoupdate.py'),
    )
    helper_backups = {}
    helper_contents = {}
    for destination, source in helpers:
        if source.is_symlink() or not source.is_file() or source.stat().st_size > 2 * 1024**2:
            raise PreflightError('Full updater helper source is missing or unsafe')
        if destination.is_symlink() or (destination.exists() and
                (destination.stat().st_uid != 0 or destination.stat().st_mode & 0o022)):
            raise PreflightError('installed Full updater helper is not protected')
        helper_backups[destination] = (
            destination.read_bytes(), destination.stat().st_mode & 0o777
        ) if destination.exists() else None
        helper_contents[destination] = source.read_text(encoding='utf-8')
    AUTOUPDATE_CONFIG.parent.mkdir(parents=True, exist_ok=True)
    AUTOUPDATE_SCRIPT.parent.mkdir(parents=True, exist_ok=True)
    for destination, contents in helper_contents.items():
        atomic_write(destination, contents, 0o644)
    config = autoupdate_config(existing, names, live_versions, args.channel)
    atomic_write(AUTOUPDATE_CONFIG, json.dumps(config, sort_keys=True) + '\n', 0o600)
    try:
        check = subprocess.run(['/usr/bin/python3', str(AUTOUPDATE_SCRIPT), '--check'],
                              stdout=subprocess.PIPE, stderr=subprocess.PIPE, timeout=180, check=False)
    except (OSError, subprocess.TimeoutExpired):
        check = None
    if check is None or check.returncode:
        restore = existing if existing.get('enabled') is True else {'enabled': False, 'names': names}
        atomic_write(AUTOUPDATE_CONFIG, json.dumps(restore, sort_keys=True) + '\n', 0o600)
        for destination, backup in helper_backups.items():
            if backup is None:
                destination.unlink(missing_ok=True)
            else:
                data, mode = backup
                atomic_write(destination, data, mode)
        raise PreflightError('public Full package verification failed; existing timer state was preserved')
    prepare_primary_node(layout, runner)
    service = AUTOUPDATE_SERVICE_TEXT
    for name in names:
        validate_name(name)
        installed = read_installed_env(layout, name)
        config_dir = Path(installed.get('GPTADMIN_CONFIG_DIR') or layout.config(name))
        if (installed.get('GPTADMIN_MESH_MODE', 'ordered') == 'ordered' and config_dir.is_absolute()
                and re.fullmatch(r'/[A-Za-z0-9_./-]+', str(config_dir)) and '..' not in config_dir.parts):
            service += f'ReadWritePaths=-{config_dir}/ordered-mesh\n'
        if name != 'primary':
            directory = layout.unit_path.parent / (layout.unit_instance(name) + '.d')
            directory.mkdir(parents=True, exist_ok=True)
            service += f'ReadWritePaths={directory}\n'
    atomic_write(AUTOUPDATE_SERVICE_PATH, service, 0o644)
    atomic_write(AUTOUPDATE_TIMER_PATH, AUTOUPDATE_TIMER_TEXT, 0o644)
    systemctl(runner, 'daemon-reload')
    systemctl(runner, 'enable', '--now', AUTOUPDATE_TIMER)
    print(json.dumps({'enabled': True, 'names': names, 'timer': AUTOUPDATE_TIMER,
                      'minimum_build_version': config['minimum_build_version']}, sort_keys=True))


def cmd_socket_prepare(args, layout: Layout, runner) -> None:
    """Install the instance socket while leaving the running process untouched."""
    require_root()
    requested_name = getattr(args, 'name', None)
    name = resolve_instance_name(requested_name, layout) if requested_name else 'primary'
    env = read_installed_env(layout, name)
    token = env.get('CTL_TOKEN', '').strip()
    if not token:
        raise PreflightError(f'{name} CTL_TOKEN is required for socket migration')
    origin = origin_from_env(env)
    status, payload = http_json('GET', origin + HANDOFF_ENDPOINT, token=token,
                                timeout=HTTP_CALL_TIMEOUT_SECS)
    if status == 200 and isinstance(payload, dict) and payload.get('socket_inherited') is True:
        capable = True
    elif status == 412 and isinstance(payload, dict):
        capable = 'activated listener' in str(payload.get('detail', ''))
    else:
        capable = False
    if not capable:
        raise PreflightError(f'running {name} binary does not expose socket handoff capability')
    if name == 'primary':
        install_primary_socket_activation(runner)
    else:
        install_node_socket_activation(runner, name, env)
    print(json.dumps({'prepared': True, 'name': name, 'socket': socket_unit_name(name),
                      'started': False, 'origin': origin}, sort_keys=True))


# ---------------------------------------------------------------------------
# CLI
# ---------------------------------------------------------------------------


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(prog='bezhands full', description=__doc__.splitlines()[0])
    sub = parser.add_subparsers(dest='command', metavar='COMMAND', required=True)

    install = sub.add_parser('install', help='install a node from a portable package tarball')
    install.add_argument('--package', required=True, metavar='TAR.GZ')
    install.add_argument('--name', required=True, metavar='NAME')
    install.add_argument('--bind', default=None, metavar='HOST:PORT', help=f'default {DEFAULT_BIND_TEXT}')
    install.add_argument('--public-origin', default=None, metavar='URL')
    install.add_argument('--node-public-url', default=None, metavar='HTTPS-URL',
                         help='public HTTPS URL used by quorum peers; separate from PUBLIC_ORIGIN')
    install.add_argument('--join-url', default=None, metavar='ORIGIN')
    install.add_argument('--join-grant', default=None, metavar='GRANT')
    install.add_argument('--join-grant-stdin', action='store_true',
                         help='read one-time join grant from stdin instead of process arguments')
    install.add_argument('--seed-peers', default=None, metavar='JSON')
    install.add_argument('--admin-password', default=None,
                         help='legacy local ADMIN_PASSWORD env line; omit by default')
    install.add_argument('--yes', action='store_true', help='non-interactive install')
    install.set_defaults(func=cmd_install)

    status = sub.add_parser('status', help='report versions, service, health and membership as JSON')
    status.add_argument('--name', default=None, metavar='NAME')
    status.set_defaults(func=cmd_status)

    access = sub.add_parser('client-access', help='owner-only connection access and conditional undo')
    access.add_argument('action', choices=['show', 'assign', 'undo'])
    access.add_argument('--name', required=True, help='local Full instance')
    access.add_argument('--connection', required=True, help='exact connection identifier, not display name')
    access.add_argument('--profile', help='existing access profile ID')
    access.add_argument('--level', choices=['owner', 'worker', 'readonly', 'custom'])
    access.add_argument('--request-key', help='unique stable operation key, retained for recovery')
    access.add_argument('--operation', help='prior operation ID for undo')
    access.add_argument('--yes', action='store_true', help='confirm this single access change')
    access.set_defaults(func=cmd_client_access)

    instructions = sub.add_parser('instruction-set', help='list sets, inspect or append to a named instruction set')
    instructions.add_argument('action', choices=['show', 'append', 'list'])
    instructions.add_argument('--name', required=True, help='local Full instance')
    instructions.add_argument('--set-id', help='required for show and append; existing non-default instruction set')
    instructions.add_argument('--text', help='text to append')
    instructions.add_argument('--yes', action='store_true', help='confirm append')
    instructions.set_defaults(func=cmd_instruction_set)

    ui_publish = sub.add_parser('ui-publish', help='publish the current package UI atomically; no Hub restart')
    ui_publish.add_argument('--name', default='primary', metavar='NAME')
    ui_publish.set_defaults(func=cmd_ui_publish)

    socket_prepare = sub.add_parser('socket-prepare', help='install canonical socket artifacts without switching traffic')
    socket_prepare.add_argument('--name', default=None, metavar='NAME')
    socket_prepare.set_defaults(func=cmd_socket_prepare)

    update = sub.add_parser('update', help='drain, switch to a new package, verify; auto-rollback on failure')
    update.add_argument('--package', default=None, metavar='TAR.GZ',
                        help='exact portable package tarball; omit to apply the enrolled update channel now')
    update.add_argument('--expected-revision', default=None, metavar='SHA',
                        help='fail closed unless the installed commit still equals this full SHA')
    update.add_argument('--name', default=None, metavar='NAME')
    update.add_argument('--wait-secs', type=float, default=300, metavar='SECS',
                        help='drain ready_to_stop deadline; default 300')
    update.add_argument('--require-drain', action='store_true',
                        help='refuse automatic update if drain/readiness is unsupported')
    update.add_argument('--node-public-url', default=None, metavar='HTTPS-URL',
                        help='change this node public HTTPS URL during the drained update')
    update.add_argument('--legacy-public-origins', default=None, metavar='HTTPS-URLS',
                        help='comma-separated explicit legacy issuer/resource origins; empty clears the list')
    update.add_argument('--ordered-invitation', default=None, metavar='FILE',
                        help='install a signed ordered-roster invitation before restarting this node')
    update.add_argument('--operation-deadline-secs', type=float, default=None,
                        help='catchable update deadline (1..180s), plus 80s rollback reserve')
    update.add_argument('--planned-profile', type=Path, help='owner-private durable ingress profile (opt-in)')
    update.add_argument('--planned-receipt', help='existing completed task to prove unchanged after cutover')
    update.set_defaults(func=cmd_update)

    site_upgrade = sub.add_parser('site-upgrade',
                                  help='one guarded site upgrade: readers first behind a writer drain fence, writer last')
    site_upgrade.add_argument('--package', required=True, metavar='TAR.GZ')
    site_upgrade.add_argument('--target-revision', required=True, metavar='SHA40')
    site_upgrade.add_argument('--wait-secs', type=float, default=300, metavar='SECS',
                              help='drain ready_to_stop deadline for each update; default 300')
    site_upgrade.add_argument('--writer-fence-secs', type=float, default=75, metavar='SECS',
                              help='writer fence ready_to_stop deadline; default 75 (55s queue long poll)')
    site_upgrade.add_argument('--recovery-secs', type=float, default=75, metavar='SECS',
                              help='reader reconnect deadline after its update; default 75')
    site_upgrade.add_argument('--operation-deadline-secs', type=float, default=None,
                              help='catchable update deadline (1..180s), plus 80s rollback reserve')
    site_upgrade.add_argument('--dry-run', action='store_true',
                              help='print the plan as JSON and exit without side effects')
    site_upgrade.set_defaults(func=cmd_site_upgrade)

    shellmcp = sub.add_parser('shellmcp', help='manage the standalone Go ShellMCP component')
    shellmcp_sub = shellmcp.add_subparsers(dest='shellmcp_action', metavar='ACTION', required=True)
    shellmcp_status = shellmcp_sub.add_parser('status', help='read active ShellMCP service and version')
    shellmcp_status.set_defaults(func=cmd_shellmcp_status)
    shellmcp_update = shellmcp_sub.add_parser('update', help='install a verified ShellMCP binary and rollback on failed readback')
    shellmcp_update.add_argument('--package', required=True, metavar='TAR.GZ')
    shellmcp_update.set_defaults(func=cmd_shellmcp_update)
    shellmcp_rollback = shellmcp_sub.add_parser('rollback', help='switch to a previous verified ShellMCP version')
    shellmcp_rollback.add_argument('--to', default=None, metavar='VERSION-DIR')
    shellmcp_rollback.set_defaults(func=cmd_shellmcp_rollback)

    proxy_route = sub.add_parser('proxy-route', help='install or inspect the fixed VUSA tunnel unit')
    proxy_sub = proxy_route.add_subparsers(dest='proxy_route_action', metavar='ACTION', required=True)
    proxy_status = proxy_sub.add_parser('status', help='read fixed proxy unit installation/activation state')
    proxy_status.set_defaults(func=cmd_proxy_route_status)
    proxy_install = proxy_sub.add_parser('install', help='install the fixed unit from a verified Full package; never starts it')
    proxy_install.add_argument('--package', required=True, metavar='TAR.GZ')
    proxy_install.set_defaults(func=cmd_proxy_route_install)

    rollback = sub.add_parser('rollback', help='switch to the previous (or named) version and restart')
    rollback.add_argument('--name', default=None, metavar='NAME')
    rollback.add_argument('--to', default=None, metavar='VERSION-DIR')
    rollback.add_argument('--expected-revision', default=None, metavar='SHA',
                          help='exact current installed Git SHA; required for planned rollback')
    rollback.add_argument('--planned-profile', type=Path, help='owner-private durable ingress profile (opt-in)')
    rollback.add_argument('--planned-receipt', help='existing completed task to prove unchanged after cutover')
    rollback.set_defaults(func=cmd_rollback)

    uninstall = sub.add_parser('uninstall', help='stop and remove code; keep state/config unless purged')
    uninstall.add_argument('--name', required=True, metavar='NAME')
    uninstall.add_argument('--purge', action='store_true',
                           help='also delete state and config (requires --purge-and-delete-data)')
    uninstall.add_argument('--purge-and-delete-data', action='store_true',
                           help='typed confirmation for --purge')
    uninstall.set_defaults(func=cmd_uninstall)

    grant = sub.add_parser('grant', help='owner operations against the writer node')
    grant_sub = grant.add_subparsers(dest='grant_command', metavar='ACTION', required=True)
    issue = grant_sub.add_parser('issue', help='issue a single-use join grant for a new node')
    issue.add_argument('--name', required=True, metavar='NEW-NODE-NAME')
    issue.add_argument('--ttl-mins', type=int, default=30, metavar='MINUTES')
    issue.add_argument('--frp-relay-ipv4', metavar='ADDRESS',
                       help='approve this new relay IPv4 address for DNS publication at first join')
    issue.add_argument('--frp-spaceweb-pool', nargs=2, metavar=('ZONE', 'FQDN'),
                       help='set the cluster DNS pool with the first approved relay; subsequent grants inherit it')
    issue.add_argument('--writer-url', default=None, metavar='ORIGIN',
                       help='writer origin; default $GPTADMIN_WRITER_URL')
    issue.add_argument('--admin-token-env', default='GPTADMIN_ADMIN_BEARER', metavar='ENV',
                       help='environment variable holding the writer owner bearer; default GPTADMIN_ADMIN_BEARER')
    issue.set_defaults(func=cmd_grant_issue)

    join = sub.add_parser('join', help='join a node to a mesh writer with a one-time grant')
    join.add_argument('--name', required=True, metavar='NAME')
    join.add_argument('--url', required=True, metavar='ORIGIN')
    join.add_argument('--grant', default=None, metavar='GRANT')
    join.add_argument('--stage-user', action='store_true',
                      help='consume an owner grant and stage a user Full identity without activating its service')
    join.add_argument('--join-grant-stdin', action='store_true',
                      help='read the one-time join grant from stdin instead of argv')
    join.add_argument('--identity-file', default=None, metavar='PATH',
                      help='write the joined identity here instead of the installed-node state path')
    join.add_argument('--bind-port', type=int, default=None, metavar='PORT',
                      help=f'advertised local node port; default {DEFAULT_BIND[1]}')
    join.add_argument('--endpoint', action='append', metavar='URL',
                      help='advertised endpoint; repeatable, default auto LAN detection')
    join.add_argument('--connect-to', default=None, metavar='IP',
                      help='connect directly to this LAN IP while preserving endpoint TLS verification')
    join.set_defaults(func=cmd_join)

    autoupdate = sub.add_parser('autoupdate', help='opt in to verified public Full releases')
    autoupdate.add_argument('action', choices=('status', 'enable', 'disable', 'run'), nargs='?', default='status')
    autoupdate.add_argument('--channel', choices=('stable', 'fleet', 'dev'),
                            help='channel to enable; omit to keep the current one')
    autoupdate.set_defaults(func=cmd_autoupdate)
    for command in (install, join, update):
        command.add_argument('--ordered-domain-pubkey', metavar='HEX',
                             help='independently trusted ordered domain public key (64 lowercase hex digits)')
    return parser


def main(argv: list[str] | None = None) -> None:
    if sys.platform == 'darwin':
        manager = Path(__file__).with_name('gptadmin_node_macos_manage.py')
        if not manager.is_file():
            fail('macOS Full manager is missing from the complete package.', EX_PREFLIGHT)
        os.execv(sys.executable, [sys.executable, str(manager), *(argv if argv is not None else sys.argv[1:])])
    parser = build_parser()
    args = parser.parse_args(argv)
    layout = Layout()
    runner = Runner()
    try:
        args.func(args, layout, runner)
    except UsageError as error:
        fail(f'{error}', EX_USAGE)
    except PlannedReaderIncompatibility as error:
        print(json.dumps(error.diagnostic(), sort_keys=True), file=sys.stderr)
        raise SystemExit(EX_PREFLIGHT)
    except PreflightError as error:
        fail(f'preflight failed: {error}', EX_PREFLIGHT)
    except RuntimeFailure as error:
        fail(f'{error}', EX_RUNTIME)
    except (OSError, urllib.error.URLError) as error:
        fail(f'runtime failure: {type(error).__name__}: {error}', EX_RUNTIME)
    except KeyboardInterrupt:
        fail('interrupted', 130)


if __name__ == '__main__':
    main()
