"""Contract: a candidate consumes one of five distinct complete releases."""
import json
from pathlib import Path

import pytest
from scripts.test_gptadmin_node_manage import make_package
from scripts import gptadmin_node_manage as node


def test_disk_floor_fails_before_update(tmp_path, monkeypatch):
    from collections import namedtuple
    usage = namedtuple('usage', 'total used free')
    monkeypatch.setattr(node.shutil, 'disk_usage', lambda _: usage(1000000000, 0, node.DISK_FLOOR_BYTES - 1))
    with pytest.raises(node.PreflightError, match='need 500MB'):
        node.check_disk_floor(tmp_path, 'install root')
    monkeypatch.setattr(node.shutil, 'disk_usage', lambda _: usage(1000000000, 0, node.DISK_FLOOR_BYTES))
    node.check_disk_floor(tmp_path, 'install root')


def test_five_versions_then_sixth_and_protected_refusal(tmp_path, monkeypatch):
    layout = node.Layout(tmp_path/'opt', tmp_path/'state', tmp_path/'config', tmp_path/'units/node.service')
    root = layout.versions_root()
    root.mkdir(parents=True)
    if node.os.geteuid() != 0:
        monkeypatch.setattr(node, 'release_process_paths', lambda: [])
    def stage(letter, index):
        package = make_package(tmp_path, commit=letter * 40)
        path = root / f'.staging-{index:024x}'
        with node.lifecycle_lock(layout):
            node.verify_and_extract(package, 'amd64', path, layout=layout)
            return node.release_slot(layout, path, letter * 40, False)
    a, b, c, d, e = [stage(letter, i) for i, letter in enumerate('abcde')]
    assert {a,b,c,d,e} == set(root.iterdir())
    node.atomic_link(layout.current_link(), a)
    node.atomic_link(layout.previous_link(), b)
    pins = layout.opt_root/'pins'
    pins.mkdir()
    for item in (c, d, e):
        (pins/item.name).symlink_to(item)
    with pytest.raises(node.PreflightError, match='no safe release slot'):
        stage('f', 6)
    (pins/e.name).unlink()
    f = stage('f', 7)
    assert {a,b,c,d,f} == set(root.iterdir())


def test_five_slot_failed_staging_and_cleanup_interruption(tmp_path, monkeypatch):
    layout = node.Layout(tmp_path/'opt', tmp_path/'state', tmp_path/'config', tmp_path/'units/node.service')
    root = layout.versions_root()
    root.mkdir(parents=True)
    if node.os.geteuid() != 0:
        monkeypatch.setattr(node, 'release_process_paths', lambda: [])
    def extract(letter, index, commit=True):
        package = make_package(tmp_path, commit=letter * 40)
        path = root / f'.staging-{index:024x}'
        with node.lifecycle_lock(layout):
            node.verify_and_extract(package, 'amd64', path, layout=layout)
            return node.release_slot(layout, path, letter * 40, False) if commit else path
    a,b,c,d = [extract(letter, i) for i, letter in enumerate('abcd')]
    node.atomic_link(layout.current_link(), a)
    node.atomic_link(layout.previous_link(), b)
    pins = layout.opt_root/'pins'
    pins.mkdir()
    for item in (c,d):
        (pins/item.name).symlink_to(item)
    failed = extract('e', 5, commit=False)
    with monkeypatch.context() as m:
        unlink = node.Path.unlink
        def interrupt(path, *args, **kwargs):
            if path.name == 'cli.py':
                raise InterruptedError()
            return unlink(path, *args, **kwargs)
        m.setattr(node.Path, 'unlink', interrupt)
        with pytest.raises(InterruptedError):
            extract('f', 6)
    assert not failed.exists()
    assert len(list(root.iterdir())) == 5
    f = extract('f', 7)
    assert set(root.iterdir()) == {a,b,c,d,f}



