from pathlib import Path


ROOT = Path(__file__).resolve().parents[1]


def test_haos_shellmcp_uses_stable_hub_ingress_not_primary_transport_url() -> None:
    script = (ROOT / "scripts/deploy_haos_shellmcp.sh").read_text(encoding="utf-8")

    assert "get('HAOS_HUB_URL')" in script
    assert "or 'https://became.bezrabotnyi.com'" in script
    assert "get('HUB_PUBLIC_URL')" not in script
    assert "get('HUB_URL')" not in script



def test_haos_shellmcp_reexecutes_instead_of_stopping_addon() -> None:
    script = (ROOT / "deploy/server01/gptadmin_shellmcp/run.sh").read_text(encoding="utf-8")
    assert "export SHELLMCP_SELF_REPAIR_REEXEC=1" in script
    assert script.index("export SHELLMCP_SELF_REPAIR_REEXEC=1") < script.index("exec /usr/local/bin/shellmcp-go")


def test_haos_shellmcp_build_and_addon_version_follow_repository_version() -> None:
    script = (ROOT / "scripts/deploy_haos_shellmcp.sh").read_text(encoding="utf-8")
    template = (ROOT / "deploy/server01/gptadmin_shellmcp/config.yaml.template").read_text(encoding="utf-8")
    assert '"$ROOT/VERSION"' in script
    assert '${BUILD_VERSION:-108}' not in script
    assert "'__BUILD_VERSION__': build_version" in script
    assert 'version: "1.0.__BUILD_VERSION__"' in template
