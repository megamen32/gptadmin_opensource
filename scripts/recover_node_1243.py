"""Explicit one-incident recovery. Never called by unattended reconciliation."""
import json
from pathlib import Path
import subprocess

import gptadmin_node_manage as node
import gptadmin_socket_bootstrap as gate
from recovery_canonical_scope import LIVE, PROJECT, TARGET, RecoveryWindow


def recover(layout, name, args, guard, verify_consumer):
    unit = f'gptadmin-node@{name}.service'
    sock = node.socket_unit_name(name)
    receipt = layout.release_receipt()
    journal = receipt.with_name('recovery-1243.json')
    drop = layout.unit_path.parent/(unit+'.d')/'zzzzzz-node-cpu.conf'
    require = guard.require
    require(type(args) is RecoveryWindow and args.target['unit'] == unit, 'wrong lease scope')
    if name == 'node-100':
        require(args.ledger == LIVE and args.project == PROJECT and args.target == TARGET, 'wrong production scope')
        require(layout.opt_root == guard.ROOT and layout.state_root == node.DEFAULT_LAYOUT.state_root
                and layout.unit_path == node.DEFAULT_LAYOUT.unit_path, 'wrong recovery layout')
    else:
        require(name.startswith('qa-') and layout.unit_path.as_posix() == '/run/systemd/system/'+unit
                and layout.opt_root != guard.ROOT and layout.state_root != node.DEFAULT_LAYOUT.state_root,
                'wrong recovery instance')

    def fence():
        return args.check(unit, layout.opt_root)

    def check_files():
        for path, digest in expected.items():
            require(guard.digest(path) == digest, f'changed {path.name}')
        guard.identity_check(json.loads(guard.BASE.read_text()))

    def record(phase):
        gate.atomic_write_text(journal, json.dumps(dict(binding, phase=phase)), 0o600)

    def switch(source, dest, revision):
        fence()
        check_files()
        require(node.current_target(layout) == source, 'pointer changed')
        node.switch_current(layout, dest, expected_revision=revision)
        gate.fsync_dir(layout.opt_root)

    def restore():
        fence()
        gate.prove_socket_stopped(sock, 20)
        fence()
        gate.prove_writer_stopped(unit, 20)
        fence()
        check_files()
        node.sync_cpu_budget(layout, node.Runner(), unit, old)
        if node.current_target(layout) == new:
            switch(new, old, r['target_commit'])
        require(node.current_target(layout) == old, 'unknown pointer during containment')
        record('stopped')
        return 'stopped'

    with node.lifecycle_lock(layout):
        lease = fence()
        binding = lease
        expected = {
            Path(guard.__file__): '5afc367bc573e35b3ea769f240aeb8115c57d0dd45624c624dec26b29c23b741',
            receipt: '4649d11edfe7da939420181ab9b2a6f26c554ae9942449778b37679f253b6ac5',
            layout.state_root/'autoupdate/hold.json': '58046bf576e6b0d2f071198b845dce7b11a0fc767a3611fb50bb536740cecf1d',
            guard.BASE: '92c32a85322a60653f2f51337a2b3cf71501559eee467e966409213864648aa2',
            guard.HELPER: '9bc272d77f517b223246d10e06b0ebfaf3b8bc1e56c076360069e88b45dd28c1',
        }
        check_files()
        r = json.loads(receipt.read_text())
        old, new = [layout.versions_root()/r[k+'_dir'] for k in ('previous','target')]
        expected[old/'manifest.json'] = 'ee333c31958ed8e1d9e555e96d933a656302ef6243b3531ac0614d76f99856fd'
        expected[new/'manifest.json'] = '6bf7c37d96541a655ae7b4fcd2b8895a79913cb9eb4dcbf9b70b473bba102eae'
        check_files()
        for directory in (layout.opt_root, layout.versions_root(), receipt.parent, old, new):
            guard.protected(directory, directory=True)
        link = layout.current_link()
        require(link.is_symlink() and link.lstat().st_uid == 0, 'unprotected pointer')
        if journal.exists() or journal.is_symlink():
            guard.protected(journal)
            prior = json.loads(journal.read_text())
            phase = prior.pop('phase')
            for key in ('fence','project_fence'):
                require(prior[key] <= binding[key], 'regressed fence')
                prior[key] = binding[key]
            require(prior == binding, 'foreign recovery')
            if phase == 'activating':
                require(node.current_target(layout) in (old,new), 'foreign pointer')
                return restore()
            require(phase == 'stopped', 'recovery already completed or ambiguous')
        require(node.current_target(layout) == old, 'unexpected initial slot')
        require(not drop.exists() and not drop.is_symlink(), 'unexpected budget override')
        failed = []
        for resource in (unit,sock):
            fields = gate.parse_show(subprocess.check_output(['systemctl','show',resource,'-p','ActiveState','-p','ControlGroup','-p','MainPID','-p','LoadState','-p','Job'],text=True,timeout=10))
            require(fields['LoadState'] == 'loaded' and fields['ActiveState'] in ('inactive','failed')
                    and not fields.get('Job') and fields.get('MainPID','0') == '0'
                    and not gate.cgroup_proc_ids(fields.get('ControlGroup','')), 'unit not quiescent')
            if fields['ActiveState'] == 'failed':
                failed.append(resource)
        candidate = guard.verify_slot(json.loads(guard.BASE.read_text()), new, legacy_allowed=False)
        require(candidate['build'] == 1243 and candidate['commit'] == r['target_commit'], 'wrong candidate')
        record('activating')
        try:
            switch(old, new, r['previous_commit'])
            fence()
            node.sync_cpu_budget(layout, node.Runner(), unit, new)
            reset = [['reset-failed', *failed]] if failed else []
            for command in reset + [['start',sock], ['start',unit]]:
                fence()
                subprocess.run(['systemctl',*command], check=True, timeout=45)
            require(verify_consumer() is True, 'consumer proof failed')
            fence()
            check_files()
            require(node.current_target(layout) == new, 'activated pointer changed')
            record('verified')
            return 'verified'
        except BaseException:
            restore()
            raise
