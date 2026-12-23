#!/usr/bin/env python3
"""Read-only waits for one trusted CI attempt's artifacts or successful finish."""
from __future__ import annotations

import argparse
from concurrent.futures import ThreadPoolExecutor
from dataclasses import dataclass
from datetime import datetime
import json
import hashlib
from pathlib import Path
import re
import subprocess
import time
from typing import Callable

try:
    from . import verify_desktop_installers as desktop
except ImportError:
    import verify_desktop_installers as desktop

PUBLIC_REPOSITORY = "megamen32/gptadmin_opensource"
WORKFLOW_PATH = ".github/workflows/public-ci.yml"
FULL_PAIRS = tuple(f"{platform}_{arch}" for platform in
                   ("linux", "darwin", "windows", "android") for arch in ("amd64", "arm64"))
NODE_PAIRS = tuple(f"{platform}-{arch}" for platform in ("linux", "darwin")
                   for arch in ("amd64", "arm64"))


@dataclass(frozen=True)
class Identity:
    repository: str
    repository_id: int
    source: str
    run_id: int
    attempt: int

    def __post_init__(self):
        if self.repository != PUBLIC_REPOSITORY:
            raise ValueError("only the public product repository is authorized")
        if not re.fullmatch(r"[0-9a-f]{40}", self.source):
            raise ValueError("source must be an exact commit SHA")
        if any(type(value) is not int or value <= 0 for value in
               (self.repository_id, self.run_id, self.attempt)):
            raise ValueError("repository, run and attempt IDs must be positive integers")

    def artifact_names(self):
        suffix = f"-{self.source}-{self.attempt}"
        return {
            **{f"gptadmin-node-{pair}{suffix}": "node" for pair in NODE_PAIRS},
            **{f"gptadmin-full-{pair}{suffix}": "full" for pair in FULL_PAIRS},
            **{f"native-{platform}-{self.source}-attempt-{self.attempt}": "desktop"
               for platform in ("windows", "macos")},
        }


def github_get(path: str, timeout: float) -> dict:
    """The helper never calls a GitHub mutation endpoint or shell source."""
    result = subprocess.run(["gh", "api", "--method", "GET", path],
                            check=True, capture_output=True, text=True, timeout=timeout)
    value = json.loads(result.stdout)
    if not isinstance(value, dict):
        raise ValueError("GitHub returned a non-object response")
    return value


def github_asset_bytes(path: str, timeout: float) -> bytes:
    """Download one exact release asset through the authenticated read-only API."""
    result = subprocess.run(["gh", "api", "--method", "GET", path,
                             "-H", "Accept: application/octet-stream"],
                            check=True, capture_output=True, timeout=timeout)
    return result.stdout


