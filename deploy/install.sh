#!/usr/bin/env bash
set -euo pipefail
# Validate explicit requests before reading the layout or replacing the CLI.
case "${GPTADMIN_INSTALL_ACTION:-}" in
  ""|update|setup) ;;
  *) echo "ERROR: unknown GPTADMIN_INSTALL_ACTION (use update or setup)" >&2; exit 2 ;;
esac

# GitHub is the canonical bootstrap and binary source.
_default_releases_url=https://github.com/megamen32/gptadmin_opensource/releases/latest/download
RELEASES_URL=${RELEASES_URL:-$_default_releases_url}
CLI_URL=${CLI_URL:-https://raw.githubusercontent.com/megamen32/gptadmin_opensource/main/cli.py}

case "${GPTADMIN_INSTALL_ROLE:-}" in
  ""|node|executor) ;;
  *) echo "ERROR: GPTADMIN_INSTALL_ROLE must be node or executor" >&2; exit 2 ;;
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
  CLI_PATH="${GPTADMIN_CLI_PATH:-/usr/local/bin/gptadmin}"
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
  CLI_PATH="${GPTADMIN_CLI_PATH:-$USER_HOME/.local/bin/gptadmin}"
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
resolve_default_full_release() {
  local _repo _version _page _result _count _candidate
  _repo=https://github.com/megamen32/gptadmin_opensource
  download_file "$_repo/releases.atom" "$TMP_DIR/releases.atom" >&2
  _version=$(python3 - "$TMP_DIR/releases.atom" <<'PY'
import pathlib, re, sys, xml.etree.ElementTree as ET
data = pathlib.Path(sys.argv[1]).read_bytes()
if len(data) > 1024 * 1024 or b'<!doctype' in data.lower() or b'<!entity' in data.lower():
    sys.exit('Invalid release feed')
ns = '{http://www.w3.org/2005/Atom}'
root = ET.fromstring(data)
if root.tag != ns + 'feed': sys.exit('Invalid release feed')
versions = []
for entry in root.findall(ns + 'entry'):
    match = re.fullmatch(r'tag:github[.]com,[0-9]+:Repository/[0-9]+/v([1-9][0-9]*)', entry.findtext(ns + 'id', ''))
    if match and entry.findtext(ns + 'title') in ('GPTAdmin v' + match[1], 'Bez Hands v' + match[1]): versions.append(int(match[1]))
if versions: print(max(versions))
PY
  )
  if [ -z "$_version" ]; then
    # Atom exposes only ten releases and ignores page parameters; use the
    # paginated API when Node releases have displaced every full release.
    _page=1
    while :; do
      download_file "https://api.github.com/repos/megamen32/gptadmin_opensource/releases?per_page=100&page=$_page" "$TMP_DIR/releases.json" >&2
      _result=$(python3 - "$TMP_DIR/releases.json" <<'PY'
import json, pathlib, re, sys
data = pathlib.Path(sys.argv[1]).read_bytes()
if len(data) > 8 * 1024 * 1024: sys.exit('Release list exceeds installer limit')
releases = json.loads(data)
if not isinstance(releases, list) or len(releases) > 100: sys.exit('Invalid release list')
versions = []
for release in releases:
    match = re.fullmatch(r'v([1-9][0-9]*)', release.get('tag_name', ''))
    if match and release.get('name') in ('GPTAdmin v' + match[1], 'Bez Hands v' + match[1]) and release.get('draft') is False and release.get('prerelease') is False and any(asset.get('name') == 'gptadmin-release-matrix.json' for asset in release.get('assets', [])):
        versions.append(int(match[1]))
print(len(releases), max(versions, default=0))
PY
      )
      read -r _count _candidate <<< "$_result"
      if [ "$_candidate" -gt "${_version:-0}" ]; then _version=$_candidate; fi
      [ "$_count" -eq 100 ] || break
      _page=$((_page + 1))
    done
    [ "${_version:-0}" -gt 0 ] || err "No published full release was found"
  fi
  RELEASES_URL="$_repo/releases/download/v$_version"
  _resolved_full_version="$_version"
}

