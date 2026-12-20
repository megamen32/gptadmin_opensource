#!/usr/bin/env python3
"""Exercise the actual BezHands stdio entry against an enrolled inert echo fixture.

The caller supplies the built executable and the isolated machine/service
selector. Provision mesh and the fixture independently; this script does not
start a Hub, enroll peers, change permissions, or fabricate server output.
The fixture exposes tool "echo" with one string argument "value" and returns
that value as an MCP text content item.
"""
import argparse
import json
import os
import selectors
import subprocess
import sys
import time


class StdioMCP:
    def __init__(self, process, timeout):
        self.process = process
        self.timeout = timeout
        self.queue = bytearray()

    def send(self, method, request_id=None, params=None):
        msg = {"jsonrpc": "2.0", "method": method}
        if request_id is not None:
            msg["id"] = request_id
        if params is not None:
            msg["params"] = params
        self.process.stdin.write(json.dumps(msg).encode("utf-8") + b"\n")
        self.process.stdin.flush()

    def response(self, request_id):
        deadline = time.monotonic() + self.timeout
        with selectors.DefaultSelector() as selector:
            selector.register(self.process.stdout, selectors.EVENT_READ)
            while time.monotonic() < deadline:
                if b"\n" not in self.queue:
                    if not selector.select(max(0, deadline - time.monotonic())):
                        break
                    data = os.read(self.process.stdout.fileno(), 8192)
                    if not data:
                        raise AssertionError(
                            f"CLI closed stdout before response {request_id!r}"
                        )
                    self.queue.extend(data)
                    if len(self.queue) > 262144:
                        raise AssertionError("fixture response exceeds test bound")
                    continue
                line, rest = self.queue.split(b"\n", 1)
                self.queue = bytearray(rest)
                msg = json.loads(line)
                if msg.get("jsonrpc") != "2.0":
                    raise AssertionError("stdout contains non-MCP output")
                if "method" in msg and "id" not in msg:
                    continue
                if msg.get("id") != request_id or "error" in msg:
                    raise AssertionError(f"unexpected MCP response to {request_id!r}")
                if "result" not in msg:
                    raise AssertionError("MCP response has no result")
                return msg["result"]
        raise AssertionError(f"no MCP response for {request_id!r}")


def exercise(binary, target, timeout):
    with subprocess.Popen(
        [binary, "connect", target], stdin=subprocess.PIPE, stdout=subprocess.PIPE,
        stderr=subprocess.DEVNULL, bufsize=0,
    ) as proc:
        try:
            client = StdioMCP(proc, timeout)
            client.send("initialize", 1, {
                "protocolVersion": "2025-11-25",
                "capabilities": {},
                "clientInfo": {"name": "bezhands-stdio-fixture", "version": "1"},
            })
            initial = client.response(1)
            if "serverInfo" not in initial or "protocolVersion" not in initial:
                raise AssertionError("MCP initialize result does not identify server")
            client.send("notifications/initialized")
            client.send("tools/list", 2)
            result = client.response(2)
            if "echo" not in {tool["name"] for tool in result.get("tools", [])}:
                raise AssertionError("enrolled echo service was not discovered")
            marker = "ordinary-tools-call-stdio-fixture"
            client.send("tools/call", "echo-once", {
                "name": "echo", "arguments": {"value": marker},
            })
            result = client.response("echo-once")
            if result.get("isError") or not any(
                item.get("type") == "text" and item.get("text") == marker
                for item in result.get("content", [])
            ):
                raise AssertionError("ordinary tools/call did not return fixture echo")
        finally:
            proc.stdin.close()
            try:
                proc.wait(timeout=2)
            except subprocess.TimeoutExpired:
                proc.kill()
                proc.wait()
    return 0


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--binary", required=True, help="path to built BezHands executable")
    parser.add_argument("--target", required=True, help="enrolled machine/echo fixture")
    parser.add_argument("--timeout", type=float, default=10)
    args = parser.parse_args()
    if args.timeout <= 0:
        parser.error("--timeout must be positive")
    try:
        exercise(args.binary, args.target, args.timeout)
    except (OSError, AssertionError, ValueError) as err:
        print(f"RED: {err}", file=sys.stderr)
        return 1
    print("GREEN: standard MCP initialize, discovery and echo over BezHands stdio")
    return 0


if __name__ == "__main__":
    sys.exit(main())
