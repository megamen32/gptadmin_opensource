#!/usr/bin/env python3
"""Live regression: the URL that expose_service returns must serve the service.

Every gateway, Hub and ingress piece can look healthy while a fresh exposure
stalls in TLS or answers with another application. This check goes the way a
browser does: it creates public exposures for a local fixture through the MCP
boundary, opens each returned URL through the public entries, and expects the
fixture's own page. Nothing here proves the service behind the URL by a status
code alone.
"""
import argparse
import http.client
import http.server
import json
import os
import secrets
import socket
import ssl
import sys
import threading
import time
import urllib.error
import urllib.request

SENTINEL = "expose-public-url-fixture"
RETRIES = 20


class CheckError(RuntimeError):
    """A stage failed. The message never carries the bearer."""


class Fixture(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        body = SENTINEL.encode()
        self.send_response(200)
        self.send_header("Content-Type", "text/plain")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *_):
        pass


def request(base_url, path, payload=None, bearer=None):
    data = json.dumps(payload).encode() if payload is not None else None
    headers = {"Accept": "application/json"}
    if payload is not None:
        headers["Content-Type"] = "application/json"
    if bearer:
        headers["Authorization"] = f"Bearer {bearer}"
    req = urllib.request.Request(base_url.rstrip("/") + path, data=data, headers=headers)
    try:
        with urllib.request.urlopen(req, timeout=15) as response:
            return json.loads(response.read().decode())
    except urllib.error.HTTPError as exc:
        raise CheckError(f"{path}: HTTP {exc.code}") from None
    except (OSError, urllib.error.URLError) as exc:
        raise CheckError(f"{path}: transport failure ({type(exc).__name__})") from None
    except (UnicodeDecodeError, json.JSONDecodeError) as exc:
        raise CheckError(f"{path}: invalid JSON ({type(exc).__name__})") from None


def call_tool(base_url, bearer, name, arguments):
    envelope = request(base_url, "/mcp", {
        "jsonrpc": "2.0", "id": 1, "method": "tools/call",
        "params": {"name": name, "arguments": arguments},
    }, bearer)
    result = envelope.get("result") if isinstance(envelope, dict) else None
    if not isinstance(result, dict) or result.get("isError") or envelope.get("error"):
        raise CheckError(f"{name}: the Hub did not complete the call ({json.dumps(envelope.get('error'))[:200]})")
    payload = result.get("structuredContent")
    if not isinstance(payload, dict) or payload.get("error") or payload.get("status") == "failed":
        raise CheckError(f"{name}: the Hub reported a failure ({json.dumps(payload)[:200] if payload else 'no structured result'})")
    return payload


class PinnedHTTPS(http.client.HTTPSConnection):
    """A browser-like TLS connection to one entry address with the real name."""

    def __init__(self, entry, host, timeout):
        super().__init__(host, timeout=timeout, context=ssl.create_default_context())
        self.entry = entry

    def connect(self):
        sock = socket.create_connection((self.entry, 443), self.timeout)
        self.sock = self._context.wrap_socket(sock, server_hostname=self.host)


def open_through(entry, url, timeout=12):
    """Return (status, body) for one GET of url through the given entry."""
    host = url.split("//", 1)[1].split("/", 1)[0]
    path = "/" + url.split("//", 1)[1].split("/", 1)[1] if "/" in url.split("//", 1)[1] else "/"
    conn = PinnedHTTPS(entry, host, timeout)
    try:
        conn.request("GET", path, headers={"Connection": "close"})
        response = conn.getresponse()
        return response.status, response.read(4096).decode(errors="replace")
    finally:
        conn.close()


def entries_for(url, explicit):
    if explicit:
        return explicit
    host = url.split("//", 1)[1].split("/", 1)[0]
    try:
        return sorted({item[4][0] for item in socket.getaddrinfo(host, 443, socket.AF_INET)})
    except OSError as exc:
        raise CheckError(f"cannot resolve {host}; pass --entry: {exc}") from None