# A managed unified Node host (versioned slots under /opt/gptadmin-node) has no
# split-copy markers: never install a second, split copy here — route to the
# supported guarded upgrade instead.
if [ ! -f "$ENV_FILE" ] && [ -x "${GPTADMIN_NODE_BIN:-/opt/gptadmin-node/current/bin/gptadmin-node}" ]; then
  if [ -e "$CONFIG_DIR" ] || [ -e "$INSTALL_DIR" ] || [ -e "$CLI_PATH" ]; then
    err "mixed layout: split GPTAdmin and a managed Node on one host; coordinated upgrade required"
  fi
  [ "$(id -u)" -eq 0 ] || err "managed Node upgrade requires root"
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
    resolve_default_full_release
  fi
  download_file "$RELEASES_URL/gptadmin-release-matrix.json" "$TMP_DIR/matrix.json" || err "download failed: $RELEASES_URL/gptadmin-release-matrix.json"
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
        sys.exit(f'unsafe member path in Node package: {name}')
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
  download_file "$RELEASES_URL/gptadmin-release-matrix.json" "$TMP_DIR/matrix.json" >&2
  python3 - "$TMP_DIR/matrix.json" "$_resolved_full_version" "${PKG_ALL_URL:+custom}" "${PKG_SHELLMCP_URL:+custom}" "gptadmin-${GPTADMIN_PLATFORM}-${GPTADMIN_ARCH}" <<'PY'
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
PKG_ALL_URL=${PKG_ALL_URL:-$RELEASES_URL/gptadmin-${GPTADMIN_PLATFORM}-${GPTADMIN_ARCH}-full.tar.gz}
PKG_HUB_URL=${PKG_HUB_URL:-$PKG_ALL_URL}
PKG_SHELLMCP_URL=${PKG_SHELLMCP_URL:-$RELEASES_URL/gptadmin-${GPTADMIN_PLATFORM}-${GPTADMIN_ARCH}-client.tar.gz}
}

if ! { { [ "${GPTADMIN_INSTALL_ROLE:-}" = executor ] && [ -n "${PKG_SHELLMCP_URL:-}" ]; } || { [ "${GPTADMIN_INSTALL_ROLE:-}" = node ] && [ -n "${PKG_HUB_URL:-}" ]; }; } || { [ -n "${PKG_ALL_URL:-}" ] && ! { [ "${GPTADMIN_INSTALL_ROLE:-}" = node ] && [ -n "${PKG_HUB_URL:-}" ]; }; } || [ "$RELEASES_URL" != "$_default_releases_url" ]; then
  resolve_packages
fi

# 1) CLI
if download_file "$CLI_URL" "$TMP_DIR/gptadmin.py"; then
  echo "[1/2] Downloaded Python CLI"
else
  echo "[1/2] CLI not found at $CLI_URL — fallback to package"
  [ -n "${PKG_ALL_URL:-}" ] || resolve_packages
  download_file "$PKG_ALL_URL" "$TMP_DIR/pkg.tar.gz"
  _bootstrap_matrix="${PKG_ALL_URL%/*}/gptadmin-release-matrix.json"
  if [ -n "${GPTADMIN_RELEASE_MATRIX_URL:-}" ]; then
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
  mkdir -p "$TMP_DIR/pkg" && tar -xzf "$TMP_DIR/pkg.tar.gz" -C "$TMP_DIR/pkg"
  [ -f "$TMP_DIR/pkg/cli/gptadmin.py" ] || err "cli/gptadmin.py not found in package"
  cp "$TMP_DIR/pkg/cli/gptadmin.py" "$TMP_DIR/gptadmin.py"
fi
[ -n "${PKG_ALL_URL:-}" ] || PKG_ALL_URL="$RELEASES_URL/gptadmin-${GPTADMIN_PLATFORM}-${GPTADMIN_ARCH}-full.tar.gz"
PKG_HUB_URL=${PKG_HUB_URL:-$PKG_ALL_URL}
PKG_SHELLMCP_URL=${PKG_SHELLMCP_URL:-$RELEASES_URL/gptadmin-${GPTADMIN_PLATFORM}-${GPTADMIN_ARCH}-client.tar.gz}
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
    echo "Найдена существующая установка GPTAdmin: $ENV_FILE"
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

if [ "$ACTION" = "update" ]; then
  "$CLI_PATH" update --$INSTALL_MODE --pkg-all "$PKG_ALL_URL" --pkg-hub "$PKG_HUB_URL" --pkg-shellmcp "$PKG_SHELLMCP_URL" || err "update failed"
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
\n✅ GPTAdmin CLI установлен: $CLI_PATH
Режим установки: $INSTALL_MODE
Настройка ролей: gptadmin setup --help
Пакет: $PKG_ALL_URL
Использование (примеры):
  gptadmin update           # обновить существующую установку
  gptadmin status
  gptadmin tokens           # покажет статус AdminPassword/OAuth без секретов
  gptadmin logs hub         # логи хаба
  gptadmin port 4555        # смена порта хаба
  gptadmin config shellmcp    # настроить ShellMCP transport
  gptadmin logs shellmcp      # логи ShellMCP
  gptadmin uninstall        # Полное удаление всего с компьютера

EOF
