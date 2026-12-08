#!/usr/bin/env python3
"""Live regression: an anonymous private exposure must enter its own login flow."""
import argparse
import urllib.error
import urllib.parse
import urllib.request

class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None

def hop(url, opener):
    try:
        response = opener.open(url, timeout=10)
    except urllib.error.HTTPError as error:
        response = error
    with response:
        return response.status, response.headers.get("Location", "")

def check(url, hub):
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}), NoRedirect())
    target = urllib.parse.urlsplit(url)
    exposure_id = target.hostname.split(".")[0].rsplit("-", 1)[1]
    expected_next = urllib.parse.urlunsplit(("", "", target.path or "/", target.query, ""))
    status, location = hop(url, opener)
    actual = urllib.parse.urlsplit(location)
    assert status == 302 and actual.netloc == urllib.parse.urlsplit(hub).netloc and actual.path == "/admin/expose-auth", f"expected exposure auth, got HTTP {status} {actual.path}"
    query = urllib.parse.parse_qs(actual.query)
    assert query == {"id": [exposure_id], "next": [expected_next]}, "exposure ID/path/query not preserved"
    status, location = hop(location, opener)
    actual = urllib.parse.urlsplit(location)
    assert status == 302 and actual.path == "/admin/login", f"expected Hub login, got HTTP {status} {actual.path}"
    query = urllib.parse.parse_qs(actual.query)
    continuation = urllib.parse.urlsplit(query["next"][0])
    assert continuation.path == "/admin/expose-auth"
    assert urllib.parse.parse_qs(continuation.query) == {"id": [exposure_id], "next": [expected_next]}
    # An unregistered exposure name must never fall through to the admin UI.
    import secrets
    from base64 import b32encode
    unknown = b32encode(secrets.token_bytes(8)).decode().lower()[:12]
    unknown_host = target.hostname.replace(exposure_id + ".", unknown + ".", 1)
    unknown_url = urllib.parse.urlunsplit((target.scheme, unknown_host, "/", "", ""))
    status, _ = hop(unknown_url, opener)
    assert status == 404, f"unknown exposure must fail closed, got HTTP {status}"
    print("PASS: private exposure redirects to Hub login with original service continuation; unknown ID returns 404")

if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--url", required=True)
    parser.add_argument("--hub", required=True)
    args = parser.parse_args()
    check(args.url, args.hub)
