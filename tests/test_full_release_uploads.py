"""Local publisher orchestration tests; these never publish a GitHub release."""
from collections import Counter
import json
from pathlib import Path
import threading
import time

import pytest

from node_assets_fixture import stage_node_assets
from tools import publish_full_release as release


SOURCE = "a" * 40
PRIVATE = "b" * 40


def publisher_fixture(monkeypatch, tmp_path: Path, *, upload_hook=None, reject_recheck=False):
    assets = [tmp_path / f"asset-{i:02d}.bin" for i in range(18)]
    for index, path in enumerate(assets):
        path.write_bytes(f"verified package {index}\n".encode())
    node_assets = stage_node_assets(tmp_path, source=SOURCE)
    state = {"calls": [], "attempts": Counter(), "remote": {}, "checks": 0}
    lock = threading.Lock()

    monkeypatch.setattr(release, "checked_assets", lambda *args: assets)
    monkeypatch.setattr(release, "latest_release_tag", lambda *args: "v1077")
    monkeypatch.setattr(release.node, "tag_commit", lambda *args, **kwargs: None)
    monkeypatch.setattr(release.node, "verify_tag", lambda *args: None)

    def verify(*_args, **kwargs):
        with lock:
            state["checks"] += 1
            count = state["checks"]
            uploaded = len(state["remote"])
        if count == 2:
            assert uploaded == len(assets), "publication recheck ran before uploads settled"
            if reject_recheck:
                raise ValueError("public main changed during upload")

    monkeypatch.setattr(release, "verify_ci_and_node", verify)

    def gh(*args):
        endpoint = args[1]
        method = args[args.index("--method") + 1] if "--method" in args else "GET"
        with lock:
            state["calls"].append((endpoint, method, args))
        if endpoint.endswith("/git/refs") and method == "POST":
            return b"{}"
        if endpoint.endswith("/releases?per_page=100") and method == "GET":
            return b""
        if endpoint.endswith("/releases") and method == "POST":
            assert "draft=true" in args and "make_latest=false" in args
            state["name"] = next(value[5:] for value in args
                                 if isinstance(value, str) and value.startswith("name="))
            return json.dumps({"id": 27, "tag_name": "v1078", "draft": True,
                               "name": state["name"]}).encode()
        if endpoint.startswith("https://uploads.github.com/"):
            path = Path(args[args.index("--input") + 1])
            with lock:
                state["attempts"][path.name] += 1
            asset = {"name": path.name, "size": path.stat().st_size,
                     "digest": "sha256:" + release.node.digest(path)}
            if upload_hook:
                asset = upload_hook(path, asset)
            with lock:
                state["remote"][path.name] = asset
            return json.dumps(asset).encode()
        if endpoint.endswith("/releases/27") and method == "PATCH":
            assert "draft=false" in args and "make_latest=false" in args
            with lock:
                assert state["checks"] == 2
                remote = list(state["remote"].values())
            return json.dumps({"id": 27, "tag_name": "v1078", "draft": False,
                               "name": state["name"], "assets": remote}).encode()
        raise AssertionError((endpoint, method))

    monkeypatch.setattr(release.node, "gh", gh)
    return [*assets, *node_assets], state


def publish(tmp_path, **kwargs):
    release.publish(tmp_path, SOURCE, PRIVATE, 1078, 123, tmp_path, **kwargs)


def assert_draft_retained(state):
    assert not any(method == "PATCH" for _, method, _ in state["calls"])
    assert sum(endpoint.endswith("/git/refs") and method == "POST"
               for endpoint, method, _ in state["calls"]) == 1
    assert sum(endpoint.endswith("/releases") and method == "POST"
               for endpoint, method, _ in state["calls"]) == 1
    assert all(count == 1 for count in state["attempts"].values())


def test_uploads_overlap_with_at_most_four_in_flight(monkeypatch, tmp_path):
    barrier = threading.Barrier(4, timeout=3)
    lock = threading.Lock()
    active = started = peak = 0

    def upload_hook(_path, asset):
        nonlocal active, started, peak
        with lock:
            started += 1
            sequence = started
            active += 1
            peak = max(active, peak)
        try:
            if sequence <= 4:
                barrier.wait()
            # Keep the bounded calls overlapping long enough to observe their peak.
            time.sleep(.02)
            return asset
        finally:
            with lock:
                active -= 1

    assets, state = publisher_fixture(monkeypatch, tmp_path, upload_hook=upload_hook)
    publish(tmp_path)
    assert peak == 4
    assert state["attempts"] == Counter({path.name: 1 for path in assets})
    assert state["checks"] == 2
    assert sum(method == "PATCH" for _, method, _ in state["calls"]) == 1


def test_upload_failure_retains_draft_without_publication_or_retry(monkeypatch, tmp_path):
    def upload_hook(path, asset):
        if path.name == "asset-00.bin":
            raise RuntimeError("upload outcome unknown")
        return asset

    _, state = publisher_fixture(monkeypatch, tmp_path, upload_hook=upload_hook)
    with pytest.raises(RuntimeError, match="upload outcome unknown"):
        publish(tmp_path)
    assert_draft_retained(state)
    assert state["checks"] == 1
    assert state["attempts"]["asset-00.bin"] == 1


