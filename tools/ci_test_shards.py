#!/usr/bin/env python3
"""Partition the complete collected test inventory; every item belongs to one shard."""
from __future__ import annotations
import argparse
import hashlib
import json
import os
from pathlib import Path
import re
import selectors
import signal
import subprocess
import sys
import time


def shard_for(name: str, count: int) -> int:
    if count < 1:
        raise ValueError("shard count must be positive")
    return int.from_bytes(hashlib.sha256(name.encode()).digest()[:8], "big") % count


def selected_names(names, index, count):
    if not 0 <= index < count:
        raise ValueError("shard index must be in [0, count)")
    return sorted(name for name in set(names) if shard_for(name, count) == index)


def new_program_source(path):
    parts = Path(path).parts
    excluded = {"vendor", "node_modules", "third_party", "generated", "gen", "fixtures", "testdata", "tests"}
    name = Path(path).name
    return (not excluded.intersection(parts) and not name.endswith(("_test.go", ".test.ts", ".test.js", ".spec.ts", ".spec.js", ".generated.go", ".pb.go"))
            and Path(path).suffix.lower() in {".go", ".rs", ".py", ".js", ".jsx", ".ts", ".tsx", ".swift", ".kt", ".c", ".h", ".cc", ".cpp", ".hpp", ".sh"})


def source_size_violations(paths, contents):
    counts = {path: contents[path].count(b"\n") + int(bool(contents[path]) and not contents[path].endswith(b"\n")) for path in paths}
    return [(path, counts[path]) for path in paths
            if new_program_source(path) and not re.search(rb"(?im)^\s*(?://|#|/\*)\s*(?:code generated .*do not edit|@generated|generated file)", contents[path][:4096])
            and counts[path] > 600]


def check_new_source_sizes(base):
    subprocess.run(["git", "rev-parse", "--verify", base + "^{commit}"], check=True, stdout=subprocess.DEVNULL)
    head = subprocess.check_output(["git", "rev-parse", "HEAD"], text=True).strip()
    diff = subprocess.check_output(["git", "diff", "--name-status", "-z", "--find-renames", base, head])
    fields = diff.split(b"\0")
    added, i = [], 0
    while i < len(fields) and fields[i]:
        status = fields[i].decode("ascii")
        path = fields[i + 1].decode("utf-8", "surrogateescape")
        i += 2
        if status.startswith(("R", "C")):
            i += 1
        elif status == "A" and new_program_source(path):
            added.append(path)
    contents = {path: subprocess.check_output(["git", "show", f"{head}:{path}"]) for path in added}
    violations = source_size_violations(added, contents)
    for path, lines in violations:
        print(f"{path}: {lines} physical lines (maximum 600)")
    return 1 if violations else 0


# Only the existing explicitly opted-in real browser test files need a local
# browser executable. The regular pytest import still needs Playwright itself.
BROWSER_TEST_FILES = frozenset({
    "tests/test_admin_passkey_browser.py",
    "tests/test_custom_gpt_browser_contract.py",
    "tests/test_userscript_autoplay_browser.py",
})


def browser_needed(index, count, opt_in):
    if opt_in not in ("", "0", "1"):
        raise ValueError("GPTADMIN_BROWSER_TESTS must be 0 or 1")
    return bool(selected_names(BROWSER_TEST_FILES, index, count)) and opt_in == "1"


class PytestShard:
    def __init__(self, index, count, browser_ci=False):
        self.index, self.count = index, count
        self.browser_ci = browser_ci

    def pytest_collection_modifyitems(self, config, items):
        # Keep a whole file together so module-scoped fixtures retain their normal
        # lifetime. The ordinary ignore/deselect rules still run in pytest.
        keep, other = [], []
        for item in items:
            path = item.nodeid.split("::", 1)[0]
            if self.browser_ci and bool(item.get_closest_marker("requires_browser")) != (path in BROWSER_TEST_FILES):
                raise RuntimeError(f"browser setup inventory disagrees with marker: {item.nodeid}")
            (keep if shard_for(path, self.count) == self.index else other).append(item)
        config.hook.pytest_deselected(items=other)
        items[:] = keep

    def pytest_runtest_call(self, item):
        # pytest processes its existing skipif before this hook. A browser
        # test that became runnable must have been opted in and provisioned.
        if self.browser_ci and item.get_closest_marker("requires_browser"):
            executable = os.environ.get("GPTADMIN_CI_BROWSER_EXECUTABLE", "")
            if (not browser_needed(self.index, self.count, os.environ.get("GPTADMIN_BROWSER_TESTS", ""))
                    or not os.path.isfile(executable) or not os.access(executable, os.X_OK)):
                raise RuntimeError("runnable browser test lacks verified local browser setup")


