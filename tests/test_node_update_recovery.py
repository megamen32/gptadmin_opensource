"""A failed update must never need a person while the node proves what it runs."""
import json
import os
from contextlib import ExitStack
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import patch

import pytest

from scripts import gptadmin_node_autoupdate as update
from scripts import gptadmin_node_manage as manager

OLD, NEW = 'a' * 40, 'b' * 40


@pytest.fixture
def node(tmp_path):
    """An installed node that runs OLD after an update to NEW went wrong."""
    layout = manager.Layout(opt_root=tmp_path/'opt', state_root=tmp_path/'state', config_root=tmp_path/'conf')
    slots = {}
    for commit, build in ((OLD, 1276), (NEW, 1277)):
        slot = layout.versions_root()/(commit + '-1')
        (slot/'bin').mkdir(parents=True)
        (slot/'manifest.json').write_text(json.dumps({'git_commit': commit, 'build_version': build}))
        slots[commit] = slot
    manager.switch_current(layout, slots[OLD])
    fake = SimpleNamespace(layout=layout, slots=slots, runs=OLD, answers=OLD, active=True, draining=False,
                           socket=False, handoff='idle')

    def http(method, url, **_):
        return (200, {'git_commit': fake.answers}) if url.endswith('/version') else (200, {'draining': fake.draining})

    def identity(*_):
        return {'pid': 42 if fake.active else 0, 'active': fake.active,
                'executable': os.path.realpath(slots[fake.runs]/'bin/gptadmin-node')}

    with ExitStack() as stack:
        for name, value in (('service_identity', identity), ('http_json', http),
                            ('read_installed_env', lambda *_: {}), ('read_admin_token', lambda *_: 'fixture'),
                            ('origin_from_env', lambda *_: 'http://node.invalid'),
                            ('socket_unit_path', lambda _: tmp_path/('conf' if fake.socket else 'absent')),
                            ('verify_inherited_socket_for', lambda *_: {'handoff': {'state': fake.handoff}})):
            stack.enter_context(patch.object(manager, name, value))
        (tmp_path/'conf').write_text('')
        fake.settle = lambda: manager.settle_release(layout, object(), ['server'])
        yield fake


def journal(node, phase, previous=OLD, target=NEW):
    manager.write_release_receipt(node.layout, {
        'phase': phase, 'instance': 'server', 'previous_commit': previous, 'previous_dir': previous + '-1',
        'target_commit': target, 'target_dir': target + '-1'})


def phase(node):
    return json.loads(node.layout.release_receipt().read_text())['phase']


@pytest.mark.parametrize('left', ['staged', 'handoff', 'switching', 'starting', 'manual-required'])
def test_journal_of_a_dead_update_is_closed_by_the_running_release(node, left):
    node.socket = True
    journal(node, left)
    assert node.settle() == OLD
    assert phase(node) == 'rolled-back'


def test_update_that_finished_without_its_receipt_counts_as_installed(node):
    manager.switch_current(node.layout, node.slots[NEW])
    node.runs = node.answers = NEW
    journal(node, 'manual-required')
    assert node.settle() == NEW
    assert phase(node) == 'committed'


def test_pointer_returns_to_the_running_release_after_a_kill_before_the_restart(node):
    manager.pin_pending_switch(node.layout, node.slots[OLD])
    manager.switch_current(node.layout, node.slots[NEW])
    assert node.settle() == OLD
    assert manager.current_target(node.layout) == node.slots[OLD]
    manager.pin_pending_switch(node.layout, node.slots[OLD])  # the next update is not refused


def test_rollback_target_survives_a_kill_before_the_previous_pointer_moved(node):
    manager.pin_pending_switch(node.layout, node.slots[OLD])
    manager.switch_current(node.layout, node.slots[NEW])
    node.runs = node.answers = NEW
    assert node.settle() == NEW
    assert node.layout.previous_link().resolve() == node.slots[OLD].resolve()


@pytest.mark.parametrize('broken', [{'active': False}, {'answers': NEW}, {'draining': True},
                                    {'socket': True, 'handoff': 'ready'}])
def test_unproven_runtime_changes_nothing(node, broken):
    journal(node, 'manual-required')
    vars(node).update(broken)
    with pytest.raises((manager.PreflightError, manager.RuntimeFailure)):
        node.settle()
    assert phase(node) == 'manual-required'


def test_foreign_pointer_or_journal_is_not_touched(node):
    manager.switch_current(node.layout, node.slots[NEW])
    with pytest.raises(manager.PreflightError):
        node.settle()
    manager.switch_current(node.layout, node.slots[OLD])
    journal(node, 'manual-required', previous='c' * 40, target='d' * 40)
    with pytest.raises(manager.PreflightError):
        node.settle()


