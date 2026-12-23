"""Desktop installer publication contracts. All assets and API responses are local."""
from pathlib import Path
import hashlib
import json

import pytest

from tools import publish_full_release as release
from tools import wait_ci_release as wait
from tools import verify_desktop_installers as desktop

SOURCE = "a" * 40
VERSION = 1275
ATTEMPT = 2


def test_wait_requires_both_native_artifacts_from_the_exact_attempt():
    identity = wait.Identity(wait.PUBLIC_REPOSITORY, 123, SOURCE, 456, ATTEMPT)
    names = identity.artifact_names()
    assert names[f"native-windows-{SOURCE}-attempt-{ATTEMPT}"] == "desktop"
    assert names[f"native-macos-{SOURCE}-attempt-{ATTEMPT}"] == "desktop"


def test_new_release_requires_desktop_assets_before_network(monkeypatch, tmp_path: Path):
    monkeypatch.setattr(release, "checked_assets", lambda *args: [])
    def unexpected_network(*args, **kwargs):
        raise AssertionError("publisher reached GitHub without desktop artifacts")
    monkeypatch.setattr(release, "verify_ci_and_node", unexpected_network)
    with pytest.raises(ValueError, match="desktop"):
        release.publish(tmp_path, SOURCE, "b" * 40, VERSION, 456, tmp_path,
                        ci_artifact_attempt=ATTEMPT)



def native_payloads(root: Path, *, mac_ready=False, attempt=ATTEMPT):
    root.mkdir()
    folders = {}
    for platform in ("windows", "macos"):
        folder = root / f"native-{platform}-{SOURCE}-attempt-{attempt}"
        folder.mkdir()
        folders[platform] = folder
        name = (desktop.WINDOWS_EXE if platform == "windows" else
                desktop.MACOS_DMG if mac_ready else desktop.MACOS_CANDIDATE)
        data = ("local contract fixture for " + name).encode()
        (folder / name).write_bytes(data)
        common = {"source_commit": SOURCE, "build_version": VERSION,
                  "bytes": len(data), "sha256": hashlib.sha256(data).hexdigest()}
        if platform == "windows":
            metadata = dict(common, format="gptadmin.native-installer/v1",
                            platform="windows", version=f"1.0.{VERSION}.0")
            metadata_name = name + ".build.json"
        else:
            metadata = dict(common, schema="gptadmin.macos-installer/v1",
                            version=f"1.0.{VERSION}", architectures=["arm64", "x86_64"],
                            artifact=name, release_ready=mac_ready,
                            signing="developer-id" if mac_ready else "ad-hoc-candidate",
                            notarization={"status": "not-submitted"}, stapled=False)
            if mac_ready:
                metadata.update(notarization={"status": "Accepted"}, stapled=True)
            metadata_name = "build-result.json"
        (folder / metadata_name).write_text(json.dumps(metadata))
        (folder / (name + ".sha256")).write_text(common["sha256"] + "  " + name + "\n")
    return folders


@pytest.mark.parametrize("ready", [False, True])
def test_exact_native_payloads_publish_windows_and_only_gated_macos(tmp_path, ready):
    root = tmp_path / "native"
    native_payloads(root, mac_ready=ready)
    manifest, paths = desktop.verify_desktop_installers(root, SOURCE, VERSION, attempt=ATTEMPT)
    assert manifest["source_commit"] == SOURCE and manifest["build_version"] == VERSION
    assert manifest["installers"]["windows"]["status"] == "ready"
    assert manifest["installers"]["macos"]["status"] == ("ready" if ready else "ad-hoc")
    assert {path.name for path in paths} == {
        desktop.WINDOWS_EXE, desktop.WINDOWS_EXE + ".sha256", desktop.WINDOWS_EXE + ".build.json",
    } | ({desktop.MACOS_DMG, desktop.MACOS_DMG + ".sha256", "build-result.json"} if ready else {'bezhands-macos.dmg', 'bezhands-macos.dmg.sha256'})
    if not ready:
        assert manifest["installers"]["macos"]["artifact"] == 'bezhands-macos.dmg'