def test_disk_slots(tmp_path, monkeypatch):
    monkeypatch.setattr(node, 'MAX_NODE_RELEASES', 3)
    layout = node.Layout(tmp_path/'opt', tmp_path/'state', tmp_path/'config', tmp_path/'units/node.service')
    root = layout.versions_root()
    root.mkdir(parents=True)
    if not node.os.geteuid() == 0:
        monkeypatch.setattr(node, 'release_process_paths', lambda: [])

    def stage(letter):
        package = make_package(tmp_path, commit=letter*40)
        with node.lifecycle_lock(layout):
            path = root/'.staging-test'
            node.verify_and_extract(package, 'amd64', path, layout=layout)
            assert len(list(root.iterdir())) <= 3
            return node.release_slot(layout, path, letter*40, False)

    a,b,c = map(stage, 'abc')
    node.atomic_link(layout.current_link(), b)
    node.atomic_link(layout.previous_link(), a)
    pin = layout.opt_root/'pinned'
    pin.symlink_to(c)
    with pytest.raises(node.PreflightError):
        stage('d')
    pin.unlink()
    receipt = layout.release_receipt()
    receipt.parent.mkdir(parents=True)
    node.write_release_receipt(layout, {'phase':'switching','target_dir':c.name, 'previous_dir':b.name})
    with pytest.raises(node.PreflightError):
        stage('d')
    receipt.unlink()
    if node.os.geteuid() == 0:
        with (c/'cli.py').open(), pytest.raises(node.PreflightError):
            stage('d')
        child = node.subprocess.Popen(['/bin/sleep','30'], cwd=c)
        try:
            with pytest.raises(node.PreflightError):
                stage('d')
        finally:
            child.terminate()
            child.wait()
    alias = root/'alias'
    alias.symlink_to(c)
    with pytest.raises(node.PreflightError):
        stage('d')
    alias.unlink()
    with monkeypatch.context() as m:
        original = node.release_process_paths
        def changed():
            yield from original()
            if not pin.is_symlink():
                pin.symlink_to(c)
        m.setattr(node, 'release_process_paths', changed)
        with pytest.raises(node.PreflightError):
            stage('d')
        assert c.is_dir()
        pin.unlink()
    with monkeypatch.context() as m:
        unlink = node.Path.unlink
        def interrupt(path, *args, **kwargs):
            if path.name == 'cli.py':
                raise InterruptedError()
            return unlink(path, *args, **kwargs)
        m.setattr(node.Path, 'unlink', interrupt)
        with pytest.raises(InterruptedError):
            stage('d')
    assert not (root/'.staging-test').exists()
    d = stage('d')
    assert set(root.iterdir()) == {a,b,d}
    node.switch_current(layout, a)
    node.atomic_link(layout.previous_link(), b)
    e = stage('e')
    assert set(root.iterdir()) == {a,b,e}
    node.atomic_link(layout.previous_link(), a)
    node.switch_current(layout, e)
    f = stage('f')
    assert set(root.iterdir()) == {a,e,f}
    node.switch_current(layout, f)
    # Simulate failure after activation, then exercise real compare-and-switch rollback.
    node.switch_current(layout, e, expected_revision='f'*40)
    assert node.current_target(layout) == e
    d = stage('d')
    assert set(root.iterdir()) == {a,e,d}
    (d/'unmanaged').write_text('preserve')
    with pytest.raises(node.PreflightError):
        stage('b')
    assert (d/'unmanaged').read_text() == 'preserve'


def test_only_verified_helpers_and_exclusive_lifecycle(tmp_path):
    package = make_package(tmp_path)
    dest = tmp_path/'verify'
    helpers = {'scripts/gptadmin_node_' + name + '.py' for name in ('manage','probe','autoupdate')}
    node.verify_and_extract(package, 'amd64', dest, only=helpers)
    assert {str(p.relative_to(dest)) for p in dest.rglob('*') if p.is_file()} == helpers
    layout = node.Layout(tmp_path)
    with node.lifecycle_lock(layout):
        with (tmp_path/'.lifecycle.lock').open() as contender, pytest.raises(BlockingIOError):
            node.fcntl.flock(contender, node.fcntl.LOCK_EX | node.fcntl.LOCK_NB)


def test_duplicate_install_and_failed_staging(tmp_path, monkeypatch):
    monkeypatch.setattr(node, 'MAX_NODE_RELEASES', 3)
    layout = node.Layout(tmp_path/'opt', tmp_path/'state', tmp_path/'config', tmp_path/'units/node.service')
    root = layout.versions_root()
    root.mkdir(parents=True)
    if node.os.geteuid() != 0:
        monkeypatch.setattr(node, 'release_process_paths', lambda: [])
    def extract(letter, index):
        package = make_package(tmp_path, commit=letter*40)
        staging = root/f'.staging-{index:024x}'
        node.verify_and_extract(package, 'amd64', staging, layout=layout)
        identities = {node.release_identity(node.checked_release(p)) for p in root.iterdir()}
        assert len(identities) <= 3
        return staging
    with node.lifecycle_lock(layout):
        a, duplicate, b = [node.release_slot(layout, extract(letter, i), letter*40, False)
                           for i, letter in enumerate('aab')]
        node.switch_current(layout, b)
        node.atomic_link(layout.previous_link(), a)
        failed = extract('c', 3)
        assert failed.exists() and duplicate.exists()
        next_candidate = extract('d', 4)
        assert set(root.iterdir()) == {a,duplicate,b,next_candidate}


def test_retention_deduplicates_release_aliases_and_protects_pins(monkeypatch):
    monkeypatch.setattr(node, 'MAX_NODE_RELEASES', 3)
    versions = {'a-1': 'a', 'a-2': 'a', 'b-1': 'b', 'c-1': 'c'}
    assert node.plan_release_retention(versions, {'a-1', 'b-1'}, 'd') == ('c-1',)
    with pytest.raises(node.PreflightError):
        node.plan_release_retention(versions, {'a-1', 'b-1', 'c-1'}, 'd')
    assert node.plan_release_retention(versions, {'a-1', 'b-1', 'c-1'}, 'c') == ()


