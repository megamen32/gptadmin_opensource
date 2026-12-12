import importlib.util
import re
from pathlib import Path
import sys
from threading import Event

import pytest

NODE = Path(__file__).resolve().parent / 'e2e' / 'node'
sys.path.insert(0, str(NODE))
spec = importlib.util.spec_from_file_location('update_continuity', NODE / 'update_continuity.py')
continuity = importlib.util.module_from_spec(spec)
spec.loader.exec_module(continuity)


def test_idle_polls_are_sent_after_canary_and_before_real_handoff():
    from concurrent.futures import ThreadPoolExecutor
    from types import SimpleNamespace
    from unittest.mock import patch
    events = []
    class Connection:
        def __init__(self, origin, timeout):
            assert timeout == 15
        def request(self, method, path, headers):
            events.append(path)
        def getresponse(self):
            assert released.wait(2)
            return SimpleNamespace(status=200, read=lambda: b'{}')
        def close(self):
            pass
    released = Event()
    hub = SimpleNamespace(origin='http://localhost', env={'SHELL_TOKEN':'a', 'MCP_RELAY_AGENT_TOKEN':'b'})
    def begin():
        events.append('begin')
        released.set()
        return 'ready'
    with ThreadPoolExecutor(2) as pool, patch.object(continuity, 'HTTPConnection', Connection), patch.object(continuity.node, 'writer_handoff', begin):
        with continuity.idle_polls(hub, pool) as polls:
            events.append('canary')
            assert continuity.node.writer_handoff() == 'ready'
            assert [p.result(timeout=2) for p in polls] == [{}, {}]
    assert events == ['canary', '/queue/idle?timeout=45', '/mcp-relay/poll/idle?timeout=45', 'begin']


def test_write_probe_requires_ack_and_records_unique_persisted_content(tmp_path):
    calls = []
    done = Event()
    def call(seq, tool, code):
        calls.append((seq, tool, code))
        done.set()
        return {'stdout': re.search(r'content=([a-f0-9]+)', code).group(1), 'returncode': 0}
    records = continuity.traffic(call, 'write', tmp_path, Event(), done)
    assert len(records) == 1
    assert records[0]['path'].parent == tmp_path
    assert records[0]['content'] in calls[0][2]
    assert 'idempotency_key' in calls[0][2]


def test_write_probe_does_not_hide_failed_ack(tmp_path):
    with pytest.raises(AssertionError):
        continuity.traffic(lambda *args: {'stdout': 'bad', 'returncode': 1}, 'write', tmp_path, Event(), Event())


def test_probe_requires_real_overlap_and_bounded_latency():
    good = [{'start': 1, 'end': 2}, {'start': 3, 'end': 5}, {'start': 7, 'end': 8}]
    continuity.check_traffic(good, 2.5, 6, 15)
    with pytest.raises(AssertionError):
        continuity.check_traffic(good, 5.5, 6, 15)
    with pytest.raises(AssertionError):
        continuity.check_traffic(good, 2.5, 6, 1)


def test_probe_signals_completed_post_switch_request(tmp_path):
    done, after = Event(), Event()
    def call(*args):
        done.set()
        return re.search(r'"([a-f0-9]+)"', args[2]).group(1)
    continuity.traffic(call, 'read', tmp_path, Event(), done, after_switch=[0], after_complete=after)
    assert after.is_set()


def test_socket_preflight_checks_canonical_length_and_visibility(tmp_path):
    alias = tmp_path / 'alias'
    long_dir = tmp_path / ('x' * 90)
    long_dir.mkdir()
    alias.symlink_to(long_dir, target_is_directory=True)
    with pytest.raises(RuntimeError, match='socket.*too long'):
        continuity.socket_preflight(alias, tmp_path)
    with pytest.raises(RuntimeError, match='service.*namespace'):
        continuity.socket_preflight(tmp_path, tmp_path / 'missing')


def test_observer_wait_is_bounded_and_reports_timeout(tmp_path):
    with pytest.raises(RuntimeError, match='observer.*did not become ready'):
        continuity.wait_observer(tmp_path / 'missing', timeout=0)
    status = tmp_path / 'status'
    status.write_text('{}')
    continuity.wait_observer(status, timeout=1)


def test_socket_preflight_rejects_short_symlink_even_when_target_fits(tmp_path):
    alias = tmp_path.parent / (tmp_path.name + '-link')
    alias.symlink_to(tmp_path, target_is_directory=True)
    with pytest.raises(RuntimeError, match='socket.*symlink'):
        continuity.socket_preflight(alias, alias)
