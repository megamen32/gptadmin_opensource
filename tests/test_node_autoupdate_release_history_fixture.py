"""Safety gates for the hosted private-namespace history fixture launcher."""
import importlib
import sys
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent / "e2e" / "node"))
try:
    fixture = importlib.import_module("autoupdate_release_history")
finally:
    sys.path.pop(0)


def test_hosted_launcher_requires_explicit_disposable_runner_and_sudo():
    env = {"GITHUB_ACTIONS": "true", "RUNNER_ENVIRONMENT": "github-hosted", "SUDO_UID": "1001"}
    assert fixture.hosted_runner_allowed(env, 0)
    assert not fixture.hosted_runner_allowed(env, 1001)
    for key, value in (("GITHUB_ACTIONS", "false"), ("RUNNER_ENVIRONMENT", "self-hosted"),
                       ("SUDO_UID", "0"), ("SUDO_UID", "not-a-uid")):
        assert not fixture.hosted_runner_allowed(dict(env, **{key: value}), 0)
    assert not fixture.hosted_runner_allowed({}, 0)


def test_hosted_child_requires_both_mount_and_network_namespaces_private():
    own = ("mnt:[21]", "net:[22]")
    parent = ("mnt:[11]", "net:[12]")
    init = ("mnt:[1]", "net:[2]")
    assert fixture.namespaces_separated(own, parent, init)
    assert not fixture.namespaces_separated((parent[0], own[1]), parent, init)
    assert not fixture.namespaces_separated((own[0], parent[1]), parent, init)
    assert not fixture.namespaces_separated((init[0], own[1]), parent, init)
    assert not fixture.namespaces_separated((own[0], init[1]), parent, init)
    assert not fixture.namespaces_separated(("", own[1]), parent, init)