def _verified_release(identity: Identity, tag: str, expected: set, release: dict, ref: dict,
                      *, fetch_asset: Callable = github_asset_bytes,
                      desktop_version: int | None = None) -> None:
    if (release.get("tag_name") != tag or release.get("target_commitish") != identity.source
            or release.get("draft") is not False or release.get("prerelease") is not False
            or not isinstance(release.get("published_at"), str) or not release["published_at"]):
        raise ValueError("existing release is not published for this exact source")
    obj = ref.get("object") or {}
    if (ref.get("ref") != f"refs/tags/{tag}" or obj.get("type") != "commit"
            or obj.get("sha") != identity.source):
        raise ValueError("existing release tag does not bind this exact source")
    assets = release.get("assets")
    if (not isinstance(assets, list) or not all(isinstance(asset, dict) for asset in assets)
            or any(not isinstance(asset.get("name"), str) for asset in assets)
            or len({asset["name"] for asset in assets}) != len(assets)):
        raise ValueError("existing release asset set is incomplete or duplicated")
    for asset in assets:
        if (type(asset.get("id")) is not int or asset["id"] <= 0
                or type(asset.get("size")) is not int or asset["size"] <= 0
                or asset.get("state") != "uploaded"
                or not isinstance(asset.get("digest"), str)
                or not re.fullmatch(r"sha256:[0-9a-f]{64}", asset["digest"])):
            raise ValueError("existing release asset metadata is incomplete")
    remote = {asset["name"]: asset for asset in assets}
    if desktop_version is not None and desktop_version >= desktop.MIN_DESKTOP_VERSION:
        manifest_asset = remote.get("desktop-installers.json")
        if manifest_asset is None or manifest_asset["size"] > desktop.MAX_MANIFEST_BYTES:
            raise ValueError("existing release is missing its bounded desktop manifest")
        prefix = f"repos/{identity.repository}/"
        data = fetch_asset(prefix + f"releases/assets/{manifest_asset['id']}", 30)
        if (not isinstance(data, bytes) or len(data) != manifest_asset["size"]
                or "sha256:" + hashlib.sha256(data).hexdigest() != manifest_asset["digest"]):
            raise ValueError("downloaded desktop manifest digest or size differs from GitHub")
        # An earlier successful attempt may already have published this immutable
        # source. Reconciliation never substitutes its artifacts into a new publish.
        manifest = desktop.parse_json(data)
        files = desktop.validate_manifest(manifest, identity.source, desktop_version)
        # These two immutable manifests predate publication of their CI-tested DMGs.
        if desktop_version in (1273, 1274) and manifest['installers']['macos']['status'] == 'pending':
            build = manifest['installers']['macos']['build']
            name = 'bezhands-macos.dmg'
            checksum = (build['sha256'] + '  ' + name + '\n').encode()
            files.extend([dict(file=name, bytes=build['bytes'], sha256=build['sha256']),
                          dict(file=name+'.sha256', bytes=len(checksum), sha256=hashlib.sha256(checksum).hexdigest())])
        expected |= {"desktop-installers.json"} | {item["file"] for item in files}
        for item in files:
            asset = remote.get(item["file"])
            if asset is None or asset["size"] != item["bytes"] or asset["digest"] != "sha256:" + item["sha256"]:
                raise ValueError("published desktop asset differs from its verified manifest")
    if set(remote) != expected:
        raise ValueError("existing release asset set is incomplete or duplicated")


def _release_matrix_carries_node_artifacts(identity: Identity, release: dict,
                                           fetch_asset: Callable) -> bool:
    """The full release is self-contained when its matrix carries node_artifacts."""
    asset = next((asset for asset in release.get("assets", [])
                  if asset.get("name") == "gptadmin-release-matrix.json"), None)
    if asset is None:
        raise ValueError("existing release is missing its release matrix")
    prefix = f"repos/{identity.repository}/"
    data = fetch_asset(prefix + f"releases/assets/{asset['id']}", 30)
    try:
        matrix = json.loads(data)
    except (json.JSONDecodeError, TypeError) as error:
        raise ValueError("downloaded release matrix is not readable") from error
    return bool(isinstance(matrix, dict) and matrix.get("node_artifacts"))


def verify_completed_release(identity: Identity, version: int, *, fetch: Callable = github_get,
                             fetch_asset: Callable = github_asset_bytes,
                             node: bool | None = True) -> None:
    """Reconcile an exact already published release using bounded GETs only.

    node=True also requires the separate Node release; node=False ignores it;
    node=None decides from the release matrix: when it carries node_artifacts
    the Node release is optional (verified when present, absent is fine).
    """
    if type(version) is not int or version <= 0:
        raise ValueError("version must be a positive integer")
    node_tag = f"node-v{version}-{identity.source[:12]}"
    full_tag = f"v{version}"
    node_assets = {f"gptadmin-node-{pair}.tar.gz{suffix}"
                   for pair in NODE_PAIRS for suffix in ("", ".sha256")}
    # The full release always carries the four Node packages and their
    # checksums, whatever the Node release lever decides.
    full_assets = {f"gptadmin-{platform}-{arch}-{edition}.{extension}"
                   for platform, extension in (("windows", "zip"), ("macos", "tar.gz"),
                                               ("ubuntu", "tar.gz"), ("android", "tar.gz"))
                   for arch in ("x64", "arm64") for edition in ("full", "client")} \
        | {"gptadmin-checksums.txt", "gptadmin-release-matrix.json"} | node_assets
    names = {full_tag: (full_assets, version)}
    if node is True:
        names[node_tag] = (node_assets, None)
    prefix = f"repos/{identity.repository}/"
    paths = [f"releases/tags/{tag}" for tag in names]
    paths += [f"git/ref/tags/{tag}" for tag in names]
    with ThreadPoolExecutor(max_workers=4) as pool:
        responses = dict(zip(paths, pool.map(lambda path: fetch(prefix + path, 30), paths)))
    for tag, (expected, desktop_version) in names.items():
        _verified_release(identity, tag, expected, responses[f"releases/tags/{tag}"],
                          responses[f"git/ref/tags/{tag}"], fetch_asset=fetch_asset,
                          desktop_version=desktop_version)
    if node is None:
        full_release = responses[f"releases/tags/{full_tag}"]
        if not _release_matrix_carries_node_artifacts(identity, full_release, fetch_asset):
            _verified_release(identity, node_tag, node_assets,
                              fetch(prefix + f"releases/tags/{node_tag}", 30),
                              fetch(prefix + f"git/ref/tags/{node_tag}", 30))
            return
        try:
            release = fetch(prefix + f"releases/tags/{node_tag}", 30)
            ref = fetch(prefix + f"git/ref/tags/{node_tag}", 30)
        except Exception:
            # The Node release is optional for a self-contained full release;
            # a read that cannot return it only skips the optional verification.
            return
        _verified_release(identity, node_tag, node_assets, release, ref)