def run_command(command, module, deadline, on_line, on_heartbeat):
    """Stream complete UTF-8 lines without blocking past the shard budget."""
    with subprocess.Popen(command, cwd=module, stdout=subprocess.PIPE,
                          start_new_session=True) as proc:
        pending = b""
        heartbeat_at = time.monotonic() + 60
        try:
            with selectors.DefaultSelector() as selector:
                selector.register(proc.stdout, selectors.EVENT_READ)
                while True:
                    now = time.monotonic()
                    if now >= deadline:
                        raise TimeoutError("Go shard deadline exceeded")
                    if now >= heartbeat_at:
                        on_heartbeat("heartbeat")
                        heartbeat_at = now + 60
                    if not selector.select(min(deadline, heartbeat_at) - now):
                        continue
                    data = os.read(proc.stdout.fileno(), 65536)
                    if not data:
                        if pending:
                            on_line(pending.decode("utf-8", errors="replace"))
                        break
                    lines = (pending + data).split(b"\n")
                    pending = lines.pop()
                    for line in lines:
                        on_line((line + b"\n").decode("utf-8", errors="replace"))
            return proc.wait(timeout=max(0, deadline - time.monotonic()))
        except (TimeoutError, subprocess.TimeoutExpired):
            on_heartbeat("deadline exceeded")
            raise TimeoutError("Go shard deadline exceeded") from None
        finally:
            # Even a child holding stdout open must not outlive this CI shard.
            if proc.returncode is None:
                try:
                    os.killpg(proc.pid, signal.SIGKILL)
                except ProcessLookupError:
                    pass
                proc.wait()


def retryable_test_failures(failed, failed_packages, unfinished, build_failed):
    """A test retry cannot prove a package/build failure or unfinished test passed."""
    failed_test_packages = {package for package, _ in failed}
    if build_failed or unfinished or failed_packages != failed_test_packages:
        return []
    return sorted({name for _, name in failed})


def run_go_tests(module: str, pattern: str, deadline: float) -> tuple[int, list[str]]:
    failed = set()
    failed_packages = set()
    active = set()
    build_failed = False
    output = {}

    def on_line(line):
        nonlocal build_failed
        try:
            event = json.loads(line)
        except json.JSONDecodeError:
            on_heartbeat("invalid or partial Go JSON event")
            raise ValueError("invalid or partial Go JSON event") from None
        package, name = event.get('Package', ''), event.get('Test', '')
        action = event['Action']
        key = (package, name)
        if action == 'output' and name:
            output.setdefault(key, []).append(event['Output'])
        elif action in ('output', 'build-output'):
            print(event['Output'], end='', flush=True)
        elif action == 'run' and '/' not in name:
            active.add(key)
            print(f'RUN {package} {name}', flush=True)
        elif action in ('fail', 'pass', 'skip') and name:
            logs = output.pop(key, [])
            if action == 'fail':
                failed.add((package, name.split('/')[0]))
                print(''.join(logs), end='', flush=True)
            if '/' not in name:
                active.discard(key)
                print(f"{action.upper()} {package} {name} ({event.get('Elapsed', 0)}s)", flush=True)
        elif action == 'fail':
            failed_packages.add(package)
            build_failed |= bool(event.get('FailedBuild'))
        elif action == 'build-fail':
            build_failed = True

    def on_heartbeat(reason):
        print(f"Go tests {module}: {reason}; active={len(active)}", flush=True)
        for package, name in sorted(active)[:20]:
            print(f"ACTIVE {package} {name}", flush=True)
            if reason == "deadline exceeded":
                for (p, n), logs in sorted(output.items()):
                    if p == package and (n == name or n.startswith(name + '/')):
                        print(''.join(logs)[-4096:], end='', flush=True)

    command = ['go', 'test', '-json', '-count=1', '-run', pattern, './...']
    try:
        code = run_command(command, module, deadline, on_line, on_heartbeat)
    except TimeoutError:
        return 124, []
    if code == 0 and (failed or failed_packages or active or build_failed):
        # A contradictory receipt is not a known, retryable test failure.
        on_heartbeat("exit zero conflicts with failed or unfinished Go events")
        return 1, []
    return code, retryable_test_failures(failed, failed_packages, active, build_failed)


