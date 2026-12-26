"""Fast units for the actual public CI definition; not runtime acceptance."""
import json
import os
from pathlib import Path
import re
import subprocess
import shlex
import sys
import yaml

ROOT = Path(__file__).resolve().parents[1]
WORKFLOW = ROOT / '.github/workflows/public-ci.yml'
SIGNING_SECRETS = (
    'MACOS_CERTIFICATE_P12_BASE64', 'MACOS_CERTIFICATE_PASSWORD', 'MACOS_SIGNING_IDENTITY',
    'APPLE_ID', 'APPLE_TEAM_ID', 'APPLE_NOTARY_PASSWORD',
)
TRUSTED_SIGNING_SOURCE = (
    "github.repository_id == '1235588595' && "
    "github.event_name == 'push' && github.ref == 'refs/heads/main'"
)
SIGNING_BINDINGS = {
    name: '${{ ' + TRUSTED_SIGNING_SOURCE + ' && secrets.' + name + " || '' }}"
    for name in SIGNING_SECRETS
}


def _assert_no_secret_inputs(value):
    if isinstance(value, dict):
        assert 'secrets' not in value
        for item in value.values():
            _assert_no_secret_inputs(item)
    elif isinstance(value, list):
        for item in value:
            _assert_no_secret_inputs(item)
    elif isinstance(value, str):
        assert not re.search(r'\bsecrets\s*(?:\.|\[)', value)


def test_public_product_gate_requires_all_actual_product_jobs():
    workflow = yaml.safe_load(WORKFLOW.read_text())
    gate = workflow['jobs']['ci-gate']
    expected = {'go-unit-tests', 'go-unit-tests-linux', 'admin-ui-build', 'failover-e2e',
                'installer-e2e-linux', 'candidate-client-contract', 'macos-release-packages', 'macos-build',
                'windows-shellmcp', 'public-python', 'browser-acceptance', 'android-dns', 'node-artifact', 'node-runtime-acceptance', 'desktop-installers',
                'release-platform-critical', 'release-platform-android', 'release-platform', 'new-source-size'}
    assert set(gate['needs']) == expected
    assert set(gate['needs']) == set(workflow['jobs']) - {'ci-gate', 'dev-release'}
    script = gate['steps'][0]['run']
    def admitted(results, full_tier='true'):
        env = dict(os.environ, RESULTS=json.dumps(results), FULL_TIER=full_tier)
        return subprocess.run(['bash', '-c', script], env=env,
                              capture_output=True, timeout=5).returncode == 0
    results = {job: {'result': 'success'} for job in expected}
    assert admitted(results)
    assert not admitted({})
    assert not admitted(results, full_tier='')
    for job in expected:
        for status in ('failure', 'cancelled', 'skipped'):
            assert not admitted({**results, job: {'result': status}})
    # Fast tier (release/<VERSION> pushes): three source gates succeed, the rest are skipped.
    fast = {'new-source-size', 'go-unit-tests-linux', 'public-python'}
    fast_results = {job: {'result': 'success' if job in fast else 'skipped'} for job in expected}
    assert admitted(fast_results, full_tier='false')
    assert not admitted(fast_results)
    for job in expected:
        for status in ('failure', 'cancelled', 'success' if job not in fast else 'skipped'):
            assert not admitted({**fast_results, job: {'result': status}}, full_tier='false')


