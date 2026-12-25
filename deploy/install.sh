#!/usr/bin/env bash
set -euo pipefail
# Validate explicit requests before reading the layout or replacing the CLI.
case "${GPTADMIN_INSTALL_ACTION:-}" in
  ""|update|setup|reinstall) ;;
  *) echo "ERROR: unknown GPTADMIN_INSTALL_ACTION (use update, setup or reinstall)" >&2; exit 2 ;;
esac

# GitHub is the canonical bootstrap and binary source.
_default_releases_url=https://github.com/megamen32/gptadmin_opensource/releases/latest/download
RELEASES_URL=${RELEASES_URL:-$_default_releases_url}
_custom_cli=${CLI_URL:-}
CLI_URL=${CLI_URL:-https://raw.githubusercontent.com/megamen32/gptadmin_opensource/main/cli.py}

case "${GPTADMIN_INSTALL_ROLE:-}" in
  full) export GPTADMIN_INSTALL_ROLE=node ;;
  client) export GPTADMIN_INSTALL_ROLE=executor ;;
  ""|node|executor) ;;
  *) echo "ERROR: GPTADMIN_INSTALL_ROLE must be full or client" >&2; exit 2 ;;
esac

_os="$(uname -s | tr '[:upper:]' '[:lower:]')"
case "$_os" in
  darwin) GPTADMIN_PLATFORM=macos ;;
  linux) GPTADMIN_PLATFORM=ubuntu ;;
  *) GPTADMIN_PLATFORM="$_os" ;;
esac
_arch="$(uname -m)"
case "$_arch" in
  arm64|aarch64) GPTADMIN_ARCH=arm64 ;;
  x86_64|amd64) GPTADMIN_ARCH=x64 ;;
  *) GPTADMIN_ARCH="$_arch" ;;
esac

err(){ echo "ERROR: $*" >&2; exit 1; }
have(){ command -v "$1" >/dev/null 2>&1; }
# A device node may exist while nothing sits behind it (docker, cloud-init, agent shells).
tty_usable(){ [ -t 0 ] || { : </dev/tty; } 2>/dev/null; }

download_file(){
  local url="$1" dest="$2"
  if [ "${GPTADMIN_DOWNLOAD_QUIET:-}" = "1" ]; then
    curl -fsSL "$url" -o "$dest"
  else
    echo "  URL: $url"
    curl -fL "$url" -o "$dest" || return $?
    if [ -f "$dest" ]; then
      python3 - "$dest" <<'PY_SIZE'
import pathlib, sys
p = pathlib.Path(sys.argv[1])
print(f"  Готово: {p.stat().st_size / (1024 * 1024):.1f} MiB -> {p}")
PY_SIZE
    fi
  fi
}

if [ "$(id -u)" -eq 0 ] && [ "${GPTADMIN_INSTALL_MODE:-system}" != "user" ]; then
  INSTALL_MODE="system"
  INSTALL_DIR="${GPTADMIN_HOME:-/opt/gptadmin}"
  CLI_PATH="${GPTADMIN_CLI_PATH:-/usr/local/bin/bezhands}"
else
  INSTALL_MODE="user"
  export GPTADMIN_INSTALL_MODE=user
  if [ "$(id -u)" -eq 0 ] && [ -n "${SUDO_USER:-}" ] && [ "${SUDO_USER}" != "root" ]; then
    if command -v getent >/dev/null 2>&1; then
      USER_HOME="$(getent passwd "$SUDO_USER" | cut -d: -f6)"
    else
      USER_HOME="$(eval echo ~"$SUDO_USER")"
    fi
  else
    USER_HOME="$HOME"
  fi
  INSTALL_DIR="${GPTADMIN_HOME:-$USER_HOME/.local/share/gptadmin}"
  CLI_PATH="${GPTADMIN_CLI_PATH:-$USER_HOME/.local/bin/bezhands}"
fi

CONFIG_DIR="${GPTADMIN_CONFIG_DIR:-}"
if [ -z "$CONFIG_DIR" ]; then
  if [ "$INSTALL_MODE" = "system" ]; then
    CONFIG_DIR="/etc/gptadmin"
  else
    CONFIG_DIR="$USER_HOME/.config/gptadmin"
  fi