def served(entry, url):
    try:
        status, body = open_through(entry, url)
    except (OSError, ssl.SSLError, http.client.HTTPException) as exc:
        return None, "", f"{type(exc).__name__}: {exc}"
    return status, body, ""


def require_page(entry, url, label):
    """The URL must answer with the fixture's page within the retry budget."""
    last = ("", "")
    for _ in range(RETRIES):
        status, body, error = served(entry, url)
        if error:
            last = ("no answer", error)
        elif status == 200 and body == SENTINEL:
            return
        else:
            last = (f"HTTP {status}", body[:120])
        time.sleep(1)
    raise CheckError(f"{label}: {url} through entry {entry} does not serve the fixture page; last result: {last[0]} {last[1]!r}")


def require_gone(entry, url, label):
    for _ in range(RETRIES):
        status, body, error = served(entry, url)
        if error or body != SENTINEL:
            return
        time.sleep(1)
    raise CheckError(f"{label}: {url} through entry {entry} still serves the fixture page")


def local_target(base_url, bearer):
    """The enrolled fleet host that is this machine, by its short hostname."""
    name = socket.gethostname().split(".", 1)[0]
    found = call_tool(base_url, bearer, "discover", {"query": name})
    for server in found.get("servers", []):
        host = server.get("name") or server.get("host") or ""
        if server.get("status") == "online" and host and name.endswith(host):
            return server.get("name") or server.get("host")
    raise CheckError(f"no online fleet host matches this machine ({name}); pass --target")


def run(base_url, bearer, target, entries):
    server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Fixture)
    threading.Thread(target=server.serve_forever, daemon=True).start()
    port = server.server_address[1]
    created = []
    try:
        def expose(name):
            made = call_tool(base_url, bearer, "expose_service", {
                "action": "create", "target": target, "port": port,
                "private": False, "ttl_seconds": 900, "name": name,
            })
            if not made.get("url") or not made.get("id"):
                raise CheckError(f"expose_service create returned no URL: {json.dumps(made)[:200]}")
            created.append(made["id"])
            return made["url"]

        first = expose("qa-public-url-" + secrets.token_hex(3))
        for entry in entries_for(first, entries):
            require_page(entry, first, "fresh exposure")
        # A second exposure must answer while the first one is live: new names
        # are what broke before, old ones kept working.
        second = expose("qa-public-url-next-" + secrets.token_hex(3))
        for entry in entries_for(second, entries):
            require_page(entry, second, "second exposure")
            require_page(entry, first, "first exposure after the second")
        for ident in created:
            call_tool(base_url, bearer, "expose_service", {"action": "revoke", "id": ident})
        created.clear()
        for entry in entries_for(first, entries):
            require_gone(entry, first, "revoked exposure")
            require_gone(entry, second, "revoked exposure")
    finally:
        for ident in created:
            try:
                call_tool(base_url, bearer, "expose_service", {"action": "revoke", "id": ident})
            except CheckError:
                pass
        server.shutdown()


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--base-url", default=os.environ.get("GPTADMIN_LIVE_BASE_URL", ""), help="Hub HTTPS origin")
    parser.add_argument("--bearer", default=os.environ.get("GPTADMIN_LIVE_BEARER", ""), help=argparse.SUPPRESS)
    parser.add_argument("--target", default=os.environ.get("GPTADMIN_LIVE_EXPOSE_TARGET", ""), help="fleet host that runs the fixture")
    parser.add_argument("--entry", action="append", default=[], help="public entry address the URL must answer through (repeatable)")
    args = parser.parse_args()
    if not args.base_url or not args.bearer:
        print("SKIP: set GPTADMIN_LIVE_BASE_URL and GPTADMIN_LIVE_BEARER to a short-lived scoped connection", file=sys.stderr)
        return 2
    try:
        target = args.target or local_target(args.base_url, args.bearer)
        run(args.base_url, args.bearer, target, args.entry)
    except CheckError as exc:
        print(f"FAIL: {exc}", file=sys.stderr)
        return 1
    print("PASS: fresh and second public exposures serve the fixture through every entry; revoked ones stop")
    return 0


if __name__ == "__main__":
    sys.exit(main())
