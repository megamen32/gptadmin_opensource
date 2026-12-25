import http.server
import subprocess
import sys
import threading
from pathlib import Path

SCRIPT = Path(__file__).resolve().parents[1] / "scripts" / "check_site_downloads.py"
sys.path.insert(0, str(SCRIPT.parent))
import check_site_downloads as check  # noqa: E402

RELEASES = "https://github.com/owner/repo/releases/download"
SETUP = "windows/bezhands-setup.exe"


def test_the_link_must_lead_to_the_same_file_of_the_expected_release():
    assert check.problem(SETUP, "v1277", f"{RELEASES}/v1277/bezhands-setup.exe", 200) is None


def test_an_old_version_and_an_old_name_are_named_in_the_problem():
    old = check.problem(SETUP, "v1277", f"{RELEASES}/v1275/gptadmin-setup.exe", 200)
    assert "v1275/gptadmin-setup.exe" in old and "v1277/bezhands-setup.exe" in old
    assert check.problem(SETUP, "v1277", f"{RELEASES}/v12770/bezhands-setup.exe", 200)
    assert check.problem(SETUP, "v1277", f"{RELEASES}/v1277/gptadmin-setup.exe", 200)


def test_no_redirect_and_a_missing_file_are_problems():
    assert "502" in check.problem(SETUP, "v1277", None, 502)
    assert "404" in check.problem(SETUP, "v1277", f"{RELEASES}/v1277/bezhands-setup.exe", 404)


def run_against_site(version_on_site, expected):
    """Run the real command against a local site that redirects to its own release files."""
    class Site(http.server.BaseHTTPRequestHandler):
        def do_HEAD(self):
            name = self.path.rsplit("/", 1)[-1]
            released = self.path.startswith("/releases/")
            self.send_response(200 if released else 302)
            if not released:
                self.send_header("Location", f"/releases/download/{version_on_site}/{name}")
            self.end_headers()

        def log_message(self, *_):
            pass

    server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Site)
    threading.Thread(target=server.serve_forever, daemon=True).start()
    try:
        return subprocess.run([sys.executable, str(SCRIPT), expected, "--site", f"http://127.0.0.1:{server.server_port}"],
                              capture_output=True, text=True, timeout=30)
    finally:
        server.shutdown()
        server.server_close()


def test_command_passes_only_when_every_link_gives_the_released_version():
    good, stale = run_against_site("v1277", "1277"), run_against_site("v1275", "v1277")
    assert (good.returncode, stale.returncode) == (0, 1), good.stdout + good.stderr
    assert stale.stdout.count("v1275") == len(check.FILES)


def test_command_reports_a_site_that_does_not_answer():
    dead = subprocess.run([sys.executable, str(SCRIPT), "v1277", "--site", "http://127.0.0.1:1"],
                          capture_output=True, text=True, timeout=30)
    assert dead.returncode == 1 and "Traceback" not in dead.stderr