def test_oauth_browser_contract_blocks_node_publication():
    jobs = yaml.safe_load(WORKFLOW.read_text())['jobs']
    assert {'node-artifact','node-runtime-acceptance'} <= set(jobs['ci-gate']['needs'])
    acceptance = jobs['node-runtime-acceptance']
    assert acceptance['needs'] == ['node-artifact']
    steps = acceptance['steps']
    download = next(i for i, step in enumerate(steps) if step.get('uses', '').startswith('actions/download-artifact@'))
    verify = next(i for i, step in enumerate(steps) if step.get('name') == 'Verify the exact Node package before runtime acceptance')
    assert download < verify
    assert steps[download]['with']['pattern'] == 'gptadmin-node-linux-amd64-${{ github.sha }}-*'
    assert 'ci_newest_artifacts.py gptadmin-node-linux-amd64 ' in steps[download + 1]['run']
    upload = next(i for i, step in enumerate(steps) if step.get('uses', '').startswith('actions/upload-artifact@'))
    for script, required in [('ordered_mesh.py', '--client-access'),
                             ('oauth_onboarding_run.py', 'run_consent\n'),
                             ('oauth_onboarding_run.py', 'run_consent --reconnect-app-owner'),
                             ('client_access_run.py', 'run_consent --issuance-only')]:
        step = next(s for s in steps[:upload] if script in s.get('run', '') and required in s['run'])
        assert step['if'] == ("matrix.suite == 'ordered'" if script == 'ordered_mesh.py' else "matrix.suite == 'general'")
        assert verify < steps.index(step) < upload
        assert not step.get('continue-on-error')
        if script != 'ordered_mesh.py':
            setup = steps[steps.index(step) - 1]
            assert setup['if'] == step['if'] and not setup.get('continue-on-error')
            assert 'playwright install --with-deps chromium --only-shell' in setup['run']
            assert 'venv="$RUNNER_TEMP/gptadmin-oauth-venv"' in setup['run'] and 'venv="$RUNNER_TEMP/gptadmin-oauth-venv"' in step['run']
    ordered = next(s for s in steps[:upload] if 'ordered_mesh.py' in s.get('run', '') and '--client-access' in s['run'])
    install = steps[steps.index(ordered) - 1]
    assert install.get('name') == 'Install ordered recovery browser dependencies'
    assert 'socat' in install['run']
    assert 'tests/e2e/node/oauth_writer_return.py' in ordered['run'] and '--third-writer' in ordered['run']
    assert 'playwright install' in install['run']
    assert install['if'] == "matrix.suite == 'ordered'"
    assert not install.get('continue-on-error')


def test_public_checks_have_no_untrusted_secret_input_or_private_checkout():
    text = WORKFLOW.read_text()
    assert 'self-hosted' not in text
    assert 'repository:' not in text
    workflow = yaml.safe_load(text)
    assert workflow['permissions'] == {'contents': 'read'}
    jobs = workflow['jobs']
    desktop = jobs['desktop-installers']
    assert desktop['uses'] == './.github/workflows/native-installers.yml'
    assert 'permissions' not in desktop
    assert desktop.pop('secrets') == SIGNING_BINDINGS
    _assert_no_secret_inputs(workflow)
    node = jobs['node-artifact']
    assert node['strategy']['fail-fast'] is False
    assert set(node['strategy']['matrix']['platform']) == {'linux', 'darwin'}
    assert set(node['strategy']['matrix']['arch']) == {'amd64', 'arm64'}
    build = next(step for step in node['steps'] if step.get('name') == 'Build manifest-pinned production Node package')
    assert shlex.split(build['run']) == ['python3', 'tools/build_node.py', '--platform', '$PLATFORM', '--arch', '$ARCH']
    assert build['env'] == {'PLATFORM': '${{ matrix.platform }}', 'ARCH': '${{ matrix.arch }}'}
    artifact = next(step for step in node['steps'] if step.get('uses', '').startswith('actions/upload-artifact@'))
    assert artifact['with']['name'] == 'gptadmin-node-${{ matrix.platform }}-${{ matrix.arch }}-${{ github.sha }}-${{ github.run_attempt }}'
    assert artifact['with']['if-no-files-found'] == 'error'
    steps = jobs['admin-ui-build']['steps']
    ui = '\n'.join(step.get('run', '') for step in steps)
    for command in ('npm ci', 'npm test', 'npm run lint', 'npm run build'):
        assert command in ui
    candidate = '\n'.join(step.get('run', '') for step in jobs['candidate-client-contract']['steps'])
    assert '--local-origin' in candidate
    assert 'tests/e2e/systemd/run-lifecycle.sh' in candidate
    token_config = (ROOT / 'bezhook/internal/bezhook/config.go').read_text()
    assert re.search(r'(?m)^\s*DefaultToken\s*=\s*""\s*(?://.*)?$', token_config)
    assert "FRPC_TOKEN_DEFAULT = os.environ.get('GPTADMIN_FRP_TOKEN', '').strip()" in (ROOT / 'cli.py').read_text()


