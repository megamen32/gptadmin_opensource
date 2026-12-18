"""White-box upgrade order check; the independent MCP continuity probe is unchanged."""
import json
import sys
from pathlib import Path


PREFIX = "upgrade-transition "
READY = "replacement_ready"
STOPPED = "old_hub_stopped"


def check_overlap(lines, phase):
    events = [
        event["event"]
        for line in lines if line.startswith(PREFIX)
        for event in (json.loads(line[len(PREFIX):]),)
        if event["phase"] == phase
    ]
    if READY not in events or STOPPED not in events:
        raise AssertionError(f"{phase}: incomplete transition: {events}")
    if events.index(STOPPED) < events.index(READY):
        raise AssertionError(f"{phase}: old process stopped before replacement was ready")


if __name__ == "__main__":
    path, phase = sys.argv[1:]
    with Path(path).open() as trace:
        check_overlap(trace, phase)
