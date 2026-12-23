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
    name = "bezhands-full-linux-amd64.tar.gz"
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
    checksum = b"a" * 64 + b"  bezhands-full-linux-amd64.tar.gz\n"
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


def authoritative_signal(version, **changes):
    return {'version': version, 'channel': 'fleet', 'fresh_until': 110,
            'authoritative': True} | changes


@pytest.mark.parametrize('signal,expected,selected', [
    (authoritative_signal(1251), 'current', 0),
    (authoritative_signal(1253), 'update', 1),
    (None, 'unknown', 0),
    (authoritative_signal(1251, fresh_until=100), 'unknown', 0),
    (authoritative_signal(1251, channel='stable'), 'unknown', 0),
    (authoritative_signal(1251, authoritative=False), 'unknown', 0),
    (authoritative_signal(1250), 'unknown', 0),
])
def test_channel_discovery_and_selection_are_separate(signal, expected, selected):
    head = mock.Mock(return_value=signal)
    releases = [node_release(version) for version in (1253, 1251, 1252)]
    for release, version in zip(releases, (1253, 1251, 1252)):
        release.update(tag_name=f'v{version}', name=f'Bez Hands v{version}')
    select = mock.Mock(side_effect=lambda: updater.one_published_release(releases, 1251, True))
    assert updater.plan_channel_update('fleet', 1251, 100, head, select) == (
        expected, [releases[2]] if selected else None)
    head.assert_called_once_with()
    assert select.call_count == selected


def test_channel_discovery_rate_limit_defers_without_selection():
    error = urllib.error.HTTPError('https://example.test', 403, 'rate limit exceeded', {}, None)
    head = mock.Mock(side_effect=error)
    select = mock.Mock()
    assert updater.plan_channel_update('fleet', 1251, 100, head, select) == ('unknown', None)
    head.assert_called_once_with()
    select.assert_not_called()


def ordered_page(rows, **changes):
    return {'channel': 'fleet', 'snapshot': 'fixture-validated',
            'complete': True, 'more': True, 'page': 1, 'rows': rows} | changes


def ordered_row(version, **changes):
    return {'version': version, 'source': f'{version:040x}', 'tag': f'v{version}'} | changes


def test_ordered_history_stops_only_after_entire_anchor_page():
    reads = []
    def pages():
        reads.append(1)
        yield ordered_page([ordered_row(1253)])
        reads.append(2)
        yield ordered_page([ordered_row(1252), ordered_row(1251), ordered_row(1250)], page=2)
        reads.append(3)
        pytest.fail('must not fetch any older page')
    root = ordered_row(1251)
    assert updater.select_ordered_channel_successor(
        'fleet', root, head_version=1253, snapshot='fixture-validated',
        order_verified=True, pages=pages()) == ordered_row(1252)
    assert reads == [1, 2]


@pytest.mark.parametrize('bad_pages,verified', [
    ([ordered_page([ordered_row(1253), ordered_row(1250)]),
      ordered_page([ordered_row(1252), ordered_row(1251)], page=2)], False),
    ([ordered_page([ordered_row(1253), ordered_row(1250)]),
      ordered_page([ordered_row(1252), ordered_row(1251)], page=2)], True),
    ([ordered_page([ordered_row(1253), ordered_row(1252)]),
      ordered_page([ordered_row(1252), ordered_row(1251)], page=2)], True),
    ([ordered_page([ordered_row(1253), ordered_row(1251), ordered_row(1251)])], True),
    ([ordered_page([ordered_row(1253), ordered_row(1251, source='a' * 40)])], True),
    ([ordered_page([ordered_row(1253), ordered_row(1251)], complete=False)], True),
    ([ordered_page([ordered_row(1253), ordered_row(1251)], channel='stable')], True),
    ([ordered_page([ordered_row(1253), ordered_row(1251)], snapshot='different')], True),
    ([ordered_page([ordered_row(1253), ordered_row(1252)], more=True)], True),
    ([ordered_page([ordered_row(1253)]),
      ordered_page([ordered_row(1252), ordered_row(1251)], page=3)], True),
    ([ordered_page([ordered_row(1253), ordered_row(1251), ordered_row(1250, tag='node-v1250-000000000000')])], True),
])
def test_ordered_history_rejects_unproven_or_broken_boundary(bad_pages, verified):
    with pytest.raises(ValueError):
        updater.select_ordered_channel_successor(
            'fleet', ordered_row(1251), head_version=1253,
            snapshot='fixture-validated', order_verified=verified, pages=iter(bad_pages))


