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
    assert plan['mode'] == 'standard' and plan['max_shards'] == 1
    assert plan['exact_moves'] == {'src/service.py': 'src/z.py'}
    assert prepare(['--max-shards', '3'])['mode'] == 'standard'
    for args in (['--no-capacity-guard'], ['--max-shards', '0'], ['--max-shards', '2', '--max-shards', '3']):
        assert subprocess.run([*command, *args], capture_output=True).returncode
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
    assert packet['slot']['paths'] == ['src/service.py'] and 'diff' not in packet
    assert packet['plan_sha256'] == json.loads(result.stdout)['result']['plan_sha256']
    payload = tmp_path / 'dispatch.json'
    payload.write_text(json.dumps(dict(run_dir=str(run), delivery_slug='demo', instance='one', round='first', instructions='只读审查',
                                       **{k: saved[k] for k in ('left', 'head', 'plan_sha256', 'snapshot_digest')})))
    dispatch = subprocess.run([*cli, 'hub', 'dispatch', '--repo', str(repo), '--kind', 'code-review', '--slot', 'reviewer-1',
                               '--payload-file', str(payload), '--no-external'], text=True, capture_output=True)
    assert dispatch.returncode != 0 and json.loads(dispatch.stderr)['error'] == 'detached_head'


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
    assert result.returncode == 0 and json.loads((root / 'plan.json').read_text())['isolated']