@pytest.mark.parametrize("fault", [
    "source", "version", "product_version", "hash", "size", "sidecar", "extra",
    "missing", "symlink", "old_attempt", "mixed_attempts", "duplicate_platform",
    "missing_notarization", "not_accepted", "not_stapled", "ad_hoc_release",
])
def test_native_payload_faults_fail_closed(tmp_path, fault):
    root = tmp_path / "native"
    folders = native_payloads(root, mac_ready=True)
    windows = folders["windows"]
    win_meta = windows / (desktop.WINDOWS_EXE + ".build.json")
    mac_meta = folders["macos"] / "build-result.json"
    path = mac_meta if fault in {"missing_notarization", "not_accepted", "not_stapled", "ad_hoc_release"} else win_meta
    meta = json.loads(path.read_text())
    if fault == "source": meta["source_commit"] = "b" * 40
    elif fault == "version": meta["build_version"] -= 1
    elif fault == "product_version": meta["version"] = "1.0.0.0"
    elif fault == "hash": (windows / desktop.WINDOWS_EXE).write_bytes(b"corrupted")
    elif fault == "size": meta["bytes"] += 1
    elif fault == "sidecar": (windows / (desktop.WINDOWS_EXE + ".sha256")).write_text("wrong")
    elif fault == "extra": (windows / "unexpected.exe").write_bytes(b"unreviewed")
    elif fault == "missing": (windows / desktop.WINDOWS_EXE).unlink()
    elif fault == "symlink":
        binary = windows / desktop.WINDOWS_EXE
        elsewhere = tmp_path / "elsewhere.exe"
        binary.rename(elsewhere)
        binary.symlink_to(elsewhere)
    elif fault == "old_attempt":
        for platform, folder in folders.items():
            folder.rename(root / f"native-{platform}-{SOURCE}-attempt-1")
    elif fault == "mixed_attempts":
        folders["macos"].rename(root / f"native-macos-{SOURCE}-attempt-1")
    elif fault == "duplicate_platform":
        folders["macos"].rename(root / f"native-windows-{SOURCE}-attempt-1")
    elif fault == "missing_notarization": meta.pop("notarization")
    elif fault == "not_accepted": meta["notarization"]["status"] = "Rejected"
    elif fault == "not_stapled": meta["stapled"] = False
    elif fault == "ad_hoc_release": meta["signing"] = "ad-hoc-candidate"
    if path.exists():
        path.write_text(json.dumps(meta))
    with pytest.raises(ValueError):
        desktop.verify_desktop_installers(root, SOURCE, VERSION, attempt=ATTEMPT)


def ci_state():
    run = {"name": "Public Product CI", "head_sha": SOURCE, "path": ".github/workflows/public-ci.yml",
           "event": "push", "head_branch": "main", "status": "completed",
           "conclusion": "success", "run_attempt": ATTEMPT}
    jobs = [{"name": f"Release bundles ({pair})", "run_id": 456, "status": "completed",
             "conclusion": "success", "steps": [], "run_attempt": ATTEMPT, "head_sha": SOURCE}
            for pair in release.CI_RELEASE_PAIRS]
    jobs[0]["steps"] = [{"name": release.CI_RELEASE_LIFECYCLE, "status": "completed", "conclusion": "success"}]
    for name in (*release.CI_NODE_RUNTIME_JOB_NAMES, "Public product CI gate"):
        names = release.CI_NODE_RUNTIME_STEPS if name != "Public product CI gate" else (release.CI_NODE_ATTESTATION_STEP,)
        jobs.append({"name": name, "run_id": 456, "status": "completed", "conclusion": "success",
                     "run_attempt": ATTEMPT, "head_sha": SOURCE,
                     "steps": [{"name": step, "status": "completed", "conclusion": "success"} for step in names]})
    jobs.extend({"name": name, "run_id": 456, "status": "completed", "conclusion": "success",
                 "run_attempt": ATTEMPT, "head_sha": SOURCE}
                for name in desktop.DESKTOP_JOB_NAMES)
    return {"run": run, "jobs": jobs}