def test_running_update_is_not_settled(node):
    import subprocess
    import sys
    lock = node.layout.opt_root/'.lifecycle.lock'
    lock.touch()
    holder = subprocess.Popen([sys.executable, '-c', 'import fcntl,sys;f=open(sys.argv[1]);fcntl.flock(f,2);'
                               'print(1,flush=True);sys.stdin.read()', str(lock)],
                              stdin=subprocess.PIPE, stdout=subprocess.PIPE)
    holder.stdout.readline()
    try:
        with pytest.raises(manager.PreflightError, match='lifecycle'):
            node.settle()
    finally:
        holder.communicate()
    assert node.settle() == OLD


@pytest.fixture
def updater(tmp_path):
    state, helpers = tmp_path/'updater-state', tmp_path/'helpers'
    state.mkdir(mode=0o700)
    helpers.mkdir()
    for name in ('manage', 'probe', 'autoupdate'):
        (helpers/f'gptadmin_node_{name}.py').write_text('working\n')
    fake = SimpleNamespace(DEFAULT_LAYOUT=None, Runner=lambda: None, proof=OLD, helpers=helpers, state=state)

    def settle(*_):
        if fake.proof is None:
            raise manager.PreflightError('unproven')
        return fake.proof
    fake.settle_release = settle
    with patch.object(update, 'STATE', state), patch.object(update, 'HELPER_INSTALL_DIR', helpers), \
            patch.object(update, 'live_matches', return_value=True), \
            patch.object(update, 'refresh_installed_helpers') as refresh:
        fake.current_target = lambda _: Path('/slot')
        fake.refresh = refresh
        yield fake


def hold(source=NEW):
    update.write_hold({'complete': False, 'source': source, 'tag': 'v1277-dev.2-' + source[:12],
                       'reason': 'manager_in_progress', 'instance': 'server'})


def test_bad_build_is_retried_three_times_then_once_a_day(updater):
    delays = []
    now = 1_800_000_000
    for _ in range(4):
        with patch.object(update.time, 'time', return_value=now):
            hold()
            assert update.settle_hold(updater, ['server'])['restored_commit'] == OLD
        retry = update.read_retry_state()
        delays.append(retry['next_retry_at'] - now)
        assert not update.retry_is_due(retry, NEW, now)
        assert update.retry_is_due(retry, 'c' * 40, now), 'a newer build does not wait'
        now = retry['next_retry_at']
    assert delays == [600, 1200, 86400, 86400]
    assert not (updater.state/'hold.json').exists()


def test_slow_node_keeps_the_ordinary_pause_after_a_third_deadline(updater):
    delays = []
    now = 1_800_000_000
    for _ in range(4):
        with patch.object(update.time, 'time', return_value=now):
            hold()
            assert update.settle_failed_update(updater, ['server'], NEW, None, 'update_deadline_restored')
        delays.append(update.read_retry_state()['next_retry_at'] - now)
        now += delays[-1]
    assert delays == [600, 1200, 2400, 4800]


def test_unproven_node_keeps_the_hold_and_recovers_on_a_later_timer(updater):
    hold()
    updater.proof = None
    assert update.settle_hold(updater, ['server']) is None
    assert (updater.state/'hold.json').exists()
    updater.proof = OLD
    assert update.settle_hold(updater, ['server'])
    assert not (updater.state/'hold.json').exists()


def test_build_that_runs_after_all_is_recorded_with_its_tag(updater):
    hold()
    updater.proof = NEW
    assert update.settle_hold(updater, ['server'])['updated'] is True
    updater.refresh.assert_called_once()
    assert update.last_update_tag() == 'v1277-dev.2-' + NEW[:12]
    assert not (updater.state/'hold.json').exists()


def test_failed_build_does_not_leave_its_updater_behind(updater):
    before = update.installed_helpers()
    update.save_helpers(NEW)
    (updater.helpers/'gptadmin_node_autoupdate.py').write_text('broken build\n')
    hold()
    assert update.settle_hold(updater, ['server'])  # a later run, the first one was killed
    assert update.installed_helpers() == before


def test_hold_of_an_older_updater_is_left_to_its_own_rules(updater):
    update.record(updater.state/'hold.json', {'complete': False, 'source': NEW, 'reason': 'manager_in_progress',
                                              'instance': 'server'})
    assert update.settle_hold(updater, ['server']) is None
    assert (updater.state/'hold.json').exists()


def test_renamed_repository_still_owns_its_assets():
    name = 'bezhands-full-linux-amd64.tar.gz'
    asset = {'name': name, 'size': 1, 'digest': 'sha256:' + '1' * 64}
    url = 'https://github.com/{}/releases/download/v1277/' + name
    for repository in update.REPOSITORY_NAMES:
        found = update.published_asset({**asset, 'browser_download_url': url.format(repository)}, 'v1277', name)
        assert found['browser_download_url'] == url.format(update.REPOSITORY)
    with pytest.raises(ValueError):
        update.published_asset({**asset, 'browser_download_url': url.format('megamen32/other')}, 'v1277', name)
