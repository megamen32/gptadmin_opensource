"""Fleet evidence: the real 1247 auto-update selection never touches a full release.

scripts/gptadmin_node_autoupdate.py is byte-identical to the file shipped in the
published node-v1247-b9d187da6f5a package (verified with cmp against the public
mirror tag), so these tests exercise the selection code that live 1.2.4.7 nodes
run. The staged index contains the full release "v1248" named "Bez Hands v1248"
with the four Node packages among its assets, and no node-v1248 release or tag:
the updater must stay on node-v1247 and never select, download or stage 1248.
"""
import io
import json
from pathlib import Path
import subprocess
import time
import urllib.error
from unittest.mock import patch

from scripts import gptadmin_node_autoupdate as update

ROOT = Path(__file__).resolve().parents[1]

SOURCE_PREFIX = "b9d187da6f5a"
MIRROR_COMMIT = SOURCE_PREFIX + "e" * 28
PRIVATE_SOURCE = "c" * 40
NODE_1247 = "node-v1247-" + SOURCE_PREFIX


def full_release_v1248():
    assets = [{"name": f"bezhands-full-{platform}-{arch}.tar.gz", "size": 4096,
               "browser_download_url": f"https://github.com/{update.REPOSITORY}/releases/download/v1248/"
                                       + f"bezhands-full-{platform}-{arch}.tar.gz",
               "digest": "sha256:" + "d" * 64}
              for platform in ("linux", "darwin") for arch in ("amd64", "arm64")]
    return {"tag_name": "v1248", "name": "Bez Hands v1248", "draft": False, "prerelease": False,
            "published_at": "2026-12-17T00:00:00Z", "assets": assets}


def node_release_v1247():
    return node_release(NODE_1247, "2026-12-01T00:00:00Z")


def node_release(tag, published_at="2026-12-01T00:00:00Z"):
    name = "bezhands-full-linux-amd64.tar.gz"
    return {"tag_name": tag, "draft": False, "prerelease": False,
            "published_at": published_at,
            "assets": [{"name": name, "size": 4096,
                        "browser_download_url": f"https://github.com/{update.REPOSITORY}"
                                                f"/releases/download/{tag}/{name}",
                        "digest": "sha256:" + "e" * 64}]}


def atom_feed():
    entries = []
    for tag, updated in ((NODE_1247, "2026-12-01T00:00:00Z"), ("v1248", "2026-12-17T00:00:00Z")):
        entries.append(f"<entry><id>tag:github.com,2026:Repository/350593334/{tag}</id>"
                       f"<updated>{updated}</updated></entry>")
    return ("<feed xmlns=\"http://www.w3.org/2005/Atom\">" + "".join(entries) + "</feed>").encode()


def stage_network(calls, *, index=None, decoy=False):
    releases = [full_release_v1248(), node_release_v1247()]
    if decoy:
        releases.append(node_release("node-v1248-" + "a" * 12, "2026-12-17T01:00:00Z"))
    staged_index = json.dumps(index or releases).encode()
    patch_bytes = (f"From {MIRROR_COMMIT} Mon Sep 17 00:00:00 2026\n"
                   "Subject: [PATCH] sanitized snapshot\n\n"
                   "Source-Commit: " + PRIVATE_SOURCE + "\n---\npatch body").encode()

    def staged_get(url, size, deadline):
        calls.append(url)
        assert "v1248" not in url.split("/releases/download/")[-1], "nothing of 1248 may be downloaded"
        if url == update.ATOM:
            return atom_feed()
        if url.endswith(".patch"):
            return patch_bytes
        raise AssertionError("unexpected network read: " + url)

    def staged_resolve_tag(tag, deadline):
        calls.append("resolve:" + tag)
        assert tag == NODE_1247, "the updater resolved a release that is not the 1247 Node release"
        return MIRROR_COMMIT

    return staged_get, staged_resolve_tag, staged_index


def test_staged_world_contains_the_bez_hands_v1248_full_release_and_no_node_v1248():
    index = [full_release_v1248(), node_release_v1247()]
    assert [entry["tag_name"] for entry in index] == ["v1248", NODE_1247]
    assert index[0]["name"] == "Bez Hands v1248"
    assert {asset["name"] for asset in index[0]["assets"]} == {
        f"bezhands-full-{platform}-{arch}.tar.gz"
        for platform in ("linux", "darwin") for arch in ("amd64", "arm64")}
    assert not any(entry["tag_name"].startswith("node-v1248") for entry in index)
    assert 'Repository/350593334/v1248' in atom_feed().decode()


