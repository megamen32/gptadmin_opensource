"""Regression contracts for the exact exposure routing rules."""
import re
import sys
from pathlib import Path

import pytest

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "scripts"))
from gptadmin_exposure_ingress import HAOS_ACL, NGINX_OLD, NGINX_NEW, render_haos, render_nginx

HAOS = """frontend recovery_https_http
    acl gptadmin_quorum_public hdr(host),field(1,:),lower -i mcp.bezrabotnyi.com became.bezrabotnyi.com your-subdomain.t.became.bezrabotnyi.com
    use_backend gptadmin_quorum_lan1 if gptadmin_quorum_public
    use_backend gptadmin_quorum_unavailable if gptadmin_quorum_public
    use_backend be_gptadmin_child if host_gptadmin_child
"""
NGINX = "map $host $gpt_t_upstream {\n  default http://127.0.0.1:8079;\n" + NGINX_OLD + "\n  expose-stage.t.became.bezrabotnyi.com http://127.0.0.1:18950;\n}\n"

def test_exposure_names_go_to_canonical_not_legacy_child():
    updated = render_haos(HAOS)
    assert updated.index(HAOS_ACL) < updated.index("use_backend gptadmin_quorum_lan1")
    assert updated.replace(HAOS_ACL + "\n", "") == HAOS
    assert render_haos(updated) == updated
    pattern = HAOS_ACL.split(" -m reg ", 1)[1]
    assert re.fullmatch(pattern, "18479-node-100-abcdefghij23.t.became.bezrabotnyi.com")
    for host in ("expose-stage.t.became.bezrabotnyi.com", "node-m1.t.became.bezrabotnyi.com", "your-subdomain.t.became.bezrabotnyi.com", "18479-node-100-short.t.became.bezrabotnyi.com", "18479-node-100-abcdefghij23.evil.test"):
        assert not re.fullmatch(pattern, host)

def test_nginx_exposure_route_reuses_active_hub_without_touching_stage():
    updated = render_nginx(NGINX)
    assert updated == NGINX.replace(NGINX_OLD, NGINX_NEW)
    assert render_nginx(updated) == updated
    assert "expose-stage.t.became.bezrabotnyi.com http://127.0.0.1:18950;" in updated

def test_renderer_fails_on_unreviewed_or_ambiguous_configs():
    with pytest.raises(ValueError):
        render_haos(HAOS.replace("if host_gptadmin_child", "if unknown"))
    with pytest.raises(ValueError):
        render_nginx(NGINX + NGINX)
    with pytest.raises(ValueError):
        render_nginx("unrelated config")


def test_domain_replacement_keeps_ingress_patterns_consistent(tmp_path):
    """Public source export replaces literal domains before importing scripts."""
    import runpy

    source = (Path(__file__).resolve().parents[1] / "scripts" / "gptadmin_exposure_ingress.py").read_text()
    relocated = source.replace("became.bezrabotnyi.com", "preview.example.test")
    script = tmp_path / "exposure_ingress.py"
    script.write_text(relocated)
    renderer = runpy.run_path(str(script))
    haos_pattern = renderer["HAOS_ACL"].split(" -m reg ", 1)[1]
    nginx_pattern = renderer["NGINX_NEW"].split('"', 2)[1].removeprefix("~")
    for pattern in (haos_pattern, nginx_pattern):
        assert re.fullmatch(pattern, "18479-node-100-abcdefghij23.t.preview.example.test")
        for host in (
            "18479-node-100-abcdefghij23.t.became.bezrabotnyi.com",
            "18479-node-100-abcdefghij23.t.preview.example.test.evil.test",
            "18479-node-100-abcdefghij23XtXpreviewXexampleXtest",
            "18479-node-100-short.t.preview.example.test",
            "expose-stage.t.preview.example.test",
        ):
            assert not re.fullmatch(pattern, host)