fi
ENV_FILE="$CONFIG_DIR/gptadmin.env"
EXISTING_INSTALL=0
if [ -f "$ENV_FILE" ] || [ -x "$INSTALL_DIR/bin/gptadmin-node" ] || [ -x "$INSTALL_DIR/bin/gptadmin_hub" ] || [ -x "$INSTALL_DIR/bin/shellmcp" ]; then
  EXISTING_INSTALL=1
fi

have curl || err "curl required"
have python3 || err "python3 required"

# The moving GitHub Latest may be a historical Node-only release. Keep both
# bootstrap layouts on the same numeric Full selector before reading a matrix.
# $1: build of the managed Full on this host. It moves to the next published
# release, not to the newest one: a release accepts only its predecessor.
resolve_default_full_release() {
  local _repo _version _newest
  _repo=https://github.com/megamen32/gptadmin_opensource
  _version=$(python3 - "$_repo" "$TMP_DIR" "${1:-0}" <<'PY'
import itertools, json, pathlib, re, subprocess, sys, xml.etree.ElementTree as ET
repo, tmp, installed = sys.argv[1], sys.argv[2], int(sys.argv[3])
base = repo + '/releases'
bundles = {f'bezhands-{os}-{arch}-{edition}.{ext}'
           for os, ext in [('windows','zip'), ('macos','tar.gz'), ('ubuntu','tar.gz'), ('android','tar.gz')]
           for arch in ('x64','arm64') for edition in ('client','full')}
nodes = {f'bezhands-full-{os}-{arch}.tar.gz' for os in ('linux','darwin') for arch in ('amd64','arm64')}
required = bundles | nodes | {n + '.sha256' for n in nodes} | {
    'bezhands-checksums.txt', 'bezhands-release-matrix.json', 'bezhands-desktop-installers.json',
    'bezhands-setup.exe', 'bezhands-setup.exe.sha256', 'bezhands-setup.exe.build.json'}

def read(url, limit=8*1024*1024):
    path = pathlib.Path(tmp, 'metadata')
    subprocess.run(['curl', '-fsSL', '--max-time', '45', url, '-o', str(path)], check=True)
    if path.stat().st_size > limit: sys.exit('Release metadata exceeds installer limit')
    return path.read_bytes()

def stable(tag, title):
    return re.fullmatch(r'v[1-9][0-9]*', tag) and title == 'Bez Hands ' + tag

def next_version(versions):
    """The release after the installed one; the newest one when there is no such."""
    newer = [v for v in versions if v > installed]
    return min(newer) if installed and newer else max(versions, default=None)

def api_versions():
    for page in itertools.count(1):
        releases = json.loads(read(f'https://api.github.com/repos/megamen32/gptadmin_opensource/releases?per_page=100&page={page}'))
        if not isinstance(releases, list) or len(releases) > 100: sys.exit('Invalid release list')
        for release in releases:
            tag = release.get('tag_name', '')
            if release.get('draft') is not False or release.get('prerelease') is not False or not stable(tag, release.get('name')):
                continue
            names = {a['name'] for a in release['assets'] if a.get('state') == 'uploaded' and a.get('size', 0) > 0}
            if required <= names: yield int(tag[1:])
        if len(releases) < 100: return

def feed_versions():
    data = read(base + '.atom', 1024*1024)
    if b'<!doctype' in data.lower() or b'<!entity' in data.lower(): sys.exit('Invalid release feed')
    ns = '{http://www.w3.org/2005/Atom}'
    root = ET.fromstring(data)
    if root.tag != ns + 'feed': sys.exit('Invalid release feed')
    tags = set()
    for entry in root.findall(ns + 'entry'):
        match = re.fullmatch(r'tag:github[.]com,[0-9]+:Repository/[0-9]+/(v[1-9][0-9]*)', entry.findtext(ns + 'id', ''))
        if match and stable(match[1], entry.findtext(ns + 'title')): tags.add(match[1])
    order = sorted((int(tag[1:]) for tag in tags), reverse=True)
    if installed: order = sorted(v for v in order if v > installed) + [v for v in order if v <= installed]
    for tag in (f'v{v}' for v in order):
        html = read(base + '/tag/' + tag).decode()
        if '/releases/expanded_assets/' + tag + '"' not in html or re.search(r'>\s*Pre-?release\s*<', html, re.I): continue
        assets = read(base + '/expanded_assets/' + tag).decode()
        if all('/releases/download/' + tag + '/' + name + '"' in assets for name in required):
            yield int(tag[1:])
            return

try:
    published = set(api_versions())
    version, newest = next_version(published), max(published, default=0)
except subprocess.CalledProcessError:
    version, newest = next(feed_versions(), None), 0
if version is None: sys.exit('No published full release was found')
data = read(f'{base}/download/v{version}/bezhands-release-matrix.json', 4*1024*1024)
matrix = json.loads(data)
if (matrix.get('schema') != 'gptadmin.release-matrix/v2' or type(matrix.get('build_version')) is not int
        or matrix['build_version'] != version or not re.fullmatch('[0-9a-f]{40}', matrix.get('git_commit', ''))):
    sys.exit('Release matrix does not match the selected Full release version')
for key, names in [('artifacts', bundles), ('node_artifacts', nodes)]:
    entries = matrix.get(key, [])
    if (len(entries) != len(names) or {e['file'] for e in entries} != names
            or any(not re.fullmatch('[0-9a-f]{64}', e.get('sha256', '')) for e in entries)):
        sys.exit('Invalid full release matrix: ' + key)
pathlib.Path(tmp, 'matrix.json').write_bytes(data)
print(version, newest)
PY
  )
  _newest=${_version#* }
  _version=${_version%% *}
  if [ -n "${1:-}" ] && [ "$_newest" -gt "$_version" ]; then
    echo "Ставлю v$_version: версии обновляются по одной. Затем повторите команду, последняя версия v$_newest."
  fi
  RELEASES_URL="$_repo/releases/download/v$_version"
  _resolved_full_version="$_version"
}

# A managed unified Node host (versioned slots under /opt/gptadmin-node) has no
# split-copy markers: never install a second, split copy here — route to the
# supported guarded upgrade instead.
if [ ! -f "$ENV_FILE" ] && [ -x "${GPTADMIN_NODE_BIN:-/opt/gptadmin-node/current/bin/gptadmin-node}" ]; then
  if [ -e "$CONFIG_DIR" ] || [ -e "$INSTALL_DIR" ] || [ -e "$CLI_PATH" ]; then
    err "mixed layout: split Bez Hands and a managed Full on one host; coordinated upgrade required"
  fi
  [ "$(id -u)" -eq 0 ] || err "managed Full upgrade requires root"
  TMP_DIR="$(mktemp -d)"
  trap 'if [ -z "${_keep_tmp:-}" ]; then rm -rf "$TMP_DIR"; fi' EXIT
  _node_machine="$(uname -m)"
  case "$_node_machine" in
    x86_64) _node_arch=amd64 ;;
    aarch64|arm64) _node_arch=arm64 ;;
    *) _node_arch="$_node_machine" ;;
  esac
  _resolved_full_version=''
  if [ "$RELEASES_URL" = "$_default_releases_url" ]; then
    _node_bin="${GPTADMIN_NODE_BIN:-/opt/gptadmin-node/current/bin/gptadmin-node}"
    _installed_build="$(python3 - "${_node_bin%/bin/*}/manifest.json" <<'PY'
import json, sys
try:
    build = json.load(open(sys.argv[1], encoding='utf-8')).get('build_version')
except (OSError, ValueError, AttributeError):
    build = None
if type(build) is int and build > 0: print(build)
PY
)"
    resolve_default_full_release "$_installed_build"
  else
    download_file "$RELEASES_URL/bezhands-release-matrix.json" "$TMP_DIR/matrix.json" || err "download failed: $RELEASES_URL/bezhands-release-matrix.json"
  fi
  _node_pkg_select="$(python3 - "$TMP_DIR/matrix.json" "$_node_arch" "$_resolved_full_version" <<'PY'
import json, pathlib, sys
matrix = json.loads(pathlib.Path(sys.argv[1]).read_bytes())
arch, resolved_version = sys.argv[2:]
if resolved_version and (matrix.get('schema') != 'gptadmin.release-matrix/v2'
                         or type(matrix.get('build_version')) is not int
                         or matrix['build_version'] != int(resolved_version)):
    sys.exit('release matrix does not match the selected Full release version')
artifacts = matrix.get('node_artifacts')
if not isinstance(artifacts, list):
    sys.exit('release matrix has no node_artifacts list')
entries = [item for item in artifacts
           if isinstance(item, dict) and item.get('platform') == 'linux' and item.get('arch') == arch
           and isinstance(item.get('file'), str) and item.get('file')]
if not entries:
    sys.exit(f'release lists no node package for linux/{arch}')
name, digest = entries[0]['file'], entries[0].get('sha256')
if not isinstance(digest, str) or len(digest) != 64:
    sys.exit(f'release matrix sha256 for {name} is missing')
print(name + ' ' + digest.lower())
PY
)" || err "release matrix lists no usable node_artifacts entry (need file + sha256 for linux/$_node_arch)"
  _node_pkg_name=${_node_pkg_select%% *}
  _matrix_sum=${_node_pkg_select#* }
  PKG=${GPTADMIN_NODE_PACKAGE_URL:-$RELEASES_URL/$_node_pkg_name}
  _node_pkg_file="$TMP_DIR/${PKG##*/}"
  download_file "$PKG" "$_node_pkg_file" || err "download failed: $PKG"
  download_file "$PKG.sha256" "$_node_pkg_file.sha256" || err "download failed: $PKG.sha256"
  _expected_sum=""
  read -r _expected_sum _rest < "$_node_pkg_file.sha256" || true
  _actual_sum="$(sha256sum "$_node_pkg_file")"
  _actual_sum=${_actual_sum%% *}
  [ "$_matrix_sum" = "$_expected_sum" ] || err "sha256 mismatch: release matrix sha256 for $_node_pkg_name differs from its sidecar (matrix $_matrix_sum, sidecar $_expected_sum)"
  [ "$_matrix_sum" = "$_actual_sum" ] || err "sha256 mismatch for $PKG (matrix $_matrix_sum, got $_actual_sum)"
  [ "$_expected_sum" = "$_actual_sum" ] || err "sha256 mismatch for $PKG (expected $_expected_sum, got $_actual_sum)"
  tar -tzf "$_node_pkg_file" > "$TMP_DIR/node-members.txt"
  python3 - "$TMP_DIR/node-members.txt" <<'PY'
