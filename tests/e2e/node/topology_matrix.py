#!/usr/bin/env python3
"""Run the four isolated topology canaries and emit one JSON matrix."""
import argparse
import json
import subprocess
import sys
from pathlib import Path


def run(command):
    result = subprocess.run(command, capture_output=True, text=True)
    if result.returncode:
        sys.stderr.write(result.stdout + result.stderr)
        raise SystemExit(result.returncode)
    rows = [json.loads(line) for line in result.stdout.splitlines()]
    assert rows and all(row["ok"] for row in rows)
    return rows


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("node", nargs="?", type=Path, default=Path(".tmp/e2e-bin/gptadmin-node"))
    parser.add_argument("shell", nargs="?", type=Path, default=Path(".tmp/e2e-bin/shellmcp-go"))
    args = parser.parse_args()
    here = Path(__file__).parent
    peer = run([sys.executable, str(here / "peer_run.py"), str(args.node), "--protocol", "both"])
    assert [row["protocol"] for row in peer] == ["rest", "mcp"]
    peer = {"ok": all(row["ok"] for row in peer), "protocols": peer}
    nested, = run([sys.executable, str(here / "access_tree_run.py"), str(args.node), str(args.shell)])
    central, = run([sys.executable, str(here / "central.py"), str(args.node), str(args.shell)])
    mixed, = run([sys.executable, str(here / "mixed.py"), str(args.node), str(args.shell)])
    print(json.dumps({"peer": peer, "nested": nested, "central": central, "mixed": mixed}))


if __name__ == "__main__":
    main()
