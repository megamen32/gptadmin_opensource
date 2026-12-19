"""Use the real CLI install/update path without touching other user services."""
import importlib.util
import os
import re
import subprocess
import sys
from pathlib import Path


def main():
    source, state, unit, action, package = sys.argv[1:]
    state = Path(state).resolve()
    if state.parent != Path(f"/run/user/{os.getuid()}") or not state.name.startswith("gptadmin-package-accept-") or not re.fullmatch(
        r"gptadmin-package-fixture-[a-f0-9]{24}\.service", unit
    ):
        raise RuntimeError("refusing non-fixture install or systemd unit")
    os.environ.update({
        "GPTADMIN_INSTALL_MODE": "user",
        "GPTADMIN_USER_HOME": str(state / "home"),
        "GPTADMIN_CONFIG_DIR": str(state / "config"),
        "GPTADMIN_HOME": str(state / "install"),
        "GPTADMIN_CLI_PATH": str(state / "bin" / "gptadmin"),
        "HOME": str(state / "home"),
    })
    for name in ("GPTADMIN_AUTH_MODE", "GPTADMIN_UPDATE_SKIP_MANIFEST", "GPTADMIN_RELEASE_MATRIX_URL"):
        os.environ.pop(name, None)
    sys.argv = [source, "--user", "update", "--pkg-shellmcp", package]
    spec = importlib.util.spec_from_file_location("cli", source)
    cli = importlib.util.module_from_spec(spec)
    sys.modules[spec.name] = cli
    spec.loader.exec_module(cli)
    cli.SYSTEMD_SHELLMCP = unit
    cli.UNIT_PATH_SHELLMCP = cli.SYSTEMD_DIR / unit

    def systemctl(*args):
        if args == ("daemon-reload",):
            return ["systemctl", "--user", *args]
        if len(args) == 2 and args[0] in {"start", "stop", "restart", "is-active"} and args[1] == unit:
            return ["systemctl", "--user", *args]
        if args == ("enable", unit):
            return ["/bin/true"]
        raise RuntimeError(f"refusing systemctl outside isolated fixture: {args}")

    cli._systemctl_cmd = systemctl
    # These are host integrations outside the package/runtime transaction.
    cli.ensure_user_linger = lambda: None
    cli.svc_autoupdate_enable_start = lambda _env: None
    cli.auto_configure_ai_mcp_clients = lambda *_args: None

    if action == "install":
        artifact = cli._remote_artifact_build_info(package)
        cli._verify_downloaded_artifact(Path(package), artifact, require_metadata=True)
        cli.install_component_from_pkg(Path(package), "shellmcp")
        cli._write_installed_build_marker(artifact, package)
        # Match the durable defaults written by the ordinary user installer;
        # do not accidentally test a hand-written pre-migration configuration.
        env = cli.env_read()
        cli.ensure_shellmcp_default_user(env)
        cli.ensure_shellmcp_identity_env(env)
        cli.env_set_many(env)
        cli.write_shellmcp_unit(False, True)
        subprocess.run(["systemctl", "--user", "link", "--runtime", str(cli.UNIT_PATH_SHELLMCP)], check=True)
        cli.svc_enable_start(unit, cli.UNIT_PATH_SHELLMCP)
    elif action in {"update", "rollback"}:
        if action == "rollback":
            original = cli.svc_restart
            injected = False

            def restart_then_reject(name, path):
                nonlocal injected
                original(name, path)
                if not injected:
                    injected = True
                    raise RuntimeError("fixture forced rejection after candidate start")

            cli.svc_restart = restart_then_reject
        cli.main()
    else:
        raise RuntimeError("unknown fixture mode")


if __name__ == "__main__":
    main()