import sys
for name in open(sys.argv[1], encoding='utf-8', errors='replace').read().splitlines():
    if name.startswith('/') or '..' in name.split('/'):
        sys.exit(f'unsafe member path in Full package: {name}')
PY
  mkdir -p "$TMP_DIR/node"
  tar -xzf "$_node_pkg_file" -C "$TMP_DIR/node" manifest.json scripts/gptadmin_node_manage.py scripts/gptadmin_node_probe.py scripts/gptadmin_node_autoupdate.py scripts/gptadmin_dns_sweb.py cli.py
  COMMIT="$(python3 - "$TMP_DIR/node/manifest.json" "$TMP_DIR/matrix.json" <<'PY'
import json, pathlib, re, sys
def read_commit(path):
    value = json.loads(pathlib.Path(path).read_bytes()).get('git_commit', '')
    if not isinstance(value, str) or not re.fullmatch(r'[0-9a-f]{40}', value):
        sys.exit(f'invalid git_commit in {path}')
    return value
manifest_commit = read_commit(sys.argv[1])
matrix_commit = read_commit(sys.argv[2])
if manifest_commit != matrix_commit:
    sys.exit(f'manifest git_commit {manifest_commit} does not match release matrix git_commit {matrix_commit}')
print(manifest_commit)
PY
)"
  _keep_tmp=1
  exec python3 -u "$TMP_DIR/node/scripts/gptadmin_node_manage.py" site-upgrade --package "$_node_pkg_file" --target-revision "$COMMIT" "$@"
