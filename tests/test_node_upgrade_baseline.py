import importlib.util
from pathlib import Path

import pytest

SPEC = importlib.util.spec_from_file_location(
    "select_node_upgrade_base", Path(__file__).resolve().parents[1] / "tools/select_node_upgrade_base.py"
)
selector = importlib.util.module_from_spec(SPEC)


def release(tag, *, digest="sha256:" + "a" * 64, draft=False, prerelease=False, asset=True):
    return {"tag_name": tag, "draft": draft, "prerelease": prerelease,
            "published_at": "2026-12-17T17:02:20Z",
            "assets": [{"name": "gptadmin-node-linux-amd64.tar.gz", "digest": digest}] if asset else []}


def test_selects_single_previous_published_build_not_candidate_or_static_channel():
    SPEC.loader.exec_module(selector)
    releases = [release("node-v1247-b9d187da6f5a"), release("v1249"), release("v1248"),
                release("v1250"), release("v1251"), release("v1299", prerelease=True)]
    assert selector.previous_release(releases, 1250) == ("v1249", "a" * 64)
    assert selector.previous_release(releases, 1249) == ("v1248", "a" * 64)
    assert selector.previous_release(releases, 1252) == ("v1251", "a" * 64)


def test_deduplicates_channels_ignores_drafts_and_requires_digest_for_selected_version():
    SPEC.loader.exec_module(selector)
    releases = [release("v1249", asset=False), release("node-v1249-b9d187da6f5a"),
                release("v1248"), release("v1250", draft=True)]
    assert selector.previous_release(releases, 1251)[0] == "node-v1249-b9d187da6f5a"
    assert selector.previous_release(releases, 1250)[0] == "node-v1249-b9d187da6f5a"
    releases.append(release("v1249", digest=None))
    with pytest.raises(ValueError, match="digest"):
        selector.previous_release(releases, 1250)
    with pytest.raises(ValueError, match="previous"):
        selector.previous_release(releases, 1248)


def test_dev_build_upgrades_from_the_newest_published_release_below_it():
    SPEC.loader.exec_module(selector)
    old, new = release('v1275'), release('v1276')
    assert selector.previous_release([old, release('v1277-dev.1-' + 'a' * 12, prerelease=True)], 1277)[0] == 'v1275'
    new['assets'][0]['name'] = 'bezhands-full-linux-amd64.tar.gz'
    assert selector.previous_release([old, new], 1276)[0] == 'v1275'
    assert selector.previous_release([old, new], 1277)[0] == 'v1276'
    with pytest.raises(ValueError, match='previous'):
        selector.previous_release([old, release('v1276', asset=False)], 1277)
