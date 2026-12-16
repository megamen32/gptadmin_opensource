"""Black-box exposure and recovery against two enrolled real Node processes."""
import http.client
import http.cookies
import socket
import subprocess
from urllib.parse import parse_qs, urlencode, urljoin, urlsplit
from urllib.request import urlopen


def exercise(root, stack, namespaces, in_node, wait, stop, ingress, context, password):
    directory = root / "exposure-origin"
    directory.mkdir()
    files = {
        "index.html": b"<html>isolated</html>",
        "app.js": b"console.log('fixture')",
        "app.wasm": b"\x00asm\x01\x00\x00\x00",
    }
    for name, data in files.items():
        (directory / name).write_bytes(data)

    def start_origin(index, port=None):
        if port is None:
            with in_node(index), socket.socket() as sock:
                sock.bind(("127.0.0.1", 0))
                port = sock.getsockname()[1]
        process = subprocess.Popen(
            namespaces[index][0] + ["python3", "-m", "http.server", str(port), "--bind",
                                    "127.0.0.1", "--directory", str(directory)],
            stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
        )
        stack.callback(lambda: stop(process) if process.poll() is None else None)
        with in_node(index):
            wait("fixture origin", lambda: urlopen(f"http://127.0.0.1:{port}/", timeout=2).status == 200)
        return process, port

    origins = [start_origin(i) for i in range(2)]

    def request(url, cookies, data=None):
        parts = urlsplit(url)
        headers = {"Host": parts.netloc, "Connection": "close"}
        if parts.hostname in cookies:
            headers["Cookie"] = cookies[parts.hostname]
        if data is not None:
            headers["Content-Type"] = "application/x-www-form-urlencoded"
        conn = http.client.HTTPSConnection("localhost", 4443, context=context, timeout=30)
        conn.request("POST" if data is not None else "GET", parts.path + ("?" + parts.query if parts.query else ""), data, headers)
        response = conn.getresponse()
        body = response.read()
        for name, value in response.getheaders():
            if name.lower() == "set-cookie":
                parsed = http.cookies.SimpleCookie()
                parsed.load(value)
                cookies[parts.hostname] = "; ".join(f"{key}={item.value}" for key, item in parsed.items())
        result = response.status, response.getheader("Location"), body
        conn.close()
        return result

    def fetch(url, private=False):
        cookies = {}
        status, location, body = request(url, cookies)
        if not private:
            return status, body
        assert status == 302 and location, ("private initial redirect", status)
        current = urljoin(url, location)
        status, location, _ = request(current, cookies)
        assert status == 302 and location and "/admin/login" in location, ("admin login redirect", status)
        current = urljoin(current, location)
        status, _, _ = request(current, cookies)
        assert status == 200, ("admin login page", status)
        next_path = parse_qs(urlsplit(current).query).get("next", ["/admin/"])[0]
        status, location, _ = request(current, cookies, urlencode({"password": password, "next": next_path}))
        assert status == 302 and location and cookies, ("admin login", status)
        current = urljoin(current, location)
        for _ in range(4):
            status, location, body = request(current, cookies)
            if status != 302:
                return status, body
            current = urljoin(current, location)
        raise AssertionError("private login redirect loop")

    failures = []
    remote_public = None
    for index, target in enumerate(("a", "b")):
        for private in (False, True):
            receipt = ingress(dict(action="create", target=target, port=origins[index][1], private=private, ttl_seconds=600))
            url = receipt["url"].rstrip("/") + "/index.html"
            try:
                status, body = fetch(url, private)
                assert (status, body) == (200, files["index.html"]), (status, body[:100])
                print(f"PASS target={target} private={private} exact body", flush=True)
            except Exception as error:
                print(f"FAIL target={target} private={private}: {error}", flush=True)
                failures.append((target, private, str(error)))
            if index == 1 and not private:
                remote_public = url
    assert not failures, failures

    for name, expected in files.items():
        assert fetch(urljoin(remote_public, name)) == (200, expected), ("initial", name)
    print("PASS initial HTTPS page/JS/WASM on separate executor", flush=True)
    stop(origins[1][0])
    status, _ = fetch(remote_public)
    assert status == 502, ("origin down", status)
    print("PASS stopped origin produces HTTP 502", flush=True)
    start_origin(1, origins[1][1])
    for name, expected in files.items():
        assert fetch(urljoin(remote_public, name)) == (200, expected), ("restored", name)
    print("PASS same exposure recovers exact page/JS/WASM without reissue", flush=True)
