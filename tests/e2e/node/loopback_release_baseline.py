"""Measure equivalent isolated Linux Node startup and authenticated MCP round trips."""
import argparse
import hashlib
from http.client import HTTPResponse
import json
import math
from pathlib import Path
import platform
import re
import socket
import statistics
import tempfile
import time
from threading import Thread
from types import SimpleNamespace

from planned_replacement_startup import prepare, stop

BODY = json.dumps({
    "jsonrpc": "2.0", "id": 41, "method": "initialize",
    "params": {"protocolVersion": "2025-03-26", "capabilities": {},
               "clientInfo": {"name": "loopback-baseline", "version": "1"}},
}, separators=(",", ":")).encode()
REQUEST = (b"POST /mcp HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n"
           b"Authorization: Bearer fixture-only-ctl\r\nContent-Type: application/json\r\n"
           b"Accept: application/json, text/event-stream\r\nContent-Length: " +
           str(len(BODY)).encode() + b"\r\n\r\n" + BODY)
VERSION = b"GET /version HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n"


class WireReader:
    def __init__(self, stream):
        self.stream, self.size = stream, 0

    def _count(self, data):
        self.size += len(data)
        if self.size > 1_000_000:
            raise ValueError("unexpectedly large fixture response")
        return data

    def read(self, size=-1):
        return self._count(self.stream.read(size))

    def readline(self, size=-1):
        return self._count(self.stream.readline(size))

    def close(self):
        self.stream.close()


def request(address, wire):
    start = time.perf_counter_ns()
    with socket.create_connection(address, timeout=2) as conn:
        conn.sendall(wire)
        reader = WireReader(conn.makefile("rb"))
        adapter = SimpleNamespace(makefile=lambda *_: reader)
        reply = HTTPResponse(adapter)
        try:
            reply.begin()
            if reply.status != 200:
                raise ValueError(f"fixture returned HTTP {reply.status}")
            content = reply.read()
        finally:
            reply.close()
    latency_ms = (time.perf_counter_ns() - start) / 1e6
    return json.loads(content), latency_ms, reader.size


def drain(pipe):
    while pipe.readline():
        pass


def posix_memory(pid):
    proc = Path("/proc") / str(pid)
    out = {}
    for file, fields in (("status", {"VmRSS", "VmHWM"}), ("smaps_rollup", {"Pss"})):
        try:
            contents = (proc / file).read_text()
        except PermissionError:
            continue
        for key, kib in re.findall(r"^([a-zA-Z]+):\s+([0-9]+) kB$", contents, re.M):
            if key in fields:
                out[key] = int(kib)
    if not {"VmRSS", "VmHWM"} <= out.keys():
        raise ValueError("Linux did not report process resident memory")
    return out


def ready(proc, address, expected):
    until = time.monotonic() + 8
    while time.monotonic() < until and proc.poll() is None:
        try:
            info, _, _ = request(address, VERSION)
        except (OSError, ValueError):
            time.sleep(0.05)
            continue
        got = (str(info.get("build_version")), info.get("git_commit"))
        if got != expected:
            raise ValueError(f"wrong live binary: {got}, expected {expected}")
        return
    raise RuntimeError("fixture did not bind the exact live binary")


def percentile(values, p):
    return round(sorted(values)[math.ceil(len(values) * p) - 1], 4)


def sample(binary, known, operations):
    with tempfile.TemporaryDirectory(prefix="node-loopback-baseline-") as work:
        root = Path(work)
        with socket.create_server(("127.0.0.1", 0), backlog=16) as listener:
            address = listener.getsockname()
            proc = prepare(str(binary.resolve()), root, listener, GPTADMIN_NODE_STANDBY="",
                           GPTADMIN_AUTH_MODE="writer", GPTADMIN_INSTRUCTION_CONTEXT_REQUIRED="0",
                           SHELL_NAME="loopback-baseline", GOMAXPROCS="2")
        readers = [Thread(target=drain, args=(pipe,), daemon=True)
                   for pipe in (proc.stdout, proc.stderr)]
        for thread in readers:
            thread.start()
        try:
            ready(proc, address, known)
            timings, response_bytes = [], []
            before = None
            for index in range(24 + operations):
                if index == 24:
                    before = posix_memory(proc.pid)
                reply, latency, size = request(address, REQUEST)
                if reply.get("id") != 41 or "serverInfo" not in reply.get("result", {}):
                    raise ValueError("fixture did not negotiate a real MCP connection")
                if index >= 24:
                    timings.append(latency)
                    response_bytes.append(size)
            return {
                "startup_identity": {"version": known[0], "git_commit": known[1]},
                "operations": operations, "latency_ms": {"p50": percentile(timings, .50),
                    "p95": percentile(timings, .95), "p99": percentile(timings, .99)},
                "http_wire_bytes": {"request": len(REQUEST), "response_min": min(response_bytes),
                    "response_max": max(response_bytes), "response_mean": statistics.mean(response_bytes)},
                "warmed_memory_kib": before, "final_memory_kib": posix_memory(proc.pid),
            }
        finally:
            stop(proc)
            for thread in readers:
                thread.join(timeout=1)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--binary", action="append", nargs=3, metavar=("PATH", "VERSION", "COMMIT"), required=True)
    parser.add_argument("--samples", type=int, default=250)
    parser.add_argument("--rounds", type=int, default=4)
    args = parser.parse_args()
    if (platform.system() != "Linux" or not 1 <= len(args.binary) <= 2 or not 1 <= args.rounds <= 5
            or not 4 <= args.samples <= 1000
            or any(not re.fullmatch(r"[a-f0-9]{40}", row[2]) for row in args.binary)):
        parser.error("Linux, one or two exact binaries, 1..5 rounds, 4..1000 samples required")
    artifact = [{"path": str(Path(row[0]).resolve()), "sha256":
                 hashlib.sha256(Path(row[0]).read_bytes()).hexdigest()} for row in args.binary]
    cases = list(enumerate(args.binary))
    print(json.dumps({"kernel": platform.release(), "architecture": platform.machine(),
                      "rounds": args.rounds, "artifacts": artifact}), flush=True)
    for round_id in range(args.rounds):
        for slot, (path, version, commit) in cases if round_id % 2 == 0 else reversed(cases):
            result = sample(Path(path), (version, commit), args.samples)
            print(json.dumps({"round": round_id + 1, "slot": slot, **result}), flush=True)


if __name__ == "__main__":
    main()
