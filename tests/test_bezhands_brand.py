from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]


def test_installer_role_copy_names_two_components():
    cli = (ROOT / 'cli.py').read_text()
    assert 'Server + Client' in cli
    assert 'Client (под управлением существующего Server)' in cli
    assert 'GPTADMIN_INSTALL_ROLE' in cli