def test_repeated_upgrades_and_failed_candidate_keep_protected_versions(monkeypatch):
    monkeypatch.setattr(node, 'MAX_NODE_RELEASES', 3)
    versions = {'a-1': 'a', 'b-1': 'b'}
    assert node.plan_release_retention(versions, {'a-1', 'b-1'}, 'c') == ()
    versions['c-1'] = 'c'
    assert node.plan_release_retention(versions, {'b-1', 'c-1'}, 'd') == ('a-1',)
    assert node.plan_release_retention(versions, {'a-1', 'b-1'}, 'd') == ('c-1',)
    with pytest.raises(node.PreflightError):
        node.plan_release_retention(versions, {'a-1', 'b-1', 'c-1'}, 'd')


def test_alias_group_is_never_partly_pruned_when_pinned(monkeypatch):
    monkeypatch.setattr(node, 'MAX_NODE_RELEASES', 3)
    versions = {'a-1': 'a', 'a-2': 'a', 'b-1': 'b', 'c-1': 'c'}
    assert node.plan_release_retention(versions, {'a-2', 'b-1'}, 'd') == ('c-1',)
    assert node.plan_release_retention(versions, {'b-1', 'c-1'}, 'd') == ('a-1', 'a-2')


PREVIOUS = int((Path(__file__).resolve().parents[1] / 'VERSION').read_text()) - 1
NEXT = PREVIOUS + 1


def test_oldest_updatable_build_is_the_previous_release():
    assert node.OLDEST_UPDATABLE_BUILD == PREVIOUS


@pytest.mark.parametrize(('installed', 'candidate', 'refused'), [
    (PREVIOUS - 3, NEXT, True), (PREVIOUS - 1, NEXT, True), (PREVIOUS - 3, PREVIOUS, False),
    (PREVIOUS, NEXT, False), (NEXT, NEXT, False), (NEXT, PREVIOUS, False), (None, NEXT, False)])
def test_update_from_before_the_previous_release_is_refused_untouched(tmp_path, installed, candidate, refused):
    layout = node.Layout(tmp_path/'opt', tmp_path/'state', tmp_path/'config', tmp_path/'units/node.service')
    root = layout.versions_root()
    root.mkdir(parents=True)
    if installed is not None:
        current = root / ('a' * 40 + '-1')
        with node.lifecycle_lock(layout):
            node.verify_and_extract(make_package(tmp_path, commit='a' * 40, version=installed), 'amd64', current)
        node.atomic_link(layout.current_link(), current)
    before = sorted(root.iterdir())
    staging = root / ('.staging-' + '0' * 24)
    package = make_package(tmp_path, commit='b' * 40, version=candidate)
    with node.lifecycle_lock(layout):
        if refused:
            with pytest.raises(node.PreflightError, match=f'install v{PREVIOUS} first'):
                node.verify_and_extract(package, 'amd64', staging, layout=layout)
            assert sorted(root.iterdir()) == before
        else:
            node.verify_and_extract(package, 'amd64', staging, layout=layout)
            assert staging.is_dir()


def test_releases_from_before_the_mesh_pin_do_not_stop_an_update(tmp_path, monkeypatch):
    """Live 2026-12-26: folders of builds 1248 and 1260 made both servers refuse
    1278-dev.2. They stay readable for the inventory, never as a package."""
    layout = node.Layout(tmp_path/'opt', tmp_path/'state', tmp_path/'config', tmp_path/'units/node.service')
    root = layout.versions_root()
    root.mkdir(parents=True)
    if node.os.geteuid() != 0:
        monkeypatch.setattr(node, 'release_process_paths', lambda: [])
    def stage(letter, index, version):
        path = root / f'.staging-{index:024x}'
        with node.lifecycle_lock(layout):
            node.verify_and_extract(make_package(tmp_path, commit=letter * 40, version=version),
                                    'amd64', path, layout=layout)
            return node.release_slot(layout, path, letter * 40, False)
    oldest, pinned, middle, previous, current = [
        stage(letter, i, version) for i, (letter, version) in enumerate(
            [('a', 1248), ('b', 1260), ('c', PREVIOUS), ('d', PREVIOUS), ('e', NEXT)])]
    for slot in (oldest, pinned):
        manifest = json.loads((slot/'manifest.json').read_text())
        del manifest['mesh_core_commit']
        (slot/'manifest.json').write_text(json.dumps(manifest))
        with pytest.raises(node.PreflightError, match='requires pinned meshd'):
            node.checked_release(slot)
    node.atomic_link(layout.current_link(), current)
    node.atomic_link(layout.previous_link(), previous)
    pins = layout.opt_root/'pins'
    pins.mkdir()
    for slot in (pinned, middle):
        (pins/slot.name).symlink_to(slot)
    candidate = stage('f', 6, NEXT)
    assert {pinned, middle, previous, current, candidate} == set(root.iterdir())
    # An interrupted removal of such a folder is finished by the next update.
    identity = node.release_identity(json.loads((pinned/'manifest.json').read_text()))
    (pins/pinned.name).unlink()
    pinned.rename(root/f'.pruning-{identity}-{pinned.name}')
    following = stage('9', 7, NEXT)
    assert {middle, previous, current, candidate, following} == set(root.iterdir())