@pytest.mark.parametrize("fault", [None, "missing", "failed", "skipped", "duplicate", "foreign_run", "foreign_attempt", "foreign_source", "wrong_parent"])
def test_new_release_requires_both_exact_reusable_desktop_jobs(fault):
    state = ci_state()
    if fault == "missing": state["jobs"].pop()
    elif fault in {"failed", "skipped"}: state["jobs"][-1]["conclusion"] = "failure" if fault == "failed" else "skipped"
    elif fault == "duplicate": state["jobs"].append(dict(state["jobs"][-1]))
    elif fault == "foreign_run": state["jobs"][-1]["run_id"] += 1
    elif fault == "foreign_attempt": state["jobs"][-1]["run_attempt"] += 1
    elif fault == "foreign_source": state["jobs"][-1]["head_sha"] = "0" * 40
    elif fault == "wrong_parent": state["jobs"][-1]["name"] = "Untrusted / macOS native installer"
    if fault:
        with pytest.raises(ValueError, match="exact desktop installer job"):
            release.verify_ci_release_artifacts(release.REPOSITORY, SOURCE, 456, ATTEMPT,
                                                version=VERSION, _state=state)
    else:
        release.verify_ci_release_artifacts(release.REPOSITORY, SOURCE, 456, ATTEMPT,
                                            version=VERSION, _state=state)


@pytest.mark.parametrize("mac_ready", [False, True])
def test_publisher_uploads_exact_native_set_with_signing_status(monkeypatch, tmp_path, mac_ready):
    monkeypatch.setattr(release, 'read_checked_changelog', lambda _: f'## [{VERSION}]\nDesktop release')
    from node_assets_fixture import stage_node_assets
    native = tmp_path / "native"
    native_payloads(native, mac_ready=mac_ready)
    runtime = tmp_path / "build"
    runtime.mkdir()
    node_paths = stage_node_assets(tmp_path, source=SOURCE)
    (runtime / "gptadmin-release-matrix.json").write_bytes(
        (tmp_path / "gptadmin-release-matrix.json").read_bytes())
    archive = runtime / "runtime-fixture.tar.gz"
    archive.write_bytes(b"runtime archive independently checked by existing guards")
    monkeypatch.setattr(release, "checked_assets", lambda *args: [archive])
    monkeypatch.setattr(release, "verify_ci_and_node", lambda *args, **kwargs: ci_state())
    monkeypatch.setattr(release, "latest_release_tag", lambda *args: "v1180")
    monkeypatch.setattr(release.node, "tag_commit", lambda *args, **kwargs: None)
    monkeypatch.setattr(release.node, "verify_tag", lambda *args: None)
    uploaded, calls, created = {}, [], {}
    def gh(*args):
        endpoint = args[1]
        method = args[args.index("--method") + 1] if "--method" in args else "GET"
        calls.append((endpoint, method))
        if endpoint.endswith("/releases?per_page=100"): return b"v1180"
        if endpoint.endswith("/git/refs") and method == "POST": return b"{}"
        if endpoint.endswith("/releases") and method == "POST":
            created['body'] = next(v[5:] for v in args if isinstance(v, str) and v.startswith('body='))
            created["name"] = next(value[5:] for value in args
                                   if isinstance(value, str) and value.startswith("name="))
            return json.dumps({"id": 9, "tag_name": f"v{VERSION}", "draft": True,
                               "name": created["name"], "body": created['body']}).encode()
        if endpoint.startswith("https://uploads.github.com/"):
            path = Path(args[args.index("--input") + 1])
            asset = {"name": path.name, "size": path.stat().st_size,
                     "digest": "sha256:" + desktop.digest(path)}
            uploaded[path.name] = asset
            return json.dumps(asset).encode()
        if endpoint.endswith("/releases/9") and method == "PATCH":
            return json.dumps({"id": 9, "tag_name": f"v{VERSION}", "draft": False,
                               "name": created["name"], "body": created['body'],
                               "assets": list(uploaded.values())}).encode()
        raise AssertionError(args)

    monkeypatch.setattr(release.node, "gh", gh)
    release.publish(runtime, SOURCE, "b" * 40, VERSION, 456, tmp_path,
                    ci_artifact_attempt=ATTEMPT, desktop_directory=native)
    _, expected_native = desktop.verify_desktop_installers(native, SOURCE, VERSION)
    assert set(uploaded) == ({archive.name, "desktop-installers.json"}
                             | {p.name for p in expected_native}
                             | {p.name for p in node_paths})
    assert ('bezhands-macos.dmg' in uploaded) == (not mac_ready)
    assert sum(method == "PATCH" for _, method in calls) == 1


