import os
from pathlib import Path
import subprocess


ROOT = Path(__file__).resolve().parents[1]
SCRIPT = ROOT / "scripts" / "gptadmin_reader_route.sh"

# curl is found through PATH, so the fake answers its --output body and its
# --write-out line from the environment.
FAKE_CURL = """#!/bin/sh
while [ $# -gt 0 ]; do
    if [ "$1" = --output ]; then
        printf '%s' "$FAKE_HEALTH_BODY" >"$2"
        shift
    fi
    shift
done
printf '%s' "$FAKE_HEALTH_STATUS $FAKE_REMOTE_IP"
"""


def run_route(
    tmp_path: Path,
    health_body: str = '{"ok":true,"role":"reader"}',
    health_status: str = "200",
    remote_ip: str = "192.0.2.10",
    saved_route: str = 'GPTADMIN_NODE_WRITER_CONNECT_TO="192.0.2.20"\n',
) -> subprocess.CompletedProcess[str]:
    fake_curl = tmp_path / "curl"
    fake_curl.write_text(FAKE_CURL, encoding="utf-8")
    fake_curl.chmod(0o755)
    reader_env = tmp_path / "primary.env"
    reader_env.write_text(saved_route, encoding="utf-8")
    child = tmp_path / "child"
    child.write_text('#!/bin/sh\nprintf \'%s\' "$GPTADMIN_AUTOHEAL_WRITER_IP"\n', encoding="utf-8")
    child.chmod(0o755)
    env = {
        **os.environ,
        "PATH": f"{tmp_path}:{os.environ['PATH']}",
        "FAKE_HEALTH_BODY": health_body,
        "FAKE_HEALTH_STATUS": health_status,
        "FAKE_REMOTE_IP": remote_ip,
        "GPTADMIN_WRITER_ORIGIN": "https://writer.example",
        "GPTADMIN_READER_ENV_FILE": str(reader_env),
    }
    return subprocess.run([str(SCRIPT), str(child)], env=env, text=True, capture_output=True, check=False, timeout=30)


def test_reader_route_keeps_saved_route_when_origin_reports_reader(tmp_path: Path) -> None:
    result = run_route(tmp_path)

    assert result.returncode == 0, result.stderr
    assert result.stdout == "192.0.2.20"


def test_reader_route_uses_origin_address_when_origin_reports_writer(tmp_path: Path) -> None:
    result = run_route(tmp_path, health_body='{"ok":true,"role":"writer"}', remote_ip="192.0.2.30")

    assert result.returncode == 0, result.stderr
    assert result.stdout == "192.0.2.30"


def test_reader_route_uses_origin_address_for_raft_leader(tmp_path: Path) -> None:
    result = run_route(tmp_path, health_body='{"ok":true,"hub_ready":true,"role":"leader"}', remote_ip="192.0.2.40")

    assert result.returncode == 0, result.stderr
    assert result.stdout == "192.0.2.40"


def test_reader_route_uses_origin_address_for_standalone_hub(tmp_path: Path) -> None:
    # A Hub without a mesh publishes no role and writes locally.
    result = run_route(tmp_path, health_body='{"ok":true}', remote_ip="192.0.2.50")

    assert result.returncode == 0, result.stderr
    assert result.stdout == "192.0.2.50"


def test_reader_route_keeps_saved_route_for_raft_follower(tmp_path: Path) -> None:
    result = run_route(tmp_path, health_body='{"ok":false,"role":"follower"}', health_status="503", remote_ip="192.0.2.60")

    assert result.returncode == 0, result.stderr
    assert result.stdout == "192.0.2.20"


def test_reader_route_keeps_saved_route_when_origin_is_unreachable(tmp_path: Path) -> None:
    result = run_route(tmp_path, health_body="", health_status="000", remote_ip="0.0.0.0")

    assert result.returncode == 0, result.stderr
    assert result.stdout == "192.0.2.20"


def test_reader_route_fails_without_verified_or_saved_route(tmp_path: Path) -> None:
    result = run_route(tmp_path, saved_route="")

    assert result.returncode == 1
    assert "No verified writer address or saved reader route" in result.stderr