def test_native_installers_have_no_untrusted_secret_input():
    text = (ROOT / '.github/workflows/native-installers.yml').read_text()
    assert 'self-hosted' not in text
    assert 'repository:' not in text
    workflow = yaml.safe_load(text)
    assert workflow['permissions'] == {'contents': 'read'}
    assert all('permissions' not in job for job in workflow['jobs'].values())
    trigger = workflow.get('on', workflow.get(True))
    declared = trigger['workflow_call'].pop('secrets')
    assert declared == {name: {'required': False} for name in SIGNING_SECRETS}
    steps = workflow['jobs']['macos']['steps']
    signing = [step for step in steps if step.get('id') == 'signing']
    assert len(signing) == 1
    assert signing[0]['if'] == TRUSTED_SIGNING_SOURCE
    assert signing[0]['run'] == 'python3 tools/macos_signing_ci.py prepare'
    assert signing[0].pop('env') == {
        name: '${{ secrets.' + name + ' }}' for name in SIGNING_SECRETS
    }
    build = [step for step in steps
             if step.get('name') == 'Build the universal versioned application and DMG']
    assert len(build) == 1
    assert build[0]['env'].pop('SIGNING_IDENTITY') == SIGNING_BINDINGS['MACOS_SIGNING_IDENTITY']
    _assert_no_secret_inputs(workflow)


def test_go_shard_bubblewrap_prerequisite_fails_closed(tmp_path):
    jobs = yaml.safe_load(WORKFLOW.read_text())['jobs']
    groups = [jobs[name]['steps'] for name in ('go-unit-tests', 'go-unit-tests-linux')]
    assert groups[0] == groups[1]
    probe = ('bwrap --unshare-user --unshare-net --uid 0 --gid 0 --cap-drop ALL --ro-bind / / --dev /dev '
             "python3 -c 'import socket; socket.socket().bind((\"127.0.0.1\", 18443))'")
    for steps in groups:
        prerequisites = [step for step in steps if step.get('name') == 'Install and verify bubblewrap']
        assert len(prerequisites) == 1
        step = prerequisites[0]
        assert step['if'] == "runner.os == 'Linux'"
        assert not step.get('continue-on-error', False)
        assert steps.index(step) < next(i for i, item in enumerate(steps)
                                       if item.get('name') == 'Run every test in its deterministic shard')
        assert probe in step['run'].splitlines()
        assert 'Acquire::Retries=' in step['run']
        assert re.search(r'apt-get\s+.*install\s+.*bubblewrap', step['run'])
        for name, body in [('sudo', 'exit 0'),
                           ('bwrap', 'printf "%s\\n" "$*" > "$CI_CAPTURE"\nexit "$CI_PROBE_STATUS"')]:
            shim = tmp_path / name
            shim.write_text('#!/bin/sh\n' + body + '\n')
            shim.chmod(0o755)
        capture = tmp_path / 'probe'
        for status in (0, 37):
            capture.unlink(missing_ok=True)
            env = dict(os.environ, PATH=str(tmp_path) + os.pathsep + os.environ['PATH'],
                       CI_CAPTURE=str(capture), CI_PROBE_STATUS=str(status))
            result = subprocess.run(['bash', '-e', '-c', step['run']], env=env,
                                    capture_output=True, timeout=5)
            assert result.returncode == status
            assert capture.read_text().strip() == ' '.join(shlex.split(probe)[1:])