def run_go(module: str, index: int, count: int, deadline: float) -> None:
    listed = []

    def inventory_progress(reason):
        print(f"Go inventory {module}: {reason}", flush=True)

    inventory_command = ["go", "test", "-list", ".", "./..."]
    code = run_command(inventory_command, module, deadline, listed.append, inventory_progress)
    if code != 0:
        print(''.join(listed), end='', flush=True)
        raise subprocess.CalledProcessError(code, inventory_command)
    # Go's inventory includes top-level tests, fuzz seed tests and examples.
    # Names are hashed without the package, so duplicate names in different
    # packages still have exactly one owning shard.
    names = [line.strip() for line in listed
             if re.fullmatch(r"(?:Test|Fuzz|Example)\w*", line.strip())]
    selected = selected_names(names, index, count)
    pattern = "^(" + "|".join(selected) + ")$" if selected else "^$"
    print(json.dumps({"module": module, "shard": index, "shards": count,
                      "collected_names": len(set(names)), "selected_names": len(selected)}),
          flush=True)
    code, failed = run_go_tests(module, pattern, deadline)
    if code != 0 and failed:
        # Only known test failures can be retried, within the same shard budget.
        retry = "^(" + "|".join(failed) + ")$"
        print(json.dumps({"module": module, "shard": index, "retry": failed}), flush=True)
        retry_code, _ = run_go_tests(module, retry, deadline)
        if retry_code == 0:
            print(json.dumps({"module": module, "shard": index,
                              "flaky_rerun_passed": failed}), flush=True)
            return
    if code != 0:
        raise subprocess.CalledProcessError(code, ["go", "test", "-run", pattern])


def terminate_shard(signum, _frame):
    # Raising through the active command's finally releases its own process group.
    raise SystemExit(128 + signum)


def main(argv=None) -> int:
    if (argv or sys.argv[1:])[:1] == ["file-size"]:
        parser = argparse.ArgumentParser(description="Check added program source files")
        parser.add_argument("kind", choices=("file-size",))
        parser.add_argument("--base", required=True)
        options = parser.parse_args(argv)
        return check_new_source_sizes(options.base)
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("kind", choices=("go", "pytest", "browser-needed"))
    parser.add_argument("--index", type=int, required=True)
    parser.add_argument("--count", type=int, required=True)
    parser.add_argument("--module", action="append", default=[])
    parser.add_argument("--browser-ci", action="store_true", help="Enforce explicit CI browser inventory and ready executable")
    parser.add_argument("--deadline-seconds", type=int, default=900, help="Go shard budget including collection and retry")
    options, remaining = parser.parse_known_args(argv)
    if options.count < 1 or not 0 <= options.index < options.count:
        parser.error("require 0 <= index < count")
    if remaining[:1] == ["--"]:
        remaining = remaining[1:]
    if options.kind == "browser-needed":
        if remaining or options.module or options.browser_ci:
            parser.error("browser-needed accepts only shard index/count")
        print(json.dumps(browser_needed(options.index, options.count, os.environ.get("GPTADMIN_BROWSER_TESTS", ""))))
        return 0
    if options.kind == "pytest":
        import pytest
        # Run admission before pytest's normal item.runtest call; the
        # ordinary skipif decision has already been processed at setup.
        pytest.hookimpl(tryfirst=True)(PytestShard.pytest_runtest_call)
        return int(pytest.main(remaining, plugins=[PytestShard(options.index, options.count, options.browser_ci)]))
    if remaining or not options.module:
        parser.error("Go shards require --module and accept no extra arguments")
    if options.deadline_seconds < 1:
        parser.error("--deadline-seconds must be positive")
    if os.name != "posix":
        parser.error("Go-source shard runner requires a POSIX host (Linux/macOS)")
    deadline = time.monotonic() + options.deadline_seconds
    previous = signal.signal(signal.SIGTERM, terminate_shard)
    try:
        for module in options.module:
            run_go(module, options.index, options.count, deadline)
        return 0
    finally:
        signal.signal(signal.SIGTERM, previous)


if __name__ == "__main__":
    sys.exit(main())
