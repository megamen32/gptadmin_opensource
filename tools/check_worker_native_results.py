"""Check that selected Go fixtures ran; not evidence of hardware identity."""
import argparse
import json
import sys

PACKAGE = "github.com/megamen32/gptadmin/go-shellmcp/internal/server"
FIXTURES = {
    "runtime": ("TestNativeDetachedAuditedWorkerPersistsReceipt",),
    "package": ("TestNativePackagedShellMCPWorker", "TestNativePackagedSequencedShellMCPWorker"),
}
TERMINAL = {"pass", "fail", "skip", "build-fail"}


def check_events(events, required):
    """Reject missing/skipped cases, skipped children and ambiguous repetitions."""
    root_actions = {name: [] for name in required}
    package = []
    bad_children = set()
    for item in events:
        if item.get("Package") != PACKAGE:
            continue
        action, name = item.get("Action"), item.get("Test")
        if action in TERMINAL and name is None:
            package.append(action)
        elif name in root_actions and (action == "run" or action in TERMINAL):
            root_actions[name].append(action)
        elif isinstance(name, str) and action in {"skip", "fail"}:
            if name.split("/", 1)[0] in root_actions and "/" in name:
                bad_children.add(name.split("/", 1)[0])
    errors = [] if package == ["pass"] else ["package did not complete successfully once"]
    for name in required:
        if root_actions[name] != ["run", "pass"]:
            errors.append(f"{name} did not run and pass exactly once")
        if name in bad_children:
            errors.append(f"{name} contains a failed or skipped subtest")
    return errors


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("fixture", choices=FIXTURES)
    args = parser.parse_args()
    try:
        problems = check_events((json.loads(line) for line in sys.stdin if line.strip()), FIXTURES[args.fixture])
    except (AttributeError, TypeError, ValueError):
        print("Invalid Go test event stream", file=sys.stderr)
        return 2
    if problems:
        print("\n".join(problems), file=sys.stderr)
        return 1
    print(f"Required {args.fixture} Go fixtures ran and passed; environment identity not verified.")
    return 0


if __name__ == "__main__":
    sys.exit(main())