fi

# When installed via: curl -fsSL .../install.sh | sudo bash
# preserve the original invoking user's UID for ShellMCP's default non-root exec mode.
if [ -n "${SUDO_UID:-}" ] && [ "${SUDO_UID:-0}" != "0" ]; then
  export SHELLMCP_DEFAULT_UID="${SHELLMCP_DEFAULT_UID:-$SUDO_UID}"
fi

if [ -n "${SUDO_USER:-}" ] && [ "${SUDO_USER}" != "root" ]; then
  export SHELLMCP_DEFAULT_USER="${SHELLMCP_DEFAULT_USER:-$SUDO_USER}"
  if command -v getent >/dev/null 2>&1; then
    _home="$(getent passwd "$SUDO_USER" | cut -d: -f6)"
  else
    _home="$(eval echo ~"$SUDO_USER")"
  fi
  export SHELLMCP_DEFAULT_HOME="${SHELLMCP_DEFAULT_HOME:-$_home}"
fi

mkdir -p "$INSTALL_DIR" "$(dirname "$CLI_PATH")"
TMP_DIR="$(mktemp -d)"
_cli_tmp=""
trap 'rm -rf "$TMP_DIR"; if [ -n "$_cli_tmp" ]; then rm -f "$_cli_tmp"; fi' EXIT

