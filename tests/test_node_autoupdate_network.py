"""Narrow unit checks for bounded release-index reads; no runtime update claims."""
import http.client
import json
import subprocess
import unittest
import time
import urllib.error
from io import BytesIO
from unittest import mock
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


class _PatchResponse(BytesIO):
    status = 200

    def __init__(self, value):
        super().__init__(value)
        self.bytes_read = 0

    def read(self, size=-1):
        value = super().read(size)
        self.bytes_read += len(value)
        return value


class PublicMirrorResponseBudgetTests(unittest.TestCase):
    mirror = '55dfb9ee2107d6433fd4fe01afd9451430bdf9d9'
    source = 'ba125768c82b2ae200eb38e9e3493f3cc36c227a'
    budget = 256 * 1024

    def patch_bytes(self, total):
        header = (
            'From ' + self.mirror + ' Mon Sep 17 00:00:00 2001\n'
            'Subject: public snapshot\n\n'
            'Source-Commit: ' + self.source + '\n---\n'
        ).encode()
        return header + b'x' * (total - len(header))

    def git_metadata(self, message=None):
        if message is None:
            message = 'public snapshot\n\nSource-Commit: ' + self.source + '\n'
        return ('tree ' + '0' * 40 + '\n\n' + message).encode()

    def git_result(self, metadata):
        def result(argv, **kwargs):
            if argv[1] == 'init':
                return subprocess.CompletedProcess(argv, 0, b'', b'')
            if 'fetch' in argv:
                self.assertEqual(argv[-3:], ['--depth=1', updater.GIT_REPOSITORY, self.mirror])
                self.assertEqual(kwargs['env']['GIT_ALLOW_PROTOCOL'], 'https')
                return subprocess.CompletedProcess(argv, 0, b'', b'')
            self.assertEqual(argv[-3:], ['cat-file', 'commit', self.mirror])
            self.assertLessEqual(kwargs['timeout'], 20)
            return subprocess.CompletedProcess(argv, 0, metadata, b'')
        return result

    def test_oversized_patch_uses_bounded_git_metadata(self):
        response = _PatchResponse(self.patch_bytes(self.budget + 1))
        opener = mock.Mock()
        opener.open.return_value = response
        deadline = time.monotonic() + 30
        fallback = updater._source_from_public_mirror_git
        with mock.patch.object(updater.urllib.request, 'build_opener', return_value=opener), \
                mock.patch.object(updater.subprocess, 'run', side_effect=self.git_result(self.git_metadata())) as git, \
                mock.patch.object(updater, '_source_from_public_mirror_git', wraps=fallback) as used:
            self.assertEqual(
                updater.source_from_public_mirror(self.mirror, self.mirror[:12], deadline),
                self.mirror,
            )
        used.assert_called_once_with(self.mirror, self.mirror[:12], deadline)
        self.assertEqual(git.call_count, 3)
        self.assertEqual(response.bytes_read, self.budget + 1)

    def test_exact_budget_patch_retains_http_validation(self):
        response = _PatchResponse(self.patch_bytes(self.budget))
        opener = mock.Mock()
        opener.open.return_value = response
        with mock.patch.object(updater.urllib.request, 'build_opener', return_value=opener), \
                mock.patch.object(updater, '_source_from_public_mirror_git') as fallback:
            self.assertEqual(
                updater.source_from_public_mirror(self.mirror, self.mirror[:12], time.monotonic() + 30),
                self.mirror,
            )
        fallback.assert_not_called()
        self.assertEqual(response.bytes_read, self.budget)

    def test_oversized_patch_still_requires_valid_git_provenance(self):
        response = _PatchResponse(self.patch_bytes(self.budget + 1))
        opener = mock.Mock()
        opener.open.return_value = response
        invalid = self.git_metadata('snapshot without a Source-Commit trailer\n')
        with mock.patch.object(updater.urllib.request, 'build_opener', return_value=opener), \
                mock.patch.object(updater.subprocess, 'run', side_effect=self.git_result(invalid)):
            with self.assertRaisesRegex(ValueError, 'Source-Commit trailer'):
                updater.source_from_public_mirror(self.mirror, self.mirror[:12], time.monotonic() + 30)

    def test_unrelated_value_error_does_not_select_fallback(self):
        # Matching text is not authority to replace another validation failure.
        error = ValueError('public Node response exceeds byte budget')
        with mock.patch.object(updater, 'get', side_effect=error), \
                mock.patch.object(updater, '_source_from_public_mirror_git') as fallback:
            with self.assertRaises(ValueError) as caught:
                updater.source_from_public_mirror(self.mirror, self.mirror[:12], time.monotonic() + 30)
        self.assertIs(caught.exception, error)
        fallback.assert_not_called()

    def test_invalid_small_patch_does_not_select_fallback(self):
        with mock.patch.object(updater, 'get', return_value=b'invalid patch without a boundary'), \
                mock.patch.object(updater, '_source_from_public_mirror_git') as fallback:
            with self.assertRaisesRegex(ValueError, 'message boundary'):
                updater.source_from_public_mirror(self.mirror, self.mirror[:12], time.monotonic() + 30)
        fallback.assert_not_called()

    def test_existing_http403_fallback_is_preserved(self):
        error = urllib.error.HTTPError('https://github.com/', 403, 'Forbidden', {}, BytesIO())
        with mock.patch.object(updater, 'get', side_effect=error), \
                mock.patch.object(updater.subprocess, 'run', side_effect=self.git_result(self.git_metadata())):
            self.assertEqual(
                updater.source_from_public_mirror(self.mirror, self.mirror[:12], time.monotonic() + 30),
                self.mirror,
            )

    def test_other_http_failure_remains_terminal(self):
        error = urllib.error.HTTPError('https://github.com/', 404, 'Not found', {}, BytesIO())
        with mock.patch.object(updater, 'get', side_effect=error), \
                mock.patch.object(updater, '_source_from_public_mirror_git') as fallback:
            with self.assertRaises(urllib.error.HTTPError) as caught:
                updater.source_from_public_mirror(self.mirror, self.mirror[:12], time.monotonic() + 30)
        self.assertIs(caught.exception, error)
        fallback.assert_not_called()

    def test_expired_deadline_does_not_select_fallback(self):
        with mock.patch.object(updater, '_source_from_public_mirror_git') as fallback:
            with self.assertRaisesRegex(RuntimeError, 'deadline'):
                updater.source_from_public_mirror(self.mirror, self.mirror[:12], time.monotonic() - 1)
        fallback.assert_not_called()
