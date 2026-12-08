#!/usr/bin/env python3
"""Copy canonical context-plugin files into the Go embed projection."""

from pathlib import Path
import argparse
import shutil


ROOT = Path(__file__).resolve().parents[1]
MAPPINGS = {
    ROOT / "extras/os/macos/approval": ROOT / "go-hub/internal/hub/context_plugins/macos/approval",
    ROOT / "plugins/gptadmin-context/fleet-search": ROOT / "go-hub/internal/hub/context_plugins/fleet-search",
}


def copy_tree(source: Path, destination: Path) -> None:
    if destination.exists():
        shutil.rmtree(destination)
    destination.mkdir(parents=True)
    selected = [source / "plugin.json", source / "gptadmin-context.json"]
    selected.extend((source / "skills").rglob("SKILL.md"))
    for source_file in selected:
        if not source_file.is_file():
            continue
        relative = source_file.relative_to(source)
        target = destination / relative
        target.parent.mkdir(parents=True, exist_ok=True)
        shutil.copyfile(source_file, target)


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--check", action="store_true", help="check the projection without changing files")
    check = parser.parse_args().check
    for source, destination in MAPPINGS.items():
        selected = [source / "plugin.json", source / "gptadmin-context.json"]
        selected.extend((source / "skills").rglob("SKILL.md"))
        expected = {file.relative_to(source): file.read_bytes() for file in selected if file.is_file()}
        actual = {
            file.relative_to(destination): file.read_bytes()
            for file in destination.rglob("*")
            if file.is_file()
        } if destination.exists() else {}
        if check:
            if expected != actual:
                print(f"context plugin drift: {destination}")
                return 1
        else:
            copy_tree(source, destination)

    skill_source = ROOT / "extras/os/macos/approval/skills/recover-privileges/SKILL.md"
    skill_destination = ROOT / "plugins/gptadmin/skills/recover-privileges/SKILL.md"
    if check:
        if not skill_destination.exists() or skill_source.read_bytes() != skill_destination.read_bytes():
            print(f"context plugin skill drift: {skill_destination}")
            return 1
    else:
        skill_destination.parent.mkdir(parents=True, exist_ok=True)
        shutil.copyfile(skill_source, skill_destination)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
