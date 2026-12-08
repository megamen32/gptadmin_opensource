"""Narrow unit checks for bounded release-index reads; no runtime update claims."""
import http.client
import json
import time
import urllib.error
from io import BytesIO
from unittest.mock import patch
from urllib.parse import parse_qs, urlsplit

import pytest
from scripts import gptadmin_node_autoupdate as updater


def page_args(url):
    query = parse_qs(urlsplit(url).query)
    return int(query["per_page"][0]), int(query.get("page", ["1"])[0])


def node_release(version):
    tag = f"node-v{version}-{version:012x}"
    name = "gptadmin-node-linux-amd64.tar.gz"
    return {
        "tag_name": tag, "published_at": "2026-12-08T00:00:00Z",
        "draft": False, "prerelease": False,
        "assets": [{
            "name": name, "size": 100, "digest": "sha256:" + "a" * 64,
            "browser_download_url": (
                f"https://github.com/{updater.REPOSITORY}/releases/download/{tag}/{name}"
            ),
        }],
    }


def test_truncated_release_index_is_retried_in_full():
    deadline = time.monotonic() + 10
    with patch.object(updater, "get", side_effect=[http.client.IncompleteRead(b"partial", 1), b"[]"]) as get:
        assert updater.get_release_index(deadline) == b"[]"
    assert get.call_count == 2
    assert all(page_args(call.args[0]) == (20, 1) for call in get.call_args_list)
    assert all(call.args[1:] == (2 * 1024**2, deadline) for call in get.call_args_list)


def test_second_truncated_index_fails_closed():
    with patch.object(updater, "get", side_effect=http.client.IncompleteRead(b"partial", 1)) as get:
        with pytest.raises(http.client.IncompleteRead):
            updater.get_release_index(time.monotonic() + 10)
    assert get.call_count == 2


def test_large_release_index_is_paged_without_losing_newest_node():
    rows = [{"tag_name": f"v{i}", "body": "x" * 32768} for i in range(100)]
    rows[0].update(node_release(1203))
    rows[98].update(node_release(1205))
    assert len(json.dumps(rows).encode()) > 2 * 1024**2
    deadline = time.monotonic() + 10
    requests = []

    def read(url, maximum, received_deadline):
        size, page = page_args(url)
        body = json.dumps(rows[(page - 1) * size:page * size]).encode()
        requests.append((size, page, maximum, received_deadline))
        if len(body) > maximum:
            raise ValueError("public Node response exceeds byte budget")
        return body

    with patch.object(updater, "get", side_effect=read):
        index = json.loads(updater.get_release_index(deadline))
    assert index == rows
    release, _, _ = updater.select_release(index, "amd64")
    assert release["tag_name"] == node_release(1205)["tag_name"]
    assert requests == [(20, page, 2 * 1024**2, deadline) for page in range(1, 6)]


def test_release_index_stops_after_short_page():
    first = [{"tag_name": f"v{i}"} for i in range(20)]
    last = [node_release(1205)]
    with patch.object(updater, "get", side_effect=[
        json.dumps(first).encode(), json.dumps(last).encode(),
    ]) as get:
        assert json.loads(updater.get_release_index(time.monotonic() + 10)) == first + last
    assert [page_args(call.args[0]) for call in get.call_args_list] == [(20, 1), (20, 2)]


def test_truncated_later_page_retries_only_that_page():
    first = [{"tag_name": f"v{i}"} for i in range(20)]
    last = [node_release(1205)]
    deadline = time.monotonic() + 10
    with patch.object(updater, "get", side_effect=[
        json.dumps(first).encode(), http.client.IncompleteRead(b"partial", 1),
        json.dumps(last).encode(),
    ]) as get:
        assert json.loads(updater.get_release_index(deadline)) == first + last
    assert [page_args(call.args[0]) for call in get.call_args_list] == [(20, 1), (20, 2), (20, 2)]
    assert all(call.args[2] == deadline for call in get.call_args_list)


@pytest.mark.parametrize("bad_page", [b"{", b'{"error":"unexpected"}', b"[null]", json.dumps([{}] * 21).encode()])
def test_malformed_later_page_fails_without_partial_selection(bad_page):
    first = json.dumps([node_release(1203)] * 20).encode()
    with patch.object(updater, "get", side_effect=[first, bad_page]), \
            patch.object(updater, "resolve_tag") as resolve, \
            patch.object(updater, "latest_public_tag") as fallback:
        with pytest.raises(ValueError):
            updater.select_release_with_fallback("amd64", time.monotonic() + 10)
    resolve.assert_not_called()
    fallback.assert_not_called()


def test_release_index_enforces_aggregate_body_budget():
    first = json.dumps([{}] * 20).encode()
    with patch.object(updater, "MAX_RELEASE_INDEX_BYTES", len(first) + 1, create=True), \
            patch.object(updater, "get", side_effect=[first, b"[]"]):
        with pytest.raises(ValueError, match="byte budget"):
            updater.get_release_index(time.monotonic() + 10)


def test_rate_limit_on_later_page_uses_verified_fallback_not_partial_index():
    first = json.dumps([node_release(1203)] * 20).encode()
    error = urllib.error.HTTPError(
        updater.API, 403, "rate limit exceeded", {}, BytesIO(b"API rate limit exceeded")
    )
    tag = node_release(1205)["tag_name"]
    source = f"{1205:012x}" + "b" * 28
    checksum = b"a" * 64 + b"  gptadmin-node-linux-amd64.tar.gz\n"
    with patch.object(updater, "get", side_effect=[first, error, checksum]), \
            patch.object(updater, "latest_public_tag", return_value=(tag, source, 1205)), \
            patch.object(updater, "resolve_tag") as resolve:
        release, _, selected, fallback = updater.select_release_with_fallback(
            "amd64", time.monotonic() + 10
        )
    assert release["tag_name"] == tag
    assert selected == source
    assert fallback is True
    resolve.assert_not_called()