def release_api(version, manifest=None):
    identity = wait.Identity(wait.PUBLIC_REPOSITORY, 123, SOURCE, 456, ATTEMPT)
    node_tag, full_tag = f"node-v{version}-{SOURCE[:12]}", f"v{version}"
    node_names = {f"gptadmin-node-{platform}-{arch}.tar.gz{suffix}"
                  for platform in ("linux", "darwin") for arch in ("amd64", "arm64")
                  for suffix in ("", ".sha256")}
    full_names = {f"gptadmin-{platform}-{arch}-{edition}.{ext}"
                  for platform, ext in (("windows", "zip"), ("macos", "tar.gz"),
                                        ("ubuntu", "tar.gz"), ("android", "tar.gz"))
                  for arch in ("x64", "arm64") for edition in ("full", "client")}
    full_names |= {"gptadmin-checksums.txt", "gptadmin-release-matrix.json"}
    full_names |= node_names
    payload = json.dumps(manifest).encode() if manifest is not None else b""
    native = {item["file"]: item for item in desktop.validate_manifest(manifest, SOURCE, version)} if manifest else {}
    if manifest:
        full_names |= set(native) | {"desktop-installers.json"}
    responses, next_id = {}, 1
    for tag, names in ((node_tag, node_names), (full_tag, full_names)):
        assets = []
        for name in sorted(names):
            record = {"file": name, "sha256": "0" * 64, "bytes": 1}
            if name in native: record = native[name]
            if name == "desktop-installers.json":
                record = {"sha256": hashlib.sha256(payload).hexdigest(), "bytes": len(payload)}
            assets.append({"id": next_id, "name": name, "size": record["bytes"],
                           "state": "uploaded", "digest": "sha256:" + record["sha256"]})
            next_id += 1
        prefix = f"repos/{wait.PUBLIC_REPOSITORY}/"
        responses[prefix + "releases/tags/" + tag] = {
            "tag_name": tag, "target_commitish": SOURCE, "draft": False, "prerelease": False,
            "published_at": "2026-11-29T00:00:00Z", "assets": assets}
        responses[prefix + "git/ref/tags/" + tag] = {"ref": "refs/tags/" + tag,
                                                  "object": {"type": "commit", "sha": SOURCE}}
    return identity, responses, payload


