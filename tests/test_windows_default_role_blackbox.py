import os
from pathlib import Path
import shutil
import subprocess
import sys
import threading
from functools import partial
from http.server import SimpleHTTPRequestHandler, ThreadingHTTPServer

import pytest


@pytest.mark.skipif(sys.platform == "win32" or not shutil.which("pwsh"), reason="requires PowerShell on a non-Windows host")
def test_reader_command_accepts_unset_role_before_platform_boundary():
    root = Path(__file__).resolve().parents[1] / "deploy"
    handler = partial(SimpleHTTPRequestHandler, directory=str(root))
    with ThreadingHTTPServer(("127.0.0.1", 0), handler) as server:
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            env = os.environ.copy()
            env.pop("GPTADMIN_INSTALL_ROLE", None)
            command = f"$ErrorActionPreference='Stop'; iwr -UseBasicParsing http://127.0.0.1:{server.server_port}/install_win.ps1 | iex"
            result = subprocess.run(["pwsh", "-NoProfile", "-Command", command], env=env, text=True, capture_output=True, timeout=30)
        finally:
            server.shutdown()
            thread.join()
    assert result.returncode != 0
    assert "Windows Principal functionality is not supported" in result.stderr, result.stderr
