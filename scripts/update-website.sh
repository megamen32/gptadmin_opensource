#!/bin/bash
set -euo pipefail
umask 077
if [[ $# != 2 || ! $1 =~ ^(check|promote|rollback)$ || ! $2 =~ ^[0-9a-f]{40}$ ]]; then
    echo "usage: $0 check|promote|rollback FULL_COMMIT_SHA" >&2
    exit 2
fi
action=$1
sha=$2
root=$(cd "$(dirname "$0")/.." && pwd -P)
unit=gptadminwebsite-next.service
marker=site-revision.txt
state=${XDG_STATE_HOME:-$HOME/.local/state}/gptadmin-website
backup=$state/previous-$sha
pid=
stage=

cleanup() {
    if [[ -n ${pid:-} ]]; then
        kill "$pid" 2>/dev/null || true
        wait "$pid" 2>/dev/null || true
    fi
    if [[ -n ${stage:-} ]]; then rm -rf -- "$stage"; fi
}
trap cleanup EXIT

probe() {
    local base=http://127.0.0.1:$1 expected=$2
    curl --noproxy '*' -fsS --retry 10 --retry-connrefused --retry-delay 1 --max-time 5 "$base/" -o /dev/null || return 1
    [[ -z $expected ]] || [[ $(curl --noproxy '*' -fsS --max-time 5 "$base/$marker") == "$expected" ]]
}

if [[ $action != rollback ]]; then
    [[ $(git -C "$root" rev-parse --verify "$sha^{commit}") == "$sha" ]]
    if [[ $action == promote ]]; then
        mkdir -p "$state"
        stage=$(mktemp -d "$state/build.XXXXXXXX")
    else
        stage=$(mktemp -d "${TMPDIR:-/tmp}/website.XXXXXXXX")
    fi
    git -C "$root" archive "$sha" website docs scripts/docs-manifest.json | tar -x -C "$stage"
    cd "$stage/website"
    test -f bun.lock
    # Never hardlink a release to the operator's mutable Bun cache.
    BUN_INSTALL_CACHE_DIR="$stage/cache" bun install --frozen-lockfile
    bun run build
    # Probe outside the source tree so missing runtime modules cannot resolve from the build.
    candidate=$stage/standalone
    mv -T .next/standalone "$candidate"
    cd "$stage"
    echo "$sha" > "$candidate/public/$marker"
    port=$(python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1", 0)); print(s.getsockname()[1])')
    HOSTNAME=127.0.0.1 PORT=$port NODE_ENV=production bun "$candidate/server.js" &
    pid=$!
    probe "$port" "$sha"
    kill "$pid"
    wait "$pid" || true
    pid=
    echo "Verified standalone $sha"
    [[ $action != check ]] || exit 0
fi

# Serialize only changes to the unit's standalone payload. Keep the rest of .next intact.
mkdir -p "$state"
exec 9>"$state/deploy.lock"
flock -n 9
site=$(systemctl show "$unit" --property=WorkingDirectory --value)
[[ $site == /* && -f $site/.next/standalone/server.js ]]
live=$site/.next/standalone
port=$(systemctl show "$unit" --property=Environment --value | tr ' ' '\n' | sed -n 's/^PORT=\([0-9]*\)$/\1/p')
[[ $port =~ ^[0-9]+$ ]]
old=$(cat "$live/public/$marker" 2>/dev/null || true)
if [[ $action == promote ]]; then
    [[ ! -e $backup && $old != "$sha" ]]
    mv -T "$candidate" "$backup"
    expected=$sha
else
    [[ $old == "$sha" && -f $backup/server.js ]]
    expected=$(cat "$backup/public/$marker" 2>/dev/null || true)
fi

exchange() {
    (cd "$root/scripts" && python3 -B -c 'from gptadmin_node_manage import rename_exchange; import sys; rename_exchange(*sys.argv[1:])' "$live" "$backup")
}
restart() {
    sudo systemctl restart "$unit" 9>&- && probe "$port" "$1" && systemctl is-active --quiet "$unit"
}
exchange
if ! restart "$expected"; then
    echo 'Activation failed; restoring previous standalone' >&2
    exchange
    restart "$old"
    if [[ $action == promote ]]; then mv -T "$backup" "$candidate"; fi
    exit 1
fi
echo "$action $sha verified; retained alternate standalone: $backup"
