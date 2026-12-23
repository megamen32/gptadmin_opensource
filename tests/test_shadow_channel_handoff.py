"""Both publisher scopes through a durable disposable Git reader into updater shadow."""
import hashlib
import subprocess
from unittest.mock import Mock

import pytest

from tools import release_channel_head
from local_channel_head_fixture import LocalHeadStore
from scripts import gptadmin_node_autoupdate as updater


@pytest.mark.parametrize('channel', ('stable', 'fleet'))
def test_publisher_pointer_and_shadow_use_exact_ordered_assets(tmp_path, channel):
    repo = tmp_path / 'fixture.git'
    subprocess.run(['git', 'init', '--bare', '-q', str(repo)], check=True)
    store = LocalHeadStore(repo)
    authority = release_channel_head.Producer(store, now=lambda: 100, validity_seconds=30)
    project = release_channel_head.REPOSITORY
    asset = tmp_path / 'bezhands-full-linux-amd64.tar.gz'
    native = {}
    for version in (1250, 1251, 1252, 1253):
        source = f'{version:040x}'
        tag = f'v{version}' if channel == 'fleet' else f'node-v{version}-{source[:12]}'
        pending = authority.begin(project, channel, version, tag, source)
        assert store.probe_head(project, channel, 100) is None
        asset.write_bytes(f'generated native contents {version}'.encode())
        metadata = {'name': asset.name, 'size': asset.stat().st_size,
                    'digest': 'sha256:' + hashlib.sha256(asset.read_bytes()).hexdigest()}
        receipt = {'tag_name': tag, 'draft': False, 'prerelease': False,
                   'published_at': '2026-01-01T00:00:00Z', 'assets': [metadata]}
        authority.confirm(pending, receipt, [asset], lambda observed, _: observed == metadata)
        metadata['browser_download_url'] = f'https://github.com/{project}/releases/download/{tag}/{asset.name}'
        native[version] = ({'tag_name': tag}, metadata, source, False)
    reads = []
    git = store._git

    def counted(*args, **kwargs):
        if args[0] == 'show':
            reads.append(args[1].split(':')[1])
        return git(*args, **kwargs)
    store._git = counted
    reference = Mock(return_value=native[1252])

    def shadow(version, clock=100, override_probe=None):
        return updater.shadow_update_selection(
            channel=channel, installed={'version': version, 'source': native[version][2]},
            arch='amd64', now=clock,
            probe=override_probe or (lambda ch: store.probe_head(project, ch, clock)),
            read_page=lambda ch, snap, n: store.read_ordered_page(project, ch, snap, n),
            reference=reference)

    assert shadow(1253)['status'] == 'current'
    assert reads == ['head.json']
    reference.assert_not_called()
    reads.clear()
    assert shadow(1251)['status'] == 'match'
    assert reads == ['head.json', 'ordered-1.json', 'ordered-2.json', 'ordered-3.json']
    reference.assert_called_once()
    assert shadow(1253, 130)['reason'] == 'head_unverified'
    reference.return_value = native[1253]
    assert shadow(1251)['reason'] == 'selector_mismatch'
    opposite = 'fleet' if channel == 'stable' else 'stable'
    assert store.probe_head(project, opposite, 100) is None
    limited = Mock(side_effect=updater.ReleaseIndexDeferred('20'))
    assert shadow(1251, override_probe=limited)['reason'] == 'release_index_rate_limited'
