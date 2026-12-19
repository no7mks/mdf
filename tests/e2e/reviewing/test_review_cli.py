"""进程边界下的冻结范围与调用参数。"""
import json
import subprocess

from conftest import skill_dir
from mdf_test_support import git, mdf
from support_delivery import commit, local_repo


def test_standalone_cli_capacity_and_exact_move(tmp_path, python_exe):
    repo = local_repo(tmp_path)
    base = git(repo, 'rev-parse', 'HEAD').stdout.strip()
    (repo / 'src/service.py').rename(repo / 'src/z.py')
    for i in range(25):
        (repo / f'src/t{i}.py').write_text('hidden_in_stdout = True\n')
    commit(repo)
    command = [python_exe, '-B', str(skill_dir('mdf') / 'scripts/mdf.py'), 'review-prepare', '--repo', str(repo), '--against', base]

    def prepare(extra):
        response = subprocess.check_output([*command, *extra], text=True)
        assert 'hidden_in_stdout' not in response
        return json.loads(response)['result']['plan']

    plan = prepare([])
    assert plan['mode'] == 'standard' and not plan['auto_switched'] and len(plan['slots']) == 1
    assert plan['exact_moves'] == {'src/service.py': 'src/z.py'} and not plan['boundaries']
    waived = prepare(['--no-capacity-guard'])
    assert waived['mode'] == 'standard' and waived['capacity_waived'] and waived['size']['over_capacity']
    assert not waived['slots'][0]['within_capacity']
    assert subprocess.run([*command, '--previous-plan', 'forged.json'], capture_output=True).returncode != 0


def test_detached_against_packet_does_not_authorize_hub(tmp_path, python_exe):
    repo = local_repo(tmp_path)
    base = git(repo, 'rev-parse', 'HEAD').stdout.strip()
    (repo / 'src/service.py').write_text('detached_change = True\n')
    commit(repo)
    git(repo, 'checkout', '--detach')
    head = git(repo, 'rev-parse', 'HEAD').stdout.strip()
    run = tmp_path / 'run'
    cli = [python_exe, '-B', str(skill_dir('mdf') / 'scripts/mdf.py')]
    cmd = [*cli, 'review-packet', '--repo', str(repo), '--against', base, '--output-dir', str(run)]
    result = subprocess.run(cmd, text=True, capture_output=True)
    assert result.returncode == 0, result.stderr
    saved = json.loads((run / 'plan.json').read_text())
    packet = json.loads((run / 'shard-r1.json').read_text())
    assert saved['left'] == base and saved['head'] == head and saved['delivery'] is None
    assert packet['paths'] == ['src/service.py'] and 'diff' not in packet and 'detached_change' not in str(packet)
    assert '+detached_change = True' in git(repo, 'diff', packet['left'], packet['head'], '--', *packet['paths']).stdout
    assert packet['plan_sha256'] == json.loads(result.stdout)['result']['plan_sha256']
    payload = tmp_path / 'dispatch.json'
    payload.write_text(json.dumps(dict(run_dir=str(run), delivery_slug='demo', instance='one', round='first', instructions='只读审查',
                                       **{k: saved[k] for k in ('left', 'head', 'plan_sha256', 'snapshot_digest')})))
    dispatch = subprocess.run([*cli, 'hub', 'dispatch', '--repo', str(repo), '--kind', 'code-review', '--slot', 'reviewer-1',
                               '--payload-file', str(payload), '--no-external'], text=True, capture_output=True)
    assert dispatch.returncode != 0 and json.loads(dispatch.stderr)['error'] == 'detached_head'


def test_missing_fixed_blob_rejects_complete_receipt(tmp_path, python_exe):
    from support_review import shard
    repo = local_repo(tmp_path)
    base = git(repo, 'rev-parse', 'HEAD').stdout.strip()
    (repo / 'src/service.py').write_text('fixed = True\n')
    commit(repo)
    run = tmp_path / 'run'
    cmd = [python_exe, 'review-packet', '--repo', str(repo), '--output-dir', str(run)]
    assert not mdf(*cmd, '--against', base).returncode
    packet = json.loads((run / 'shard-r1.json').read_text())
    row = shard(packet['slot'], packet['rules_sha256'])
    (run / 'reports/r1.json').write_text(json.dumps(dict(row, packet_sha256=packet['packet_sha256'])))
    oid = git(repo, 'rev-parse', packet['head'] + ':src/service.py').stdout.strip()
    blob = repo / '.git/objects' / oid[:2] / oid[2:]
    blob.rename(tmp_path / 'saved')
    try:
        assert mdf(*cmd, '--stage', 'boundary').returncode
    finally:
        (tmp_path / 'saved').rename(blob)
    assert not mdf(*cmd, '--stage', 'boundary').returncode


def test_review_overhead_propagates_git_failure(tmp_path, python_exe, monkeypatch):
    from mdf_core.hub import envelope
    repo = local_repo(tmp_path)
    root = tmp_path / 'run'
    original = envelope.git

    def broken_branch(repo, *args, **kwargs):
        if args == ('branch', '--show-current'):
            return original(repo, 'branch', '--invalid-option', **kwargs)
        return original(repo, *args, **kwargs)

    monkeypatch.setattr(envelope, 'git', broken_branch)
    result = mdf(python_exe, 'review-packet', '--repo', str(repo), '--against', 'HEAD', '--output-dir', str(root))
    assert result.returncode and json.loads(result.stderr)['error'] == 'command_failed'
    assert not root.exists()


def test_against_export_and_hint_require_exact_checks(tmp_path, python_exe):
    from mdf_test_support import payload
    from support_review import passing
    repo = local_repo(tmp_path)
    (repo / 'src/service.py').write_text('value = 1\n')
    commit(repo)
    ctx = tmp_path / 'context.json'
    report = tmp_path / 'report.json'
    payload(mdf(python_exe, 'review-context', '--repo', str(repo), '--against', 'HEAD~1', '--output-file', str(ctx)))
    value = passing(json.loads(ctx.read_text()))
    handoff = value['shard_reports'][0]['handoff_digest']
    handoff['exported_changes'] = ['src/service.py:1 消费者已适配']

    def check():
        report.write_text(json.dumps(value))
        return mdf(python_exe, 'review-report-check', '--context-file', str(ctx), '--report-file', str(report))

    assert payload(check())['result']['valid'] and not value['boundary_review']['executed']
    handoff['boundary_hints'] = ['src/service.py:1 动态路由未核实']
    assert check().returncode
    checks = [dict(boundary_id='hint:r1:0', result='ok', evidence='src/service.py:1')]
    value['boundary_review'].update(executed=True, checks=checks)
    assert payload(check())['result']['valid']
    checks.append(dict(checks[0], boundary_id='export:r1:0'))
    assert check().returncode
