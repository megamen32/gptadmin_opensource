"""Black-box installed updater package-check with isolated synthetic HTTPS releases.

Run locally as an ordinary user in private user/mount/network namespaces.
On GitHub-hosted disposable Linux, explicit --hosted sudo uses independently
verified mount/network namespaces without unprivileged uid_map writes. Only
fixture paths and loopback are visible to updater; host systemd is inaccessible.
Never use hosted mode on a live host.
"""
import argparse
import hashlib
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import io
import json
import os
from pathlib import Path
import shutil
import ssl
import subprocess
import sys
import tarfile
import tempfile
from threading import Thread
from urllib.parse import parse_qs, urlsplit

ROOT = Path(__file__).resolve().parents[3]
sys.path.insert(0, str(ROOT))
from scripts import gptadmin_node_manage as manager

REPO = "megamen32/gptadmin_opensource"
SOURCE = "5" * 40
INSTALLED = "3" * 40
NAME = "bezhands-full-linux-amd64.tar.gz"
MATRIX = "bezhands-release-matrix.json"
STAMP = "2026-12-24T00:00:00Z"


def package():
    # Synthetic ELF markers are never executed: --check verifies the archive's
    # real manifest closure/digests, including packaged helpers, and exits.
    names = manager.FIXED_PACKAGE_FILES | manager.ORDERED_PACKAGE_FILES | {
        manager.PROXY_ROUTE_PACKAGE_FILE, manager.ADMIN_UI_INDEX, "public/admin/assets/fixture.js"}
    payload = {}
    for name in names:
        if name.startswith("scripts/"):
            payload[name] = (ROOT / name).read_bytes()
        elif name.startswith("bin/"):
            payload[name] = b"\x7fELFfixture-not-executable"
        elif name == manager.ADMIN_UI_INDEX:
            payload[name] = b'<script src="/admin/assets/fixture.js"></script>'
        elif name == manager.PROXY_ROUTE_PACKAGE_FILE:
            payload[name] = ("[Unit]\n[Service]\n" + manager.PROXY_ROUTE_PACKAGE_VARIANTS[name] + "\n").encode()
        else:
            payload[name] = b"fixture"
    manifest = dict(schema=manager.PACKAGE_SCHEMA, platform="linux", arch="amd64",
                    git_commit=SOURCE, build_version=1275, source_dirty=False,
                    mesh_core_commit="7" * 40,
                    files={k: dict(size=len(v), sha256=hashlib.sha256(v).hexdigest()) for k, v in payload.items()})
    payload["manifest.json"] = json.dumps(manifest).encode()
    out = io.BytesIO()
    with tarfile.open(fileobj=out, mode="w:gz") as archive:
        for name, data in sorted(payload.items()):
            info = tarfile.TarInfo(name)
            info.size = len(data)
            archive.addfile(info, io.BytesIO(data))
    return out.getvalue()


def fixture_rows(count, archive):
    asset = dict(name=NAME, browser_download_url=f"https://github.com/{REPO}/releases/download/v1275/{NAME}",
                 digest="sha256:" + hashlib.sha256(archive).hexdigest(), size=len(archive))
    def row(v):
        return dict(tag_name=f"v{v}", name=f"Bez Hands v{v}", draft=False, prerelease=False,
                    published_at=STAMP, assets=[asset] if v == 1275 else [])
    return [row(1276), row(1273)] + [row(v) for v in range(1, count - 2)] + [row(1275)]


def hosted_runner_allowed(env, euid):
    """Only the explicit sudo invocation on a GitHub-hosted disposable VM."""
    sudo_uid = env.get("SUDO_UID", "")
    return (euid == 0 and env.get("GITHUB_ACTIONS") == "true"
            and env.get("RUNNER_ENVIRONMENT") == "github-hosted"
            and sudo_uid.isascii() and sudo_uid.isdecimal() and int(sudo_uid) > 0)