resolve_packages() {
if [ "$RELEASES_URL" = "$_default_releases_url" ] && { [ -z "${PKG_ALL_URL:-}" ] || [ -z "${PKG_SHELLMCP_URL:-}" ]; }; then
  resolve_default_full_release
  if [ -z "${PKG_ALL_URL:-}" ]; then
    [ -n "$_custom_cli" ] || CLI_URL=''
    export PKG_BASE_URL="$RELEASES_URL"
  fi
  python3 - "$TMP_DIR/matrix.json" "$_resolved_full_version" "${PKG_ALL_URL:+custom}" "${PKG_SHELLMCP_URL:+custom}" "bezhands-${GPTADMIN_PLATFORM}-${GPTADMIN_ARCH}" <<'PY'
import json, pathlib, sys
data = pathlib.Path(sys.argv[1]).read_bytes()
if len(data) > 4 * 1024 * 1024: sys.exit('Release matrix exceeds installer limit')
matrix = json.loads(data)
assets = {item['file'] for item in matrix['artifacts']}
required = {sys.argv[5] + '-' + edition + '.tar.gz' for edition, custom in (('full', sys.argv[3]), ('client', sys.argv[4])) if not custom}
if matrix.get('schema') != 'gptadmin.release-matrix/v2' or matrix.get('build_version') != int(sys.argv[2]) or not required <= assets:
    sys.exit('Release matrix does not contain the requested packages')
PY
fi
PKG_ALL_URL=${PKG_ALL_URL:-$RELEASES_URL/bezhands-${GPTADMIN_PLATFORM}-${GPTADMIN_ARCH}-full.tar.gz}
PKG_HUB_URL=${PKG_HUB_URL:-$PKG_ALL_URL}
PKG_SHELLMCP_URL=${PKG_SHELLMCP_URL:-$RELEASES_URL/bezhands-${GPTADMIN_PLATFORM}-${GPTADMIN_ARCH}-client.tar.gz}
}

if ! { { [ "${GPTADMIN_INSTALL_ROLE:-}" = executor ] && [ -n "${PKG_SHELLMCP_URL:-}" ]; } || { [ "${GPTADMIN_INSTALL_ROLE:-}" = node ] && [ -n "${PKG_HUB_URL:-}" ]; }; } || { [ -n "${PKG_ALL_URL:-}" ] && ! { [ "${GPTADMIN_INSTALL_ROLE:-}" = node ] && [ -n "${PKG_HUB_URL:-}" ]; }; } || [ "$RELEASES_URL" != "$_default_releases_url" ]; then
  resolve_packages
fi

# 1) CLI
if [ -n "$CLI_URL" ] && download_file "$CLI_URL" "$TMP_DIR/gptadmin.py"; then
  echo "[1/2] Downloaded Python CLI"
else
  echo "[1/2] Loading CLI from verified package"
  [ -n "${PKG_ALL_URL:-}" ] || resolve_packages
  download_file "$PKG_ALL_URL" "$TMP_DIR/pkg.tar.gz"
  _bootstrap_matrix="${PKG_ALL_URL%/*}/bezhands-release-matrix.json"
  if [ -n "${_resolved_full_version:-}" ] && [ "${PKG_ALL_URL%/*}" = "$RELEASES_URL" ]; then
    cp "$TMP_DIR/matrix.json" "$TMP_DIR/bootstrap-matrix.json"
  elif [ -n "${GPTADMIN_RELEASE_MATRIX_URL:-}" ]; then
    download_file "$GPTADMIN_RELEASE_MATRIX_URL" "$TMP_DIR/bootstrap-matrix.json"
    _matrix_status=0
    python3 - "$TMP_DIR/bootstrap-matrix.json" "$PKG_ALL_URL" <<'PY' || _matrix_status=$?
