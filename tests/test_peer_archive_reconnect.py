from pathlib import Path
import sys

import pytest

sys.path.insert(0, str(Path(__file__).resolve().parent / "e2e/node"))
from peer_archive_reconnect import archive_bytes, expected_members, verify_archive

@pytest.mark.parametrize("kind", ["tar.gz", "zip"])
def test_synthetic_archive_deterministic_exact_manifest(kind):
    raw = archive_bytes(kind, list(expected_members().items()))
    assert raw == archive_bytes(kind, list(expected_members().items()))
    assert verify_archive(kind, raw) == 13

@pytest.mark.parametrize("kind", ["tar.gz", "zip"])
@pytest.mark.parametrize("fault", ["wrong-payload", "wrong-manifest", "missing", "extra", "duplicate"])
def test_reject_changed_archive_members(kind, fault):
    members = list(expected_members().items())
    if fault == "wrong-payload":
        members[0] = (members[0][0], b"wrong")
    elif fault == "wrong-manifest":
        members[-1] = ("manifest.json", b"[]")
    elif fault == "missing":
        members.pop(0)
    elif fault == "extra":
        members.append(("foreign", b"extra"))
    else:
        members.append(members[0])
    with pytest.raises(ValueError):
        verify_archive(kind, archive_bytes(kind, members))
