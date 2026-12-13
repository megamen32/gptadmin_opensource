from pathlib import Path
import hashlib
import re

ROOT = Path(__file__).resolve().parents[1]


def test_website_images_exclude_reported_assets_and_resolve():
    unsafe = {
        'ed963cf50e805eecb5bb677f7b18b1dace2b1bb39e15d62251d91700ae06972d',
        'a720734be6094bfb4adab80c50427b9d48debca2d8ee418cff4594cc783c877f',
    }
    public = ROOT / 'website/public'
    for path in public.rglob('*'):
        if path.is_file():
            assert hashlib.sha256(path.read_bytes()).hexdigest() not in unsafe
    source = (ROOT / 'website/src/components/site/screenshots.tsx').read_text()
    assert 'shot-1.png' not in source
    assert 'install-diagram.png' not in source
    for ref in re.findall(r'src: "(/screenshots/[^"]+)"', source):
        assert (public / ref.lstrip('/')).is_file()
    assert not (public / 'screenshots/shot-1.png').exists()
    assert not (public / 'screenshots/install-diagram.png').exists()