def eligible_full_ci_ref(event: str, branch: str, version: int | None = None) -> bool:
    """Only trusted full-tier runs; the caller checks exact SHA and repository."""
    if branch == "main":
        return event in {"push", "workflow_dispatch"}
    if event != "workflow_dispatch" or not isinstance(branch, str):
        return False
    if version is not None:
        return branch == f"release/{version}"
    return re.fullmatch(r"release/[1-9][0-9]*", branch) is not None


def validate_run(run: dict, identity: Identity) -> None:
    expected = {"id": identity.run_id, "run_attempt": identity.attempt,
                "head_sha": identity.source,
                "path": WORKFLOW_PATH, "name": "Public Product CI"}
    if (any(run.get(key) != value for key, value in expected.items()) or
            not eligible_full_ci_ref(run.get("event"), run.get("head_branch"))):
        raise ValueError("CI identity, source or run attempt changed")
    for key in ("repository", "head_repository"):
        repository = run.get(key) or {}
        if (repository.get("id") != identity.repository_id or
                repository.get("full_name") != identity.repository):
            raise ValueError("CI repository identity differs from the publishing repository")
    status, conclusion = run.get("status"), run.get("conclusion")
    if status not in {"queued", "requested", "waiting", "pending", "in_progress", "completed"}:
        raise ValueError("unknown CI status")
    if status == "completed":
        if conclusion != "success":
            raise ValueError(f"CI finished without success: {conclusion}")
    elif conclusion is not None:
        raise ValueError(f"CI has a non-pending conclusion: {conclusion}")


def validate_artifacts(artifacts: list[dict], identity: Identity, now: float, *,
                       head_branch: str = "main") -> dict[str, str] | None:
    expected = identity.artifact_names()
    selected = {}
    for artifact in artifacts:
        name = artifact.get("name", "")
        if not isinstance(name, str) or name not in expected:
            # Other artifacts and previous attempts cannot satisfy this attempt.
            continue
        if name in selected:
            raise ValueError("duplicate release artifact name")
        owner = artifact.get("workflow_run") or {}
        owner_expected = {"id": identity.run_id, "repository_id": identity.repository_id,
                          "head_repository_id": identity.repository_id,
                          "head_branch": head_branch, "head_sha": identity.source}
        if any(owner.get(key) != value for key, value in owner_expected.items()):
            raise ValueError("artifact belongs to a different run, repository or source")
        artifact_id = artifact.get("id")
        if type(artifact_id) is not int or artifact_id <= 0 or artifact_id in selected.values():
            raise ValueError("invalid or duplicated artifact ID")
        if artifact.get("expired") is not False:
            raise ValueError("release artifact is expired")
        try:
            expiry = datetime.fromisoformat(artifact["expires_at"].replace("Z", "+00:00"))
            if expiry.tzinfo is None or expiry.timestamp() <= now:
                raise ValueError("release artifact has expired")
        except (KeyError, TypeError, AttributeError) as error:
            raise ValueError("release artifact has no valid expiry") from error
        if not isinstance(artifact.get("size_in_bytes"), int) or artifact["size_in_bytes"] <= 0:
            raise ValueError("release artifact is empty")
        selected[name] = artifact_id
    if set(selected) != set(expected):
        return None
    return {kind + "_ids": ",".join(str(selected[name]) for name in sorted(expected)
                                   if expected[name] == kind) for kind in ("node", "full", "desktop")}