@pytest.mark.parametrize('version', [1273, 1274])
def test_reconcile_backfilled_mac_download_only_with_matching_digest(tmp_path, version, monkeypatch):
    monkeypatch.setitem(globals(), 'VERSION', version)
    monkeypatch.setattr(desktop, 'MACOS_CANDIDATE', 'GPTAdmin-macOS-candidate.dmg')
    root = tmp_path / 'native'
    native_payloads(root)
    manifest, _ = desktop.verify_desktop_installers(root, SOURCE, version)
    identity, responses, payload = release_api(version, manifest)
    full = responses[f'repos/{wait.PUBLIC_REPOSITORY}/releases/tags/v{version}']
    build = manifest['installers']['macos']['build']
    checksum = (build['sha256'] + '  bezhands-macos.dmg\n').encode()
    for file, size, digest in [('bezhands-macos.dmg', build['bytes'], build['sha256']),
                               ('bezhands-macos.dmg.sha256', len(checksum), hashlib.sha256(checksum).hexdigest())]:
        full['assets'].append(dict(name=file, size=size, digest='sha256:'+digest, state='uploaded', id=len(full['assets'])+100))
    def verify():
        wait.verify_completed_release(identity, version, fetch=lambda path, timeout: responses[path], fetch_asset=lambda *_: payload)
    verify()
    full['assets'][-2]['digest'] = 'sha256:' + 'f'*64
    with pytest.raises(ValueError):
        verify()


def test_legacy_v1180_still_reconciles_its_original_exact_asset_set():
    identity, responses, _ = release_api(1180)
    def no_asset(*args): raise AssertionError("legacy reconciliation downloaded a new manifest")
    wait.verify_completed_release(identity, 1180, fetch=lambda path, timeout: responses[path], fetch_asset=no_asset)


@pytest.mark.parametrize("ready", [False, True])
def test_new_completed_release_reconciles_native_manifest_and_digests(tmp_path, ready):
    root = tmp_path / "native"
    native_payloads(root, mac_ready=ready)
    manifest, _ = desktop.verify_desktop_installers(root, SOURCE, VERSION)
    identity, responses, payload = release_api(VERSION, manifest)
    wait.verify_completed_release(identity, VERSION, fetch=lambda path, timeout: responses[path],
                                  fetch_asset=lambda path, timeout: payload)


@pytest.mark.parametrize("fault", ["missing_manifest", "missing_exe", "bad_exe_hash", "bad_manifest_bytes",
                                  "pending_dmg_uploaded", "extra_asset", "manifest_source", "manifest_version"])
def test_completed_native_release_rejects_missing_or_modified_assets(tmp_path, fault):
    root = tmp_path / "native"
    native_payloads(root)
    manifest, _ = desktop.verify_desktop_installers(root, SOURCE, VERSION)
    identity, responses, payload = release_api(VERSION, manifest)
    full = responses[f"repos/{wait.PUBLIC_REPOSITORY}/releases/tags/v{VERSION}"]
    if fault in {"missing_manifest", "missing_exe"}:
        name = "desktop-installers.json" if fault == "missing_manifest" else desktop.WINDOWS_EXE
        full["assets"] = [asset for asset in full["assets"] if asset["name"] != name]
    elif fault == "bad_exe_hash":
        next(asset for asset in full["assets"] if asset["name"] == desktop.WINDOWS_EXE)["digest"] = "sha256:" + "f" * 64
    elif fault == "bad_manifest_bytes": payload += b"corruption"
    elif fault in {"pending_dmg_uploaded", "extra_asset"}:
        full["assets"].append({"id": 999, "name": desktop.MACOS_CANDIDATE if fault == "pending_dmg_uploaded" else "unreviewed.exe",
                               "size": 1, "digest": "sha256:" + "0" * 64, "state": "uploaded"})
    elif fault in {"manifest_source", "manifest_version"}:
        manifest["source_commit" if fault == "manifest_source" else "build_version"] = "c" * 40 if fault == "manifest_source" else VERSION + 1
        payload = json.dumps(manifest).encode()
        asset = next(asset for asset in full["assets"] if asset["name"] == "desktop-installers.json")
        asset.update(size=len(payload), digest="sha256:" + hashlib.sha256(payload).hexdigest())
    with pytest.raises(ValueError):
        wait.verify_completed_release(identity, VERSION, fetch=lambda path, timeout: responses[path],
                                      fetch_asset=lambda path, timeout: payload)