def test_public_go_shards_wire_every_module_on_each_platform(tmp_path):
    """Exercise shell argument wiring only; real Go execution is a separate CI gate."""
    jobs = yaml.safe_load(WORKFLOW.read_text())['jobs']
    groups = [jobs[name] for name in ('go-unit-tests', 'go-unit-tests-linux')]
    cases = [(os, shard) for job in groups
             for os in job['strategy']['matrix']['os']
             for shard in job['strategy']['matrix']['shard']]
    assert len(cases) == 12
    assert set(cases) == ({('macos-26-intel', shard) for shard in range(4)}
                          | {('ubuntu-latest', shard) for shard in range(8)})
    assert groups[0]['steps'] == groups[1]['steps']
    capture = tmp_path / 'arguments.json'
    shim_dir = tmp_path / 'bin'
    shim_dir.mkdir()
    shim = shim_dir / 'python3'
    shim.write_text(f'#!{sys.executable}\nimport json, os, pathlib, sys\n'
                    'pathlib.Path(os.environ["CI_CAPTURE"]).write_text(json.dumps(sys.argv[1:]))\n')
    shim.chmod(0o755)
    for job in groups:
        matrix = job['strategy']['matrix']
        assert job['strategy']['fail-fast'] is False
        assert matrix['shard'] == list(range({'macos-26-intel': 4, 'ubuntu-latest': 8}[matrix['os'][0]]))
        assert len(matrix['os']) == 1
        runner = {'ubuntu-latest': 'Linux', 'macos-26-intel': 'macOS'}[matrix['os'][0]]
        modules = ['go-hub', 'go-shellmcp']
        if runner == 'Linux':
            modules += ['go-proxyrelay', 'bezhook']
        step = next(step for step in job['steps'] if step.get('name') == 'Run every test in its deterministic shard')
        assert step['env']['SHARD'] == '${{ matrix.shard }}'
        assert step['env']['SHARD_COUNT'] == '${{ strategy.job-total }}'
        for index in matrix['shard']:
            env = dict(os.environ, PATH=str(shim_dir) + os.pathsep + os.environ['PATH'],
                       CI_CAPTURE=str(capture), RUNNER_OS=runner, SHARD=str(index),
                       SHARD_COUNT=str(len(matrix['shard'])),
                       GITHUB_WORKSPACE=str(tmp_path))
            subprocess.run(['bash', '-e', '-c', step['run']], cwd=tmp_path, env=env,
                           check=True, capture_output=True, timeout=5)
            expected = ['tools/ci_test_shards.py', 'go', '--index', str(index),
                        '--count', str(len(matrix['shard'])), '--deadline-seconds',
                        '660' if runner == 'Linux' else '1440']
            expected += [argument for module in modules for argument in ('--module', module)]
            assert json.loads(capture.read_text()) == expected


def test_macos_cross_compile_keeps_the_full_package_gate_in_the_smoke_job(tmp_path):
    """Exercise the relocated shell command, retaining every Linux package build."""
    jobs = yaml.safe_load(WORKFLOW.read_text())['jobs']
    assert not any(step.get('name') == 'Cross-compile Linux artifacts from Mac'
                   for name in ('go-unit-tests', 'go-unit-tests-linux')
                   for step in jobs[name]['steps'])
    job = jobs['macos-build']
    assert job['runs-on'] == 'macos-26-intel'
    assert job['needs'] == 'macos-release-packages'
    assert any(step.get('uses', '').startswith('actions/setup-go@') for step in job['steps'])
    step = next(step for step in job['steps']
                if step.get('name') == 'Cross-compile Linux artifacts from Mac')
    assert not step.get('continue-on-error', False)
    capture = tmp_path / 'cross-arguments.json'
    shim_dir = tmp_path / 'bin'
    shim_dir.mkdir()
    (tmp_path / 'go-hub').mkdir()
    shim = shim_dir / 'go'
    shim.write_text(f'#!{sys.executable}\nimport json, os, pathlib, sys\n'
                    'pathlib.Path(os.environ["CI_CAPTURE"]).write_text(json.dumps({'
                    '"args": sys.argv[1:], "goos": os.environ.get("GOOS"), '
                    '"goarch": os.environ.get("GOARCH")}))\n'
                    'sys.exit(int(os.environ.get("CI_GO_STATUS", "0")))\n')
    shim.chmod(0o755)
    env = dict(os.environ, PATH=str(shim_dir) + os.pathsep + os.environ['PATH'],
               CI_CAPTURE=str(capture), RUNNER_TEMP=str(tmp_path),
               GITHUB_WORKSPACE=str(tmp_path))
    subprocess.run(['bash', '-e', '-c', step['run']], cwd=tmp_path, env=env,
                   check=True, capture_output=True, timeout=5)
    actual = json.loads(capture.read_text())
    assert actual['args'][0] == 'build' and actual['args'][-1] == './...'
    assert actual['goos'] == 'linux' and actual['goarch'] == 'amd64'
    failed = subprocess.run(['bash', '-e', '-c', step['run']], cwd=tmp_path,
                            env=dict(env, CI_GO_STATUS='37'), capture_output=True, timeout=5)
    assert failed.returncode == 37


