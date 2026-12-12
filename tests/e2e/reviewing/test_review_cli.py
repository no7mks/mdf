"""进程边界下的冻结范围与调用参数。"""
import json
import subprocess

from conftest import skill_dir
from mdf_test_support import git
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
    assert plan['mode'] == 'sharded' and plan['auto_switched']
    assert [e['kind'] for e in plan['boundaries']] == ['cross_shard_move']
    waived = prepare(['--no-capacity-guard'])
    assert waived['mode'] == 'standard' and waived['capacity_waived'] and waived['size']['over_capacity']
    assert not waived['slots'][0]['within_capacity']
    assert subprocess.run([*command, '--previous-plan', 'forged.json'], capture_output=True).returncode != 0
