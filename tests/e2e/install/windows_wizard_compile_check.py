import subprocess
import tempfile
from pathlib import Path


def test_compiled_windows_wizard_labels(tmp_path):
    root = Path(__file__).resolve().parents[3]
    for arch in ("amd64", "arm64"):
        (tmp_path / f"status-{arch}.exe").touch()
    args = ["makensis", "-V4", f"-DOUTPUT_FILE={tmp_path / 'setup.exe'}",
            f"-DINSTALL_SCRIPT={root / 'deploy/install_win.ps1'}",
            f"-DBRIDGE_SCRIPT={root / 'deploy/windows-gui/bridge.ps1'}",
            f"-DLICENSE_FILE={root / 'LICENSE'}", f"-DSTATUS_DIR={tmp_path}",
            str(root / "deploy/windows-gui/setup.nsi")]
    result = subprocess.run(args, capture_output=True, text=True, check=True)
    assert (tmp_path / "setup.exe").read_bytes()[:2] == b"MZ"
    assert 'Full (Сервер + Клиент)' in result.stdout
    assert 'Клиент (подключить этот компьютер)' in result.stdout
    assert 'Name: "Bez Hands"' in result.stdout
    assert 'Создать свой центр управления.' in result.stdout
    assert 'У вас уже есть центр управления' in result.stdout


if __name__ == "__main__":
    with tempfile.TemporaryDirectory() as directory:
        test_compiled_windows_wizard_labels(Path(directory))