def _public_python_test_step(workflow):
    steps = [step for step in workflow['jobs']['public-python']['steps']
             if step.get('name') == 'Public source contract and CLI tests']
    assert len(steps) == 1, 'expected exactly one public Python test command'
    return steps[0]


def test_public_python_scope_flags_are_in_the_same_shell_command():
    workflow = yaml.safe_load(WORKFLOW.read_text())
    script = _public_python_test_step(workflow)['run']
    commands = [line.strip() for line in script.splitlines()]
    assert not any(line.startswith(('--ignore', '--deselect')) for line in commands)
    pytest_command = next(line for line in commands
                          if line.startswith('uv run python tools/ci_test_shards.py pytest '))
    arguments = shlex.split(pytest_command)
    matrix = workflow['jobs']['public-python']['strategy']['matrix']
    assert matrix['shard'] == list(range(6))
    assert arguments[arguments.index('--count') + 1] == '$SHARD_COUNT'
    assert _public_python_test_step(workflow)['env']['SHARD_COUNT'] == '${{ strategy.job-total }}'
    assert arguments[arguments.index('--index') + 1] == '$SHARD'
    assert arguments[arguments.index('--') + 1] == 'tests/'
    assert '--ignore=tests/test_release_workflow_contract.py' in pytest_command
    assert '--deselect=tests/test_completion_matrix.py::test_completion_matrix_commands_execute' in pytest_command

def test_private_website_inputs_are_absent_and_public_role_contract_remains():
    assert not (ROOT / 'website').exists()
    assert not (ROOT / 'tests/test_bezhands_site.py').exists()
    assert not (ROOT / 'tests/test_website_image_safety.py').exists()
    public_test = (ROOT / 'tests/test_bezhands_brand.py').read_text()
    assert 'test_installer_role_copy_names_two_components' in public_test
    assert 'GPTADMIN_INSTALL_ROLE' in public_test


def test_node_release_publishes_only_the_exact_commit_after_all_public_gates():
    workflow = (ROOT / '.github/workflows/publish-node-release.yml').read_text()
    assert "workflows: ['Public Product CI']" in workflow
    assert "tools/wait_ci_release.py success" in workflow
    assert workflow.index('verify_ci_release_artifacts') < workflow.index('git tag -f')
    assert workflow.index('git tag -f') < workflow.index('python3 tools/publish_node_release.py')
    assert "event == 'push'" in workflow
    assert "head_branch == 'main'" in workflow
    assert 'ref: ${{ github.event.workflow_run.head_sha }}' in workflow
    assert 'Require that the tested source is still public main' in workflow
    assert 'git fetch --no-tags origin main' in workflow
    assert 'Check for an unpublished Node version' in workflow
    assert 'gh api "repos/$GITHUB_REPOSITORY/releases?per_page=100"' in workflow
    assert '--source "$SOURCE_SHA"' in workflow
    assert 'contents: write' in workflow
    assert 'cancel-in-progress: false' in workflow


def test_haos_standby_release_runs_from_tested_public_source_and_uses_public_actions():
    workflow_path = ROOT / '.github/workflows/publish-haos-addon.yml'
    workflow = workflow_path.read_text()
    assert 'workflow_run:' not in workflow
    assert 'git@' not in workflow and 'git push' not in workflow
    assert 'contents: read' in workflow and 'ubuntu-latest' in workflow
    assert 'scripts/export_haos_app_repository.sh' in workflow
    assert "'.github/workflows/publish-haos-addon.yml'" not in workflow
    assert 'secrets.' not in workflow
    source_root = ROOT if (ROOT / 'deploy/server01/gptadmin_hub_standby/public_publish_image_workflow.yml').is_file() else ROOT.parent.parent
    addon_image = (source_root / 'deploy/server01/gptadmin_hub_standby/public_publish_image_workflow.yml').read_text()
    assert 'packages: write' in addon_image
    assert 'github.token' in addon_image
    assert addon_image.index('docker/login-action') < addon_image.index('Reject an existing immutable app image version')
    assert 'SOURCE.json' in addon_image
    assert 'docker buildx build' in addon_image
    assert 'refusing to overwrite' in addon_image
    assert 'secrets.' not in addon_image
    image_config = yaml.safe_load((source_root / 'deploy/server01/gptadmin_hub_standby/public_config.yaml').read_text())
    image_workflow = yaml.safe_load(addon_image)
    dockerfile = (source_root / 'deploy/server01/gptadmin_hub_standby/Dockerfile.public').read_text()
    assert image_config['image'] == image_workflow['env']['IMAGE_NAME'] == 'ghcr.io/megamen32/gptadmin-haos-addons'
    assert 'org.opencontainers.image.source="https://github.com/megamen32/gptadmin-haos-addons"' in dockerfile


