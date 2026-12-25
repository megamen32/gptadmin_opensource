#!/usr/bin/env python3
"""Fail when the download links on the site do not lead to the published release.

Run after a release is published: check_site_downloads.py v1277
It only reads: every link is asked with HEAD and followed to the release file.
"""
import argparse
import sys
import urllib.error
import urllib.request

SITE = "https://became.bezrabotnyi.com"
FILES = (
    "windows/bezhands-setup.exe",
    "windows/bezhands-setup.exe.sha256",
    "windows/bezhands-windows-x64-full.zip",
    "windows/bezhands-checksums.txt",
    "macos/bezhands-macos.dmg",
    "macos/bezhands-macos.dmg.sha256",
)
TIMEOUT_SECONDS = 20


def problem(file, tag, location, status):
    """What is wrong with one link, or None. `status` is the last answer received."""
    wanted = f"/releases/download/{tag}/{file.rsplit('/', 1)[-1]}"
    if location is None:
        return f"{file}: no redirect to a release (HTTP {status})"
    if not location.endswith(wanted):
        return f"{file}: leads to {location}, expected {wanted}"
    return None if status == 200 else f"{file}: {location} answers HTTP {status}"


class FirstRedirect(urllib.request.HTTPRedirectHandler):
    """Follow redirects and remember the first one: the site's own answer."""
    location = None

    def redirect_request(self, req, fp, code, msg, headers, newurl):
        self.location = self.location or newurl
        return urllib.request.Request(newurl, method="HEAD")


def follow(url):
    """(first redirect, last HTTP status or the network error)."""
    redirect = FirstRedirect()
    request = urllib.request.Request(url, method="HEAD")
    try:
        with urllib.request.build_opener(redirect).open(request, timeout=TIMEOUT_SECONDS) as answer:
            return redirect.location, answer.status
    except urllib.error.HTTPError as error:
        return redirect.location, error.code
    except OSError as error:
        return redirect.location, str(error)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("version", help="published release: v1277 or 1277")
    parser.add_argument("--site", default=SITE)
    args = parser.parse_args()
    tag = "v" + args.version.removeprefix("v")
    answers = ((file, *follow(f"{args.site}/download/{file}")) for file in FILES)
    problems = [text for file, location, status in answers
                if (text := problem(file, tag, location, status))]
    print("\n".join(problems) or f"All {len(FILES)} download links lead to {tag}")
    return 1 if problems else 0


if __name__ == "__main__":
    sys.exit(main())