import json, pathlib, sys, urllib.parse
matrix = json.loads(pathlib.Path(sys.argv[1]).read_bytes())
if matrix.get('schema') != 'gptadmin.release-matrix/v2' or not isinstance(matrix.get('artifacts'), list) or not all(isinstance(x, dict) for x in matrix['artifacts']): sys.exit(2)
name = pathlib.PurePosixPath(urllib.parse.urlsplit(sys.argv[2]).path).name
sys.exit(0 if any(x.get('file') == name for x in matrix.get('artifacts', [])) else 1)
PY
    [ "$_matrix_status" -ne 2 ] || err "Invalid bootstrap release digest manifest"
    if [ "$_matrix_status" -ne 0 ]; then
      download_file "$_bootstrap_matrix" "$TMP_DIR/bootstrap-matrix.json"
    fi
  else
    download_file "$_bootstrap_matrix" "$TMP_DIR/bootstrap-matrix.json"
  fi
  python3 - "$TMP_DIR/bootstrap-matrix.json" "$PKG_ALL_URL" "$TMP_DIR/pkg.tar.gz" <<'PY'
import hashlib, json, pathlib, re, sys, urllib.parse
matrix = json.loads(pathlib.Path(sys.argv[1]).read_bytes())
name = pathlib.PurePosixPath(urllib.parse.urlsplit(sys.argv[2]).path).name
items = [x for x in matrix.get('artifacts', []) if x.get('file') == name]
if matrix.get('schema') != 'gptadmin.release-matrix/v2' or len(items) != 1:
    sys.exit('Invalid bootstrap release digest manifest')
item, path = items[0], pathlib.Path(sys.argv[3])
digest = item.get('sha256', '')
if not isinstance(digest, str) or not re.fullmatch('[0-9a-f]{64}', digest) or type(item.get('size')) is not int or item['size'] != path.stat().st_size:
    sys.exit('Invalid bootstrap archive digest or size')
with path.open('rb') as source:
    actual = hashlib.file_digest(source, 'sha256').hexdigest() if hasattr(hashlib, 'file_digest') else None
    if actual is None:
        h = hashlib.sha256()
        for block in iter(lambda: source.read(1024 * 1024), b''): h.update(block)
        actual = h.hexdigest()
if actual != digest: sys.exit('Bootstrap archive digest mismatch')
PY
  python3 - "$TMP_DIR/pkg.tar.gz" "$TMP_DIR/gptadmin.py" <<'PY'
import pathlib, sys, tarfile
with tarfile.open(sys.argv[1], 'r:gz') as archive:
    for member in archive:
        if member.name in ('./cli/gptadmin.py', 'cli/gptadmin.py') and member.isfile():
            pathlib.Path(sys.argv[2]).write_bytes(archive.extractfile(member).read())
            break
    else: sys.exit('cli/gptadmin.py not found in package')
PY
  if [ -z "$CLI_URL" ]; then
    _verified_package_url="$PKG_ALL_URL"
    _cached="$TMP_DIR/${PKG_ALL_URL##*/}"
    mv "$TMP_DIR/pkg.tar.gz" "$_cached"
    mv "$TMP_DIR/matrix.json" "$TMP_DIR/bezhands-release-matrix.json"
    if [ "$PKG_HUB_URL" = "$PKG_ALL_URL" ]; then PKG_HUB_URL="$_cached"; fi
    export PKG_ALL_URL="$_cached"
  fi
fi
[ -n "${PKG_ALL_URL:-}" ] || PKG_ALL_URL="$RELEASES_URL/bezhands-${GPTADMIN_PLATFORM}-${GPTADMIN_ARCH}-full.tar.gz"
PKG_HUB_URL=${PKG_HUB_URL:-$PKG_ALL_URL}
PKG_SHELLMCP_URL=${PKG_SHELLMCP_URL:-$RELEASES_URL/bezhands-${GPTADMIN_PLATFORM}-${GPTADMIN_ARCH}-client.tar.gz}
# Rename over an existing symlink, never overwrite its version-slot target.
_cli_tmp="$(mktemp "${CLI_PATH}.new.XXXXXX")"
install -m 0755 "$TMP_DIR/gptadmin.py" "$_cli_tmp"
python3 -c 'import os, sys; os.replace(sys.argv[1], sys.argv[2])' "$_cli_tmp" "$CLI_PATH"
_cli_tmp=""
export GPTADMIN_HOME="$INSTALL_DIR"

