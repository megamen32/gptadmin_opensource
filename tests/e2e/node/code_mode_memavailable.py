#!/usr/bin/env python3
"""Run the documented Code Mode example against three disposable executors."""
import json
import re
import sys
import tempfile
from contextlib import ExitStack
from pathlib import Path

from topology_fixture import Hub


def main():
    project = Path(__file__).resolve().parents[3]
    docs = (project / "docs/CODE_MODE.md").read_text()
    example = re.search(r"<!-- memavailable-example:start -->\s*```javascript\n(.*?)\n```\s*<!-- memavailable-example:end -->", docs, re.S)
    assert example, "documented MemAvailable example missing"
    node, shell = map(Path, sys.argv[1:])
    with tempfile.TemporaryDirectory() as directory, ExitStack() as stack:
        root = Path(directory)
        hub = Hub(stack, root, "office", node)
        hub.start()
        hub.worker(root, "east", shell)
        hub.worker(root, "west", shell)
        def execute(code):
            status, response = hub.request("/mcp", {"jsonrpc": "2.0", "id": 1,
                "method": "tools/call", "params": {"name": "exec", "arguments": {"code": code}}})
            assert status == 200 and "error" not in response, response
            return response["result"]["structuredContent"]

        raw = execute("return await mcp.call('shell:east','shell_exec',{cmd:\"awk '/^MemAvailable:/ {print $2}' /proc/meminfo\",timeout:15});")
        assert raw["status"] == "completed", raw
        shell_result = raw["result"]
        assert shell_result["ok"] is True and shell_result["returncode"] == shell_result["exit_code"] == 0, shell_result
        assert re.fullmatch(r"\d+\s*", shell_result["stdout"]) and isinstance(shell_result["stderr"], str), shell_result

        result = execute(example.group(1))
        assert result["status"] == "completed", result
        rows = result["result"]
        assert [row["host"] for row in rows] == ["office", "east", "west"], rows
        assert all(isinstance(row["memAvailableKiB"], int) and row["memAvailableKiB"] > 0 for row in rows), rows
        print(json.dumps({"status": result["status"], "result": rows,
                          "shell_response_fields": sorted(shell_result),
                          "shell_returncode": shell_result["returncode"]}))


if __name__ == "__main__":
    main()
