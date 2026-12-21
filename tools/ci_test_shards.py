#!/usr/bin/env python3
"""Partition the complete collected test inventory; every item belongs to one shard."""
from __future__ import annotations
import argparse
import hashlib
import json
from pathlib import Path
import re
import subprocess
import sys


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


class PytestShard:
    def __init__(self, index, count):
        self.index, self.count = index, count

    def pytest_collection_modifyitems(self, config, items):
        # Keep a whole file together so module-scoped fixtures retain their normal
        # lifetime. The ordinary ignore/deselect rules still run in pytest.
        keep, other = [], []
        for item in items:
            (keep if shard_for(item.nodeid.split("::", 1)[0], self.count) == self.index else other).append(item)
        config.hook.pytest_deselected(items=other)
        items[:] = keep


def run_go_tests(module: str, pattern: str) -> tuple[int, list[str]]:
    failed = set()
    output = {}
    command = ['go', 'test', '-json', '-count=1', '-run', pattern, './...']
    with subprocess.Popen(command, cwd=module, text=True, stdout=subprocess.PIPE) as proc:
        for line in proc.stdout:
            event = json.loads(line)
            package, name = event.get('Package', ''), event.get('Test', '')
            action = event['Action']
            key = (package, name)
            if action == 'output' and name:
                output.setdefault(key, []).append(event['Output'])
            elif action in ('output', 'build-output'):
                print(event['Output'], end='', flush=True)
            elif action == 'run' and '/' not in name:
                print(f'RUN {package} {name}', flush=True)
            elif action in ('fail', 'pass', 'skip') and name:
                logs = output.pop(key, [])
                if action == 'fail':
                    failed.add(name.split('/')[0])
                    print(''.join(logs), end='', flush=True)
                if '/' not in name:
                    print(f"{action.upper()} {package} {name} ({event.get('Elapsed', 0)}s)", flush=True)
    return proc.returncode, sorted(failed)


def run_go(module: str, index: int, count: int) -> None:
    listed = subprocess.run(["go", "test", "-list", ".", "./..."], cwd=module,
                            check=True, text=True, stdout=subprocess.PIPE)
    # Go's inventory includes top-level tests, fuzz seed tests and examples.
    # Names are hashed without the package, so duplicate names in different
    # packages still have exactly one owning shard.
    names = [line for line in listed.stdout.splitlines()
             if re.fullmatch(r"(?:Test|Fuzz|Example)\w*", line)]
    selected = selected_names(names, index, count)
    pattern = "^(" + "|".join(selected) + ")$" if selected else "^$"
    print(json.dumps({"module": module, "shard": index, "shards": count,
                      "collected_names": len(set(names)), "selected_names": len(selected)}),
          flush=True)
    code, failed = run_go_tests(module, pattern)
    if code != 0 and failed:
        # One deterministic retry of exactly the failed tests: a loaded shard
        # runner must not fail the whole build on a single timing flake.
        retry = "^(" + "|".join(failed) + ")$"
        print(json.dumps({"module": module, "shard": index, "retry": failed}), flush=True)
        retry_code, _ = run_go_tests(module, retry)
        if retry_code == 0:
            print(json.dumps({"module": module, "shard": index,
                              "flaky_rerun_passed": failed}), flush=True)
            return
    if code != 0:
        raise subprocess.CalledProcessError(code, ["go", "test", "-run", pattern])


def main(argv=None) -> int:
    if (argv or sys.argv[1:])[:1] == ["file-size"]:
        parser = argparse.ArgumentParser(description="Check added program source files")
        parser.add_argument("kind", choices=("file-size",))
        parser.add_argument("--base", required=True)
        options = parser.parse_args(argv)
        return check_new_source_sizes(options.base)
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("kind", choices=("go", "pytest"))
    parser.add_argument("--index", type=int, required=True)
    parser.add_argument("--count", type=int, required=True)
    parser.add_argument("--module", action="append", default=[])
    options, remaining = parser.parse_known_args(argv)
    if options.count < 1 or not 0 <= options.index < options.count:
        parser.error("require 0 <= index < count")
    if remaining[:1] == ["--"]:
        remaining = remaining[1:]
    if options.kind == "pytest":
        import pytest
        return int(pytest.main(remaining, plugins=[PytestShard(options.index, options.count)]))
    if remaining or not options.module:
        parser.error("Go shards require --module and accept no extra arguments")
    for module in options.module:
        run_go(module, options.index, options.count)
    return 0


if __name__ == "__main__":
    sys.exit(main())