def test_public_source_layout_allows_only_curated_marketplace(tmp_path):
    import subprocess
    import sys

    workflow = yaml.safe_load(WORKFLOW.read_text())
    script = _public_python_test_step(workflow)['run']
    guard = script.split("python3 - <<'PY'\n", 1)[1].split("\nPY\n", 1)[0]
    def check():
        return subprocess.run([sys.executable, '-c', guard], cwd=tmp_path,
                              capture_output=True).returncode
    assert check() == 0
    marketplace = tmp_path / '.agents/plugins/marketplace.json'
    marketplace.parent.mkdir(parents=True)
    marketplace.write_text('{}')
    assert check() == 0
    unexpected = tmp_path / '.agents/internal.txt'
    unexpected.write_text('private')
    assert check() != 0
    unexpected.unlink()
    marketplace.unlink()
    marketplace.symlink_to(tmp_path / 'missing.json')
    assert check() != 0
    marketplace.unlink()
    marketplace.write_text('{}')
    (tmp_path / 'private').mkdir()
    assert check() != 0


def test_first_apt_step_prunes_the_microsoft_package_source():
    # The runner image ships packages.microsoft.com, which at times answers 403 and fails apt-get update.
    jobs = yaml.safe_load(WORKFLOW.read_text())['jobs']
    for job in jobs.values():
        apt = [s for s in job.get('steps', []) if 'apt-get' in s.get('run', '') or '--with-deps' in s.get('run', '')]
        if apt:
            assert 'microsoft' in apt[0]['run'], job.get('name')



def test_rolling_node_upgrade_uses_one_dynamic_previous_release():
    workflow = yaml.safe_load(WORKFLOW.read_text())
    steps = [step for job in workflow["jobs"].values() for step in job.get("steps", [])]
    step, = [step for step in steps if "rolling upgrade from" in step.get("name", "")]
    assert step["if"] == "matrix.suite == 'restart-upgrade'"
    script = step["run"]
    assert 'tools/select_node_upgrade_base.py "$(cat VERSION)"' in script
    assert 'read -r tag sha archive' in script and 'releases/download/$tag/$archive' in script
    verification = r"""printf '%s  %s\n' "$sha" "$old/previous.tar.gz" | sha256sum --check"""
    extraction = 'tar -xzf "$old/previous.tar.gz" -C "$old" bin/'
    assert extraction in script.splitlines()
    assert script.index(verification) < script.index(extraction)
    assert """.git_commit | select(test("^[0-9a-f]{40}$"))""" in script
    assert """.build_version | tostring | select(test("^[0-9]+$"))""" in script
    commands = script.replace('\\\n', " ").splitlines()
    calls = [shlex.split(line) for line in commands if 'planned_replacement_controller.py' in line]
    warmed = [
        "python3", "-B", "tests/e2e/node/planned_replacement_controller.py",
        "$old/bin/gptadmin-node", "$fixture/bin/gptadmin-node", "$candidate",
        "--previous-version", "${tag##*v}", "--candidate-version", "$candidate_version",
    ]
    assert calls == [warmed, [*warmed, "--exercise-rollback"]]
    assert script.index(extraction) < script.index("planned_replacement_controller.py")
    assert "--upgrade-from" not in script and "ordered_mesh.py" not in script
    assert not re.search(r"v[0-9]{4}", script)