def namespaces_separated(own, parent, init):
    if not len(own) == len(parent) == len(init) == 2:
        return False
    return all(value and parent_value and init_value and value != parent_value and value != init_value
               for value, parent_value, init_value in zip(own, parent, init))


def proc_namespaces(pid):
    return tuple(os.readlink(f"/proc/{pid}/ns/{kind}") for kind in ("mnt", "net"))


def run_fixture(work, updater, expect_red, hosted=False):
    # Hosted CI uses sudo+private mount/net namespaces because its kernel
    # refuses unprivileged uid_map writes. Check the actual parent and PID1
    # namespaces, not caller-supplied IDs, before touching any native paths.
    if hosted:
        isolated = (hosted_runner_allowed(os.environ, os.geteuid())
                    and not expect_red and updater == ROOT / "scripts/gptadmin_node_autoupdate.py"
                    and namespaces_separated(proc_namespaces("self"), proc_namespaces(os.getppid()),
                                             proc_namespaces(1)))
    else:
        uid_map = Path("/proc/self/uid_map").read_text().split()
        isolated = (len(uid_map) == 3 and uid_map[0] == "0"
                    and int(uid_map[1]) > 0 and int(uid_map[2]) == 1)
    if (not __debug__ or os.geteuid() != 0 or not isolated
            or work.parent != Path("/tmp")
            or not work.name.startswith("node-history-") or work.is_symlink()
            or work.stat().st_uid != 0 or work.stat().st_mode & 0o077
            or {p["ifname"] for p in json.loads(subprocess.check_output(["ip", "-j", "link"]))} != {"lo"}):
        raise RuntimeError("Refusing to run without private fixture namespaces and loopback-only network")
    subprocess.run(["mount", "--make-rprivate", "/"], check=True)
    cert, key = work / "cert.pem", work / "key.pem"
    subprocess.run(["openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes", "-days", "1",
                    "-subj", "/CN=github.com", "-addext", "subjectAltName=DNS:github.com,DNS:api.github.com",
                    "-keyout", str(key), "-out", str(cert)], check=True, capture_output=True)
    os.umask(0o077)
    archive = package()
    for d in ("etc/gptadmin-node/history", "varlib/gptadmin-node/autoupdate",
              "opt/gptadmin-node/versions/old", "lib/gptadmin", "bin", "run"):
        (work / d).mkdir(parents=True)
    (work / "etc/hosts").write_text("127.0.0.1 localhost github.com api.github.com\n")
    (work / "etc/nsswitch.conf").write_text("hosts: files\n")
    (work / "etc/gptadmin-node/autoupdate.json").write_text(json.dumps(
        dict(enabled=True, names=["history"], channel="fleet")))
    (work / "varlib/gptadmin-node/autoupdate").chmod(0o700)
    (work / "opt/gptadmin-node/current").symlink_to("versions/old")
    (work / "opt/gptadmin-node/versions/old/manifest.json").write_text(
        json.dumps(dict(git_commit=INSTALLED, build_version=1273)))
    for name in ("gptadmin_node_manage.py", "gptadmin_node_autoupdate.py"):
        src = updater if "autoupdate" in name else ROOT / "scripts" / name
        shutil.copyfile(src, work / "lib/gptadmin" / name)
    # Only systemctl enrollment is synthetic; all other commands are refused.
    ctl = work / "bin/systemctl"
    ctl.write_text("#!/bin/sh\n"
                   'printf "%s\\n" "$*" >> "$HOME/systemctl.calls"\n'
                   'if [ "$*" = "list-units gptadmin-node@*.service --state=active --plain --no-legend" ]; then\n'
                   "printf 'gptadmin-node@history.service loaded active running\\n'; exit 0; fi\n"
                   "echo unexpected-systemctl >&2; exit 99\n")
    ctl.chmod(0o755)
    # The only host paths mounted over are in this private mount namespace.
    for src, dst in (("etc", "/etc"), ("varlib", "/var/lib"), ("opt", "/opt"), ("lib", "/usr/local/lib"), ("run", "/run")):
        subprocess.run(["mount", "--bind", str(work / src), dst], check=True)
    if Path("/run/systemd/private").exists() or Path("/run/dbus/system_bus_socket").exists():
        raise RuntimeError("refusing fixture with host system service IPC")
    subprocess.run(["ip", "link", "set", "lo", "up"], check=True)
    requests = []
    scenario = dict(rows=fixture_rows(253, archive), fail=None, corrupt=False)
    atom = (f'<feed xmlns="http://www.w3.org/2005/Atom"><entry><id>tag:github.com,2008:Repository/1/v1276</id>'
            f'<title>Bez Hands v1276</title><updated>{STAMP}</updated></entry></feed>').encode()
    matrix = json.dumps(dict(schema="gptadmin.release-matrix/v2", build_version=1275, git_commit=SOURCE,
        node_artifacts=[dict(file=NAME, sha256=hashlib.sha256(archive).hexdigest(), size=len(archive))])).encode()

    class Handler(BaseHTTPRequestHandler):
        def log_message(self, *_):
            pass

        def do_GET(self):
            parsed = urlsplit(self.path)
            host = self.headers.get("Host")
            requests.append((host, self.path))
            code, body = 200, b""
            if self.path == "/version":
                body = json.dumps(dict(name="gptadmin-go-hub", git_commit=INSTALLED, build_version=1273)).encode()
            elif host == "github.com" and parsed.path == f"/{REPO}/releases.atom":
                body = atom
            elif host == "api.github.com" and parsed.path == f"/repos/{REPO}/releases":
                query = parse_qs(parsed.query)
                assert query["per_page"] == ["20"]
                page = int(query["page"][0])
                if scenario["fail"] and page == 6:
                    code = scenario["fail"]
                    body = b'{"message":"API rate limit exceeded"}' if code == 403 else b'{"message":"fixture refusal"}'
                else:
                    body = json.dumps(scenario["rows"][(page-1)*20:page*20]).encode()
            elif host == "github.com" and parsed.path == f"/{REPO}/releases/download/v1275/{MATRIX}":
                body = matrix
            elif host == "github.com" and parsed.path == f"/{REPO}/releases/download/v1275/{NAME}":
                body = archive + b"unexpected" if scenario["corrupt"] else archive
            else:
                code, body = 500, b"unexpected fixture route"
            self.send_response(code)
            self.send_header("Content-Length", str(len(body)))
            if code == 403:
                self.send_header("Retry-After", "60")
            self.end_headers()
            self.wfile.write(body)

    def serve(port, tls=False):
        server = ThreadingHTTPServer(("127.0.0.1", port), Handler)
        if tls:
            context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
            context.load_cert_chain(cert, key)
            server.socket = context.wrap_socket(server.socket, server_side=True)
        Thread(target=server.serve_forever, daemon=True).start()
        return server

    https = serve(443, True)
    local = serve(0)
    (work / "etc/gptadmin-node/history/gptadmin.env").write_text(
        f"GPTADMIN_HUB_HOST=127.0.0.1\nGPTADMIN_HUB_PORT={local.server_port}\n")
    env = dict(PATH=str(work / "bin") + ":/usr/bin:/bin", HOME=str(work),
               SSL_CERT_FILE=str(cert), NO_PROXY="*", PYTHONDONTWRITEBYTECODE="1")
    command = ["/usr/bin/python3", "/usr/local/lib/gptadmin/gptadmin_node_autoupdate.py"]
    def invoke(count, failure=None, check=True, corrupt=False):
        scenario.update(rows=fixture_rows(count, archive), fail=failure, corrupt=corrupt)
        (work / "systemctl.calls").write_text("")
        requests.clear()
        result = subprocess.run(command + (["--check"] if check else []), env=env,
                                capture_output=True, text=True, timeout=45)
        pages = [path for host, path in requests if host == "api.github.com"]
        downloads = [path for host, path in requests if "/releases/download/" in path]
        assert (work / "systemctl.calls").read_text().splitlines() == [
            "list-units gptadmin-node@*.service --state=active --plain --no-legend"], result.stderr
        assert (work / "opt/gptadmin-node/current").readlink() == Path("versions/old")
        assert set(p.name for p in (work / "varlib/gptadmin-node/autoupdate").iterdir()) == {"update.lock"}, (result.returncode, result.stderr, result.stdout)
        return result, pages, downloads

    try:
        result, pages, downloads = invoke(253)
        if expect_red:
            assert result.returncode and "incomplete within its page budget" in result.stderr, result.stderr
            assert len(pages) == 5 and not downloads
            print("RED: actual --check refused 253-row history after 5 pages, no downloads/install")
            return
        assert result.returncode == 0, result.stderr
        assert json.loads(result.stdout) == dict(verified=True, updated=False, tag="v1275",
                                                 source=SOURCE, used_rate_limit_fallback=False)
        assert len(pages) == 13 and len(downloads) == 2
        print("GREEN: --check verified v1275/source/archive after 13 HTTPS pages; current stayed 1273")
        result, pages, downloads = invoke(253, corrupt=True)
        assert result.returncode and "artifact digest/size differs" in result.stderr, result.stderr
        assert len(pages) == 13 and len(downloads) == 2
        print("Corrupted package: actual digest/size refusal, no install")
        for count in (639, 640):
            result, pages, downloads = invoke(count)
            assert len(pages) == 32
            if count == 639:
                assert not result.returncode and json.loads(result.stdout)["tag"] == "v1275", result.stderr
                assert len(downloads) == 2
            else:
                assert result.returncode and "incomplete within its page budget" in result.stderr, result.stderr
                assert not downloads
        print("Boundary: 639 rows complete; 640 rows fail closed without terminal page")
        for status in (403, 429, 500):
            result, pages, downloads = invoke(253, status, check=False)
            assert len(pages) == 6 and not downloads
            if status == 403:
                assert not result.returncode and json.loads(result.stdout)["deferred"], result.stderr
            else:
                assert result.returncode and str(status) in result.stderr, result.stderr
            print(f"Timer path: later HTTP {status}, no package/matrix request, no update receipt/hold")
    finally:
        https.shutdown()
        local.shutdown()


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--updater", type=Path, default=ROOT / "scripts/gptadmin_node_autoupdate.py")
    parser.add_argument("--expect-red", action="store_true")
    parser.add_argument("--hosted", action="store_true",
                        help="explicit disposable GitHub-hosted sudo launcher; no userns mapping")
    parser.add_argument("--inside", type=Path, help=argparse.SUPPRESS)
    args = parser.parse_args()
    if args.inside:
        run_fixture(args.inside, args.updater.resolve(), args.expect_red, args.hosted)
        return
    if sys.platform != "linux" or manager.host_arch() != "amd64":
        raise SystemExit("Requires Linux amd64 and isolated namespaces")
    if args.hosted:
        if (not hosted_runner_allowed(os.environ, os.geteuid()) or args.expect_red
                or args.updater.resolve() != ROOT / "scripts/gptadmin_node_autoupdate.py"):
            raise SystemExit("Refusing hosted mode outside explicit disposable GitHub-hosted sudo")
        namespace_args = ["-mn", "--propagation", "private"]
    else:
        if os.geteuid() == 0:
            raise SystemExit("Local fixture requires an ordinary user and isolated user namespaces")
        namespace_args = ["-Urnm"]
    with tempfile.TemporaryDirectory(prefix="node-history-", dir="/tmp") as tmp:
        argv = ["unshare", *namespace_args, "/usr/bin/python3", str(Path(__file__).resolve()),
                "--inside", tmp, "--updater", str(args.updater.resolve())]
        if args.hosted:
            argv.append("--hosted")
        if args.expect_red:
            argv.append("--expect-red")
        subprocess.run(argv, check=True)


if __name__ == "__main__":
    main()
