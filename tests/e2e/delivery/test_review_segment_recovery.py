"""连续修复的授权、延伸与中断恢复。"""
from pathlib import Path

import pytest

from mdf_test_support import mdf, payload
from support_delivery import commit
from support_github_flow import error_of
from test_incremental_plan import lib_module, started
from test_review_recheck import answer, boundary, finish, packet, read, reviewed, save, sha
from test_review_segments import advance, complete_root, dispatch


@pytest.mark.parametrize('late', [True, False])
def test_repair_move_never_authorizes_earlier_write(python_exe, tmp_path, late):
    exe = python_exe
    repo, _, full = reviewed(exe, tmp_path)
    root, left = full / 'next', sha(repo)
    a, b = repo / 'src/own.py', repo / 'src/unrelated.py'
    a.write_text('broken\n')
    commit(repo)
    dispatch(exe, repo, root, left)
    finish(exe, repo, root, finding=True)
    parent = sha(repo)
    if late:
        b.write_text('unrelated\n')
    else:
        a.rename(b)
        b.chmod(0o755)
    commit(repo)
    first = sha(repo)
    if late:
        a.replace(b)
    else:
        b.write_text('fixed\n')
    commit(repo)
    child = root / 'repair'
    sent = packet(exe, repo, child, '--single-incremental', '--against', parent)
    if late:
        assert sent.returncode and first in error_of(sent)['message'] and not child.exists()
        return
    folder = Path(payload(sent)['result']['recheck']['run_dir'])
    assert read(folder / 'plan.json')['plan']['exact_moves'] == {'src/own.py': 'src/unrelated.py'}
    finish(exe, repo, folder)
    finish(exe, repo, Path(advance(exe, repo, child)['run_dir']))
    assert advance(exe, repo, child)['action'] == 'accept'
    assert payload(packet(exe, repo, root, '--stage', 'recheck'))['result']['valid']


@pytest.mark.parametrize('temporary', [True, False])
def test_contract_consumer_removed_uses_window_trees(python_exe, tmp_path, temporary):
    exe = python_exe
    _, repo, _ = started(exe, tmp_path, extra_module=lib_module('default'))
    modules = repo / '.mdf/modules.yaml'
    modules.write_text(modules.read_text().replace('    ignore: []', '    contracts: ["src/api.py"]\n    ignore: []', 1))
    (repo / 'lib').mkdir(exist_ok=True)
    (repo / 'lib/use.py').write_text('old\n')
    consumer = repo / 'lib/temp.py'
    if not temporary:
        consumer.write_text('existed\n')
    (repo / 'src/api.py').write_text('old\n')
    commit(repo)
    root = complete_root(exe, repo, tmp_path)
    left = sha(repo)
    (repo / 'src/api.py').write_text('new\n')
    consumer.write_text('temporary\n')
    commit(repo)
    consumer.unlink()
    commit(repo)
    finish(exe, repo, Path(dispatch(exe, repo, root, left)['recheck']['run_dir']))
    second = Path(advance(exe, repo, root)['run_dir'])
    save(second / 'reports/r1.json', answer(read(second / 'shard-r1.json')))
    assert payload(packet(exe, repo, second, '--stage', 'boundary'))['result']['boundary_required']
    page = read(second / 'boundary-packet.json')
    edge, = page['boundaries']
    anchor, = [a for a in edge['cumulative']['anchors'] if a['side'] == 'consumer']
    assert anchor['path'] == edge['target_path'] == ('lib/use.py' if temporary else 'lib/temp.py')
    assert anchor['ref'] == (sha(repo) if temporary else left)
    row = boundary(page)
    row['checks'][0]['evidence'] = anchor['ref'] + ':' + anchor['path']
    save(second / 'reports/boundary.json', row)
    assert advance(exe, repo, root)['action'] == 'accept'
    assert payload(packet(exe, repo, root, '--stage', 'recheck'))['result']['valid']
