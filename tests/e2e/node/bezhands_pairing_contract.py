#!/usr/bin/env python3
"""Stage 2 RED: probe the real CLI parser without local registration or I/O.

Usage: python3 pairing_cli_contract.py -- <candidate executable and prefix args>
Supply a disposable candidate, not a running daemon.
"""
import json
import os
import subprocess
import sys
import tempfile
from pathlib import Path


def exposed(cli, action, home):
    env = {
        "PATH": os.environ.get("PATH", os.defpath),
        "HOME": home,
        "XDG_CONFIG_HOME": str(Path(home) / "config"),
        "XDG_STATE_HOME": str(Path(home) / "state"),
        "XDG_CACHE_HOME": str(Path(home) / "cache"),
        "TMPDIR": home,
        "NO_COLOR": "1",
        "GPTADMIN_INSTALL_MODE": "user",
        "GPTADMIN_USER_HOME": home,
    }
    result = subprocess.run(
        [*cli, action, "--help"], cwd=home, env=env, stdin=subprocess.DEVNULL,
        stdout=subprocess.PIPE, stderr=subprocess.PIPE, encoding="utf-8",
        errors="replace", timeout=10, check=False,
    )
    lines = result.stdout.lower().splitlines()
    has_action_usage = any(
        line.lstrip().startswith("usage:") and action in line.split() for line in lines
    )
    return {
        "action": action,
        "returncode": result.returncode,
        "action_usage": has_action_usage,
        "parser_rejected": result.returncode == 2 and "invalid choice" in result.stderr.lower(),
    }


def main(args):
    if len(args) < 2 or args[0] != "--":
        print(__doc__, file=sys.stderr)
        return 2
    with tempfile.TemporaryDirectory(prefix="pairing-cli-", dir=Path(__file__).resolve().parent) as home:
        checks = [exposed(args[1:], action, home) for action in ("invite", "pair")]
    ok = all(row["returncode"] == 0 and row["action_usage"] for row in checks)
    print(json.dumps({"contract": "pairing-cli-presence", "passed": ok, "checks": checks}))
    return 0 if ok else 1


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