def test_real_selection_stays_on_node_v1247_when_only_the_full_release_is_newer():
    calls = []
    staged_get, staged_resolve_tag, staged_index = stage_network(calls)
    release, asset, short = update.select_release([full_release_v1248(), node_release_v1247()], "amd64")
    assert release["tag_name"] == NODE_1247 and short == SOURCE_PREFIX
    deadline = time.monotonic() + 30
    with (
        patch.object(update, "get_release_index", return_value=staged_index),
        patch.object(update, "get", side_effect=staged_get),
        patch.object(update, "resolve_tag", side_effect=staged_resolve_tag),
    ):
        release, asset, source, fallback = update.select_release_with_fallback("amd64", deadline)
    assert release["tag_name"] == NODE_1247
    assert asset["name"] == "bezhands-full-linux-amd64.tar.gz"
    assert source.startswith(SOURCE_PREFIX) and fallback is False
    assert calls and all("1248" not in call.split("/releases/download/")[-1]
                         for call in calls if call.startswith("resolve:") or "download" in call)


def test_atom_and_ref_resolution_stay_on_node_v1247_with_bez_hands_v1248_in_the_feed():
    calls = []
    staged_get, _, _ = stage_network(calls)
    refs = (f"{MIRROR_COMMIT}\trefs/tags/{NODE_1247}\n"
            f"{MIRROR_COMMIT}\trefs/tags/{NODE_1247}^{{}}\n").encode()

    def staged_run(argv, **kwargs):
        assert "ls-remote" in argv, "unexpected subprocess in the selection path"
        assert not any("1248" in argument for argument in argv if argument.startswith("refs/"))
        return subprocess.CompletedProcess(argv, 0, refs, b"")

    deadline = time.monotonic() + 30
    with (
        patch.object(update, "get", side_effect=staged_get),
        patch.object(update.subprocess, "run", side_effect=staged_run),
    ):
        tag, source, version = update.latest_public_tag(deadline)
    assert tag == NODE_1247 and version == 1247
    assert source.startswith(SOURCE_PREFIX)
    assert any(call == update.ATOM for call in calls)


def test_positive_control_a_node_v1248_release_is_selected_when_it_exists():
    decoy = node_release("node-v1248-" + "a" * 12, "2026-12-17T01:00:00Z")
    calls = []
    staged_get, staged_resolve_tag, staged_index = stage_network(calls, decoy=True)
    release, asset, short = update.select_release([full_release_v1248(), node_release_v1247(), decoy], "amd64")
    assert release["tag_name"] == decoy["tag_name"]
    deadline = time.monotonic() + 30
    with (
        patch.object(update, "get_release_index", return_value=staged_index),
        patch.object(update, "get", side_effect=staged_get),
        patch.object(update, "resolve_tag",
                     side_effect=lambda tag, deadline: "a" * 12 + "b" * 28),
    ):
        release, asset, source, fallback = update.select_release_with_fallback("amd64", deadline)
    assert release["tag_name"] == decoy["tag_name"] and fallback is False


MACOS_UPDATER = "scripts/gptadmin_node_macos_autoupdate.py"


def _macos_updater():
    import importlib.util
    spec = importlib.util.spec_from_file_location("gptadmin_node_macos_autoupdate", ROOT / MACOS_UPDATER)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def test_macos_resolver_stays_on_node_v1247_against_the_same_staged_index():
    macos = _macos_updater()
    staged_index = json.dumps([full_release_v1248(), node_release_v1247()]).encode()
    with patch.object(macos, "release_index", return_value=staged_index):
        version, release, prefix, fallback = macos.select_public_release()
    assert version == 1247 and release["tag_name"] == NODE_1247
    assert prefix == SOURCE_PREFIX and fallback is False


def test_macos_resolver_atom_fallback_stays_on_node_v1247_with_bez_hands_v1248_in_the_feed():
    macos = _macos_updater()
    feed = (b'<feed xmlns="http://www.w3.org/2005/Atom">'
            b'<entry><id>tag:github.com,2026:Repository/350593334/node-v1247-' + SOURCE_PREFIX.encode()
            + b'</id><updated>2026-12-01T00:00:00Z</updated><title>GPTAdmin Node 1247</title></entry>'
            b'<entry><id>tag:github.com,2026:Repository/350593334/v1248</id>'
            b'<updated>2026-12-17T00:00:00Z</updated><title>Bez Hands v1248</title></entry></feed>')
    rate_limited = urllib.error.HTTPError(update.ATOM, 403, "rate limit exceeded", {}, io.BytesIO(
        b"rate limit exceeded"))
    with patch.object(macos, "release_index", side_effect=rate_limited), \
            patch.object(macos, "fetch", side_effect=lambda url, limit: feed):
        version, release, prefix, fallback = macos.select_public_release()
    assert version == 1247 and release["tag_name"] == NODE_1247 and fallback is True
