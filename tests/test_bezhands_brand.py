import json
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]


def test_landing_brand_preserves_install_contract():
    for locale in ('ru', 'en', 'cn'):
        path = ROOT / 'website/src/i18n' / (locale + '.json')
        data = json.loads(path.read_text())
        assert data['brand'] == 'BezHands'
        assert 'BezHands' in data['header']['brandHome']
        assert 'Server' in data['adapters']['titleLead']
        assert 'Server' in data['pageMcpExtension']['step3Title']
        assert json.loads((ROOT / 'website/public/i18n' / (locale + '.json')).read_text()) == data
    install = (ROOT / 'website/src/components/site/install-command.tsx').read_text()
    assert 'curl -s https://became.bezrabotnyi.com/install.sh | bash' in install
    assert '/v1246/gptadmin-setup.exe' in install
    assert 'Server + Client' in install


def test_installer_role_copy_names_two_components():
    cli = (ROOT / 'cli.py').read_text()
    assert 'Server + Client' in cli
    assert 'Client (ShellMCP' in cli
    assert 'GPTADMIN_INSTALL_ROLE' in cli
