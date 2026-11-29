#!/usr/bin/env python3
"""Two executor-only services reconnect to their sole hub after an outage."""
import errno
import json
import sys
import tempfile
from contextlib import ExitStack
from pathlib import Path
from urllib.error import URLError

from topology_fixture import Hub, command, execute, secret, wait


def run(root, stack, node, shell):
    hub = Hub(stack, root, "office", node)
    hub.start()
    workers = [hub.worker(root, name, shell) for name in ("east", "west")]
    before = [execute(hub, hub, worker) for worker in workers]
    hub.stop()
    marker = secret()
    try:
        hub.api("/mcp-relay/call", command(workers[0], marker))
    except URLError as exc:
        failure = exc.reason.errno
        assert failure == errno.ECONNREFUSED
    else:
        raise AssertionError("hub accepted an outage call")
    hub.start()
    for worker in workers:
        assert worker.proc.poll() is None
        wait(worker.name, lambda: hub.registered(worker.name, "online"))
    after = [execute(hub, hub, worker) for worker in workers]
    assert not (workers[0].path / marker).exists()
    return dict(ok=before == after, before=before, outage=errno.errorcode[failure], recovered=after)


if __name__ == "__main__":
    with tempfile.TemporaryDirectory() as directory, ExitStack() as stack:
        print(json.dumps(run(Path(directory), stack, *map(Path, sys.argv[1:]))))
