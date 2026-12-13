import json
import os
import subprocess
from pathlib import Path


ROOT = Path(__file__).resolve().parents[1]


def shell_ceiling(value, tmp_path, migrate=False):
    options = tmp_path / "options.json"
    options.write_text(json.dumps({"mcp_relay_poll_max_timeout": value, "migrate_inherited_poll_55": migrate}))
    source = (ROOT / "deploy/server01/gptadmin_hub_standby/run.sh").read_text()
    lines = [line for line in source.splitlines() if line.startswith("export MCP_RELAY_POLL_MAX_TIMEOUT=") or line.startswith(': "${MCP_RELAY_POLL_MAX_TIMEOUT:=')]
    script = 'jqr(){ jq -r "$1 // empty" "$OPTS"; }\n' + "\n".join(lines) + '\nprintf "%s" "$MCP_RELAY_POLL_MAX_TIMEOUT"'
    return subprocess.check_output(["bash", "-c", script], env={**os.environ, "OPTS": str(options)}, text=True)


def generated_ceiling(value):
    source = (ROOT / "scripts/deploy_haos_hub_standby.sh").read_text()
    line = next(line for line in source.splitlines() if line.strip().startswith("'__MCP_RELAY_POLL_MAX_TIMEOUT__':"))
    expression = line.split(":", 1)[1].strip().rstrip(",")
    return eval(expression, {"__builtins__": {}}, {"get": lambda key, default="": value if value is not None else default})


def test_standby_poll_ceiling_preserves_explicit_and_never_invents_default(tmp_path):
    assert generated_ceiling(None) == ""
    assert generated_ceiling("55") == "55"
    assert generated_ceiling("80") == "80"
    assert shell_ceiling("", tmp_path) == ""
    assert shell_ceiling("55", tmp_path) == "55"
    assert shell_ceiling("80", tmp_path) == "80"
    assert shell_ceiling("55", tmp_path, True) == ""
    assert shell_ceiling("80", tmp_path, True) == "80"