# 2) Existing install -> update by default. Fresh install -> interactive setup.
ACTION="${GPTADMIN_INSTALL_ACTION:-}"
if [ -z "$ACTION" ] && [ "$EXISTING_INSTALL" = "1" ]; then
  ACTION="update"
  if tty_usable && [ -z "${GPTADMIN_INSTALL_SILENT:-}" ] && { [ "${GPTADMIN_INSTALL_ROLE:-}" != executor ] || [ -z "${GPTADMIN_SETUP_HUB_URL:-}" ]; }; then
    echo
    echo "Найдена существующая установка Bez Hands: $ENV_FILE"
    echo "  1) Обновить существующую установку in-place (по умолчанию)"
    echo "  2) Запустить полный setup заново"
    printf "Ваш выбор [1]: " > /dev/tty
    read -r _choice < /dev/tty || _choice=""
    case "${_choice:-1}" in
      2|setup|Setup|SETUP) ACTION="setup" ;;
      *) ACTION="update" ;;
    esac
  fi
fi
if [ -z "$ACTION" ]; then
  ACTION="setup"
fi

if [ "$ACTION" = "update" ] || [ "$ACTION" = "reinstall" ]; then
  _update_args=(update --$INSTALL_MODE --pkg-all "$PKG_ALL_URL" --pkg-hub "$PKG_HUB_URL" --pkg-shellmcp "$PKG_SHELLMCP_URL")
  if [ "$ACTION" = "reinstall" ]; then _update_args+=(--force); fi
  "$CLI_PATH" "${_update_args[@]}" || err "$ACTION failed"
elif [ "$ACTION" = "setup" ]; then
  if ! tty_usable && [ -z "${GPTADMIN_INSTALL_SILENT:-}" ]; then
    echo "Терминала нет — ставлю без вопросов (как GPTADMIN_INSTALL_SILENT=1)."
  fi
  if [ "${GPTADMIN_INSTALL_SILENT:-0}" = "1" ] || [ "${GPTADMIN_INSTALL_SILENT:-}" = "true" ] || { [ "${GPTADMIN_INSTALL_ROLE:-}" = executor ] && [ -n "${GPTADMIN_SETUP_HUB_URL:-}" ]; } || ! tty_usable; then
    _setup_tunnel="${GPTADMIN_SETUP_TUNNEL:-frp}"
    _setup_args=(setup --$INSTALL_MODE --silent --tunnel "$_setup_tunnel" --pkg-all "$PKG_ALL_URL" --pkg-hub "$PKG_HUB_URL" --pkg-shellmcp "$PKG_SHELLMCP_URL")
    if [ -n "${GPTADMIN_INSTALL_ROLE:-}" ]; then
      _setup_args+=(--role "$GPTADMIN_INSTALL_ROLE")
    fi
    if [ -n "${GPTADMIN_SETUP_HUB_URL:-}" ]; then
      _setup_args+=(--hub-url "$GPTADMIN_SETUP_HUB_URL")
    fi
    case "${GPTADMIN_SETUP_GREPMESH:-1}" in
      0|false|FALSE|no|NO|off|OFF) _setup_args+=(--no-grepmesh) ;;
    esac
    "$CLI_PATH" "${_setup_args[@]}" || err "setup failed"
  elif [ -t 0 ]; then
    "$CLI_PATH" setup --$INSTALL_MODE --pkg-all "$PKG_ALL_URL" --pkg-hub "$PKG_HUB_URL" --pkg-shellmcp "$PKG_SHELLMCP_URL" || err "setup failed"
  else
    "$CLI_PATH" setup --$INSTALL_MODE --pkg-all "$PKG_ALL_URL" --pkg-hub "$PKG_HUB_URL" --pkg-shellmcp "$PKG_SHELLMCP_URL" < /dev/tty || err "setup failed"
  fi
else
  err "unknown GPTADMIN_INSTALL_ACTION=$ACTION (use update or setup)"
fi

cat <<EOF
\n✅ Bez Hands CLI установлен: $CLI_PATH
Режим установки: $INSTALL_MODE
Настройка ролей: bezhands setup --help
Пакет: ${_verified_package_url:-$PKG_ALL_URL}
Использование (примеры):
  bezhands update           # обновить установку
  bezhands status
  bezhands tokens           # проверить статус AdminPassword/OAuth без секретов
  bezhands server status    # проверить Server
  bezhands client status    # проверить Client
  bezhands port 4555        # сменить порт Server
  bezhands uninstall        # удалить программу

EOF
