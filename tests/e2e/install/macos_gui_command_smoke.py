#!/usr/bin/env python3
"""Exercise the real macOS updater command with isolated paths and --help.

This does not load launchd jobs, install releases, or mutate a host installation.
Run with the app's native bundled Python so sys.executable is the packaged runtime.
"""
import argparse
import importlib.util
import os
from pathlib import Path
import shutil
import subprocess
import sys


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--app", type=Path, required=True)
    parser.add_argument("--workspace", type=Path, required=True)
    args = parser.parse_args()
    if sys.platform != "darwin":
        parser.error("Run on macOS using the bundled interpreter.")
    workspace = args.workspace.resolve()
    workspace.mkdir(parents=True, exist_ok=False)
    cli = workspace / "CLI with ' and $ characters" / "gptadmin.py"
    cli.parent.mkdir()
    shutil.copy2(args.app / "Contents/Resources/cli.py", cli)
    config = workspace / "settings with ' and $ characters"
    config.mkdir()
    env = {
        "HOME": str(workspace), "GPTADMIN_USER_HOME": str(workspace),
        "GPTADMIN_INSTALL_MODE": "user", "GPTADMIN_CLI_PATH": str(cli),
        "GPTADMIN_CONFIG_DIR": str(config),
        "GPTADMIN_HOME": str(workspace / "installation with ' and $ characters"),
        "PATH": "/usr/bin:/bin:/usr/sbin:/sbin", "LANG": "en_US.UTF-8",
        "PYTHONDONTWRITEBYTECODE": "1",
    }
    os.environ.clear()
    os.environ.update(env)
    spec = importlib.util.spec_from_file_location("gptadmin_packaged_cli", cli)
    module = importlib.util.module_from_spec(spec)
    sys.modules[spec.name] = module
    spec.loader.exec_module(module)
    wrapper = module._autoupdate_wrapper_source()
    # argparse processes --help before invoking update. All other command and
    # environment bytes come from the production launchd wrapper generator.
    script = workspace / "update-help.sh"
    script.write_text(wrapper.rstrip() + " --help\n")
    subprocess.run(["/bin/sh", "-n", str(script)], check=True)
    result = subprocess.run(["/bin/sh", str(script)], env=env, text=True,
                            capture_output=True, timeout=30)
    if result.returncode != 0 or "--auto" not in result.stdout or "update" not in result.stdout:
        raise RuntimeError("Real updater command help failed: " + (result.stderr + result.stdout)[:1200])
    assert not (workspace / "installation with ' and $ characters").exists()
    assert not (workspace / "Library/LaunchAgents").exists()
    print("PASS: macOS update wrapper invokes real bundled Python and CLI with quoted paths; no launchd or installation changes")


if __name__ == "__main__":
    main()