@pytest.mark.parametrize("field,value", [("name", "wrong-name.bin"),
                                        ("size", -1), ("digest", "sha256:" + "0" * 64)])
def test_invalid_upload_receipt_never_publishes(monkeypatch, tmp_path, field, value):
    def upload_hook(path, asset):
        if path.name == "asset-00.bin":
            asset[field] = value
        return asset

    _, state = publisher_fixture(monkeypatch, tmp_path, upload_hook=upload_hook)
    with pytest.raises(ValueError, match="uploaded asset"):
        publish(tmp_path)
    assert_draft_retained(state)


def test_changed_source_after_parallel_uploads_retains_draft(monkeypatch, tmp_path):
    assets, state = publisher_fixture(monkeypatch, tmp_path, reject_recheck=True)
    with pytest.raises(ValueError, match="public main changed"):
        publish(tmp_path)
    assert_draft_retained(state)
    assert state["checks"] == 2
    assert state["attempts"] == Counter({path.name: 1 for path in assets})


def _create_args(state):
    return next(args for endpoint, method, args in state["calls"]
                if endpoint.endswith("/releases") and method == "POST")


def _field(args, key):
    return next(value[len(key) + 1:] for value in args
                if isinstance(value, str) and value.startswith(key + "="))


def test_release_is_named_bez_hands_from_creation(monkeypatch, tmp_path):
    _, state = publisher_fixture(monkeypatch, tmp_path)
    publish(tmp_path)
    assert _field(_create_args(state), "name") == "Bez Hands v1078"
    assert not any(value == "GPTAdmin v1078" for value in _create_args(state))


def test_release_keeps_its_created_name_through_the_final_readback(monkeypatch, tmp_path):
    _, state = publisher_fixture(monkeypatch, tmp_path)
    stub = release.node.gh
    def renamed_gh(*args):
        result = stub(*args)
        if args[1].endswith("/releases/27"):
            value = json.loads(result)
            value["name"] = "GPTAdmin v1078"
            return json.dumps(value).encode()
        return result
    monkeypatch.setattr(release.node, "gh", renamed_gh)
    with pytest.raises(ValueError, match="asset closure"):
        publish(tmp_path)


def test_release_body_omits_old_suspension_and_names_the_full_release_as_the_node_source(monkeypatch, tmp_path):
    _, state = publisher_fixture(monkeypatch, tmp_path)
    publish(tmp_path, node_release="withheld")
    body = _field(_create_args(state), "body")
    assert "discovery of 1.2.4.7 are suspended" not in body
    assert "Supported install and update route:" not in body
    assert "Node packages ship inside this full release; there is no node-v1078 release for it." in body


def test_previous_latest_release_must_survive_publication(monkeypatch, tmp_path):
    reads = []

    def counting_latest(repository):
        reads.append(repository)
        return "v1077"

    _, state = publisher_fixture(monkeypatch, tmp_path)
    monkeypatch.setattr(release, "latest_release_tag", counting_latest)
    publish(tmp_path)
    assert len(reads) == 2

    flips = {"count": 0}
    def flipped_latest(repository):
        flips["count"] += 1
        return "v1077" if flips["count"] == 1 else "v1078"

    _, state = publisher_fixture(monkeypatch, tmp_path)
    monkeypatch.setattr(release, "latest_release_tag", flipped_latest)
    # The readback refuses to bless a moved latest pointer; make_latest=false
    # was requested on both mutations, which the fixture asserts.
    with pytest.raises(ValueError, match="latest"):
        publish(tmp_path)
    assert any("make_latest=false" in args for _, _, args in state["calls"])


def test_release_body_uses_only_exact_checked_changelog_section():
    changes = "# Changelog\n\n## [1.2.5.1] — не выпущен\n\n- Fix the new update path.\n\n### Compatibility\n- Kept.\n\n## [1.2.5.0]\n\n- Older note.\n"
    body = release.format_release_body(changes, "a" * 40, "b" * 40, 1251, 123, "withheld", "")
    assert body.startswith("- Fix the new update path.\n")
    assert "### Compatibility" in body
    assert "Older note" not in body and "1.2.4.7" not in body
    assert body.splitlines().count("Node packages ship inside this full release; there is no node-v1251 release for it.") == 1
    assert body.splitlines().count("Public CI run: 123") == 1
    assert body.splitlines().count("Source-Commit: " + "b" * 40) == 1


@pytest.mark.parametrize("changes", [
    "## [1.2.5.0]\n- wrong version\n",
    "## [1.2.5.1]\n\n## [1.2.5.0]\n- wrong section\n",
    "## [1.2.5.1]\n- one\n## [1.2.5.1]\n- two\n",
    "## [1.2.5.1]\nPublic CI run: 7\n",
])
def test_release_body_rejects_missing_ambiguous_or_forged_notes(changes):
    with pytest.raises(ValueError):
        release.format_release_body(changes, "a" * 40, "b" * 40, 1251, 123, "withheld", "")
