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


@pytest.mark.parametrize('same', [True, False])
def test_extend_single_packet_keeps_old_findings(python_exe, tmp_path, same):
    exe = python_exe
    repo, _, full = reviewed(exe, tmp_path)
    root, left = full / 'next', sha(repo)
    (repo / 'src/own.py').write_text('first\n')
    commit(repo)
    dispatch(exe, repo, root, left)
    finish(exe, repo, root, finding=True)
    original = (root / 'reports/r1.json').read_bytes()
    (repo / ('src/own.py' if same else 'src/other.py')).write_text('second\n')
    commit(repo)
    assert packet(exe, repo, root, '--single-incremental', '--against', left).returncode
    sent = dispatch(exe, repo, root, left)
    assert sent == dispatch(exe, repo, root, left)
    folder = Path(sent['recheck']['run_dir']) if same else root
    shard = read(folder / 'shard-r1.json')
    assert [item['id'] for item in shard['assigned_previous_findings']] == ['r2-r1-f1']
    assert shard['round_number'] == 3
    key = read(root / 'source.json')['layer_plan_sha256']
    archived = full / ('recheck-source-' + key)
    assert (archived / 'reports/r1.json').read_bytes() == original
    finish(exe, repo, folder)
    if same:
        finish(exe, repo, Path(advance(exe, repo, root)['run_dir']))
        assert advance(exe, repo, root)['action'] == 'accept'
    assert payload(packet(exe, repo, root, '--stage', 'recheck'))['result']['valid']


def two_steps(exe, tmp_path):
    repo, _, full = reviewed(exe, tmp_path)
    left, root = sha(repo), full / 'next'
    for version in ('first', 'second'):
        (repo / 'src/own.py').write_text(version + '\n')
        commit(repo)
    finish(exe, repo, Path(dispatch(exe, repo, root, left)['recheck']['run_dir']))
    second = Path(advance(exe, repo, root)['run_dir'])
    return repo, root, left, second


@pytest.mark.parametrize('must_fix', [True, False])
def test_extend_unsealed_boundary_never_drops_verdict(python_exe, tmp_path, must_fix):
    from support_review import adjudicate
    exe = python_exe
    repo, root, left, second = two_steps(exe, tmp_path)
    row = answer(read(second / 'shard-r1.json'))
    row['handoff_digest']['boundary_hints'] = ['src/own.py:1']
    save(second / 'reports/r1.json', row)
    payload(packet(exe, repo, second, '--stage', 'boundary'))
    receipt = boundary(read(second / 'boundary-packet.json'))
    receipt['checks'][0]['result'] = 'finding'
    receipt['findings'] = [dict(id='r3-boundary-f1', priority=1 if must_fix else 2, path='src/own.py',
                                line=1, trigger='回滚', impact='误加载', evidence='src/own.py:1')]
    save(second / 'reports/boundary.json', receipt)
    adjudicate(exe, repo, second)
    original = (second / 'adjudications.json').read_bytes()
    assert not (second / 'seal.json').exists()
    (repo / 'src/other.py').write_text('after\n')
    commit(repo)
    next_step = dispatch(exe, repo, root, left)['recheck']
    if must_fix:
        assert next_step['action'] == 'repair'
        assert (second / 'adjudications.json').read_bytes() == original
        assert packet(exe, repo, root, '--stage', 'recheck').returncode
        return
    assert next_step['index'] == 2
    third = Path(next_step['run_dir'])
    old, = read(third / 'plan.json')['plan']['assigned_previous_findings']['boundary']
    assert old['id'] == 'r3-boundary-f1'
    assert read(third / 'plan.json')['plan']['parent_adjudications']['boundary'][old['id']]['disposition'] == 'follow_up'
    key = read(root / 'source.json')['layer_plan_sha256']
    assert (root.parent / ('recheck-source-' + key) / 'segments/1/adjudications.json').read_bytes() == original