def wait_for(identity: Identity, mode: str, *, fetch: Callable = github_get,
             sleep: Callable = time.sleep, clock: Callable = time.monotonic,
             wall_clock: Callable = time.time, timeout: float = 1200,
             poll_interval: float = 3) -> dict[str, str]:
    if mode not in {"artifacts", "success"}:
        raise ValueError("unknown wait mode")
    if not 0 < timeout <= 1200 or not 0 < poll_interval <= 30:
        raise ValueError("wait timeout or polling interval is outside its bound")
    deadline = clock() + timeout

    def get(path):
        remaining = deadline - clock()
        if remaining <= 0:
            raise TimeoutError("deadline waiting for exact CI attempt")
        value = fetch(path, min(30, remaining))
        if clock() >= deadline:
            raise TimeoutError("deadline waiting for exact CI attempt")
        return value

    prefix = f"repos/{identity.repository}"
    run_path = f"{prefix}/actions/runs/{identity.run_id}"
    while True:
        run = get(run_path)
        validate_run(run, identity)
        main = get(f"{prefix}/git/ref/heads/main")
        if (main.get("ref") != "refs/heads/main" or
                main.get("object", {}).get("type") != "commit" or
                main.get("object", {}).get("sha") != identity.source):
            raise ValueError("public main moved away from the CI source")
        if mode == "success" and run["status"] == "completed":
            return {}
        if mode == "artifacts":
            artifacts, page = [], 1
            while True:
                listing = get(f"{run_path}/artifacts?per_page=100&page={page}")
                items, count = listing.get("artifacts"), listing.get("total_count")
                if (not isinstance(items, list) or type(count) is not int or count < 0 or
                        any(not isinstance(item, dict) for item in items)):
                    raise ValueError("invalid artifact listing")
                artifacts.extend(items)
                if len(artifacts) >= count:
                    break
                if not items:
                    # While uploads are in flight, total_count can lead the
                    # visible page. Retry from page one on the next bounded
                    # poll; never export IDs from an incomplete listing.
                    if run["status"] == "completed":
                        raise ValueError("incomplete artifact listing")
                    break
                page += 1
            found = validate_artifacts(artifacts, identity, wall_clock(), head_branch=run["head_branch"])
            if found is not None and len(artifacts) >= count:
                # The attempt can change while listing pages. Never export stale IDs.
                fresh = get(run_path)
                validate_run(fresh, identity)
                if (fresh["event"], fresh["head_branch"]) != (run["event"], run["head_branch"]):
                    raise ValueError("CI origin changed while reading artifact IDs")
                return found
            if run["status"] == "completed":
                raise ValueError("successful CI attempt is missing required release artifacts")
        remaining = deadline - clock()
        if remaining <= 0:
            raise TimeoutError("deadline waiting for exact CI attempt")
        sleep(min(poll_interval, remaining))


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("mode", choices=("artifacts", "success"))
    parser.add_argument("--repository", default=PUBLIC_REPOSITORY)
    parser.add_argument("--repository-id", type=int, required=True)
    parser.add_argument("--source", required=True)
    parser.add_argument("--run-id", type=int, required=True)
    parser.add_argument("--attempt", type=int, required=True)
    parser.add_argument("--timeout-seconds", type=float, default=1200)
    parser.add_argument("--github-output", type=Path)
    args = parser.parse_args()
    identity = Identity(args.repository, args.repository_id, args.source, args.run_id, args.attempt)
    result = wait_for(identity, args.mode, timeout=args.timeout_seconds)
    if args.github_output:
        with args.github_output.open("a") as stream:
            stream.writelines(f"{key}={value}\n" for key, value in result.items())
    print(json.dumps({"run_id": identity.run_id, "attempt": identity.attempt,
                      "mode": args.mode, **result}, sort_keys=True))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