def shadow_inputs():
    def release(version):
        value = node_release(version)
        value.update(tag_name=f'v{version}', name=f'Bez Hands v{version}')
        value['assets'][0]['browser_download_url'] = (
            f'https://github.com/{updater.REPOSITORY}/releases/download/v{version}/'
            'bezhands-full-linux-amd64.tar.gz')
        return value
    def row(version):
        return ordered_row(version, release=release(version))
    pages = [ordered_page([row(1253)]),
             ordered_page([row(1252), row(1251), row(1250)], page=2)]
    check = mock.Mock(return_value=authoritative_signal(1253, snapshot='fixture-validated',
                                                        order_verified=True, source=row(1253)['source']))
    read = mock.Mock(side_effect=pages)
    reference = mock.Mock(return_value=(release(1252), release(1252)['assets'][0],
                                        row(1252)['source'], False))
    return check, read, reference, pages


@pytest.mark.parametrize('case,status,reason,pages_count,reference_count', [
    ('current', 'current', 'verified_head', 0, 0),
    ('same_version_wrong_source', 'deferred', 'head_unverified', 0, 0),
    ('match', 'match', 'same_successor', 2, 1),
    ('missing', 'deferred', 'successor_unavailable', 2, 0),
    ('pending', 'deferred', 'head_unverified', 0, 0),
    ('stale', 'deferred', 'head_unverified', 0, 0),
    ('unknown', 'deferred', 'head_unverified', 0, 0),
    ('wrong', 'deferred', 'head_unverified', 0, 0),
    ('403', 'deferred', 'release_index_rate_limited', 0, 0),
    ('ordered_403', 'deferred', 'release_index_rate_limited', 1, 0),
    ('reference_403', 'deferred', 'release_index_rate_limited', 2, 1),
    ('mismatch', 'deferred', 'selector_mismatch', 2, 1),
])
def test_read_only_shadow_compares_exact_successor_without_install(
        case, status, reason, pages_count, reference_count, capsys):
    check, read, reference, pages = shadow_inputs()
    if case == 'current':
        check.return_value.update(version=1251, source=ordered_row(1251)['source'])
    elif case == 'same_version_wrong_source':
        check.return_value.update(version=1251, source='b' * 40)
    elif case == 'missing':
        pages[1]['rows'][0]['release']['assets'].clear()
    elif case == 'pending':
        check.return_value = None
    elif case == 'stale':
        check.return_value['fresh_until'] = 100
    elif case == 'unknown':
        check.return_value['authoritative'] = False
    elif case == 'wrong':
        check.return_value['channel'] = 'stable'
    elif case in ('403', 'ordered_403', 'reference_403'):
        adapter = {'403': check, 'ordered_403': read, 'reference_403': reference}[case]
        adapter.side_effect = urllib.error.HTTPError(
            'https://example.test/never-log-url', 403, 'rate limit exceeded', {},
            BytesIO(b'API rate limit exceeded'))
    elif case == 'mismatch':
        reference.return_value[1]['digest'] = 'sha256:' + 'b' * 64
    forbidden = AssertionError('unexpected state, privilege check, or package download')
    with patch.object(updater, 'get', side_effect=forbidden), patch.object(updater.os, 'geteuid', side_effect=forbidden):
        updater.main(shadow={
            'channel': 'fleet', 'installed': ordered_row(1251), 'arch': 'amd64',
            'now': 100, 'probe': check, 'read_page': read, 'reference': reference,
        })
    receipt = json.loads(capsys.readouterr().out)
    assert receipt == {'mode': 'shadow', 'status': status, 'reason': reason,
                       'calls': {'probe': 1, 'ordered_pages': pages_count,
                                 'reference_selector': reference_count}, 'installed': False}
    check.assert_called_once_with('fleet')
    assert read.call_count == pages_count
    assert reference.call_count == reference_count
