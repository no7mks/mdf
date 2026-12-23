"""连续修复的逐段 Git 覆盖、来源、回放与真实 branch 失败。"""
import os
from pathlib import Path
from xml.etree import ElementTree

import pytest

from mdf_test_support import git, mdf, payload
from support_delivery import commit
from test_incremental_plan import started, lib_module
from test_review_recheck import (answer, boundary, fact_branch, finish, hub_round, integrate, packet, pointer, prepare_materials,
                                 read, record, reviewed, save, sha)
from .test_review_recheck_blockers import advance_target, chain_file, complete_merge


def dispatch(exe, repo, root, left):
    response = packet(exe, repo, root, '--verify-recheck', '--single-incremental', '--against', left)
    return payload(response)['result']


def advance(exe, repo, root):
    return payload(packet(exe, repo, root, '--stage', 'recheck-next'))['result']['recheck']


def complete_root(exe, repo, tmp_path):
    full = tmp_path.resolve() / 'full'
    payload(packet(exe, repo, full))
    finish(exe, repo, full)
    assert payload(record(exe, repo, full))['result']['recorded']
    return full / 'next'


def test_red_red_green_recheck_and_merge(python_exe, tmp_path, monkeypatch):
    exe = python_exe
    origin, repo, ledger = started(exe, tmp_path)
    modules = repo / '.mdf/modules.yaml'
    command = f"'{exe}' -B -m pytest -p no:cacheprovider tests/test_version.py --junitxml=$MDF_REPORT_DIR/r.xml"
    modules.write_text(modules.read_text().replace("echo '<testsuite><testcase/></testsuite>' > $MDF_REPORT_DIR/r.xml", command, 2))
    (repo / 'tests').mkdir(exist_ok=True)
    (repo / 'tests/test_version.py').write_text('from src.own import api_version\n\ndef test_version():\n    assert api_version() == 2\n')
    heads, exits = [], []
    for i, version in enumerate((1, 0, 2)):
        (repo / 'src/own.py').write_text(f'def api_version():\n    return {version}\n')
        commit(repo)
        heads.append(sha(repo))
        if i == 0:
            root = complete_root(exe, repo, tmp_path)
            assert read(root.parent / 'reports/r1.json')['findings'] == []
            recorded = pointer(repo, ledger)
        run = mdf(exe, 'verify', '--repo', str(repo), '--scope', 'branch')
        exits.append(run.returncode)
        report = ledger / 'verification-report.json'
        (tmp_path / f'verify-{i}.json').write_bytes(report.read_bytes())
        assert read(report)['scope'] == 'branch'
        suites = [row for row in read(report)['results'] if row['id'] in ('quick:default', 'smoke:default')]
        assert len(suites) == 2 and all(row['passed'] == (i == 2) for row in suites), run.stderr
        for row in suites:
            info = row.get('report') or row['details']['report']
            xml = (repo / info['path'] / 'r.xml').read_bytes()
            (tmp_path / f"{i}-{row['id'].split(':')[0]}.xml").write_bytes(xml)
            case = ElementTree.fromstring(xml).find(".//testcase[@name='test_version']")
            assert case is not None and (case.find('failure') is None) == (i == 2)
    assert exits == [1, 1, 0]
    commit(repo)
    first = dispatch(exe, repo, root, heads[0])['recheck']
    from mdf_core.workspace.gitutil import git_common_dir
    from mdf_core.lifecycle.delivery_state import digest
    runs = sorted((git_common_dir(repo) / 'mdf/verify-runs').glob('*/*/run.json'))
    assert [read(p)['head'] for p in runs] == heads
    assert [read(p)['exit_code'] for p in runs] == exits
    for i, p in enumerate(runs):
        assert read(p)['report_sha256'] == digest(read(tmp_path / f'verify-{i}.json'))
        assert len(list(p.parent.rglob('r.xml'))) == 2
    assert first['total'] == 3 and first['index'] == 0 and first['action'] == 'review_2a'
    assert dispatch(exe, repo, root, heads[0])['recheck'] == first
    for i in range(2):
        active = advance(exe, repo, root)
        folder = Path(active['run_dir'])
        assert folder == root / 'segments' / str(i)
        shard = read(folder / 'shard-r1.json')
        assert (shard['left'], shard['head']) == tuple(heads[i:i + 2])
        assert shard['paths'] == ['src/own.py']
        assert shard['round_number'] == i + 2
        if i == 0:
            hub_round(exe, repo, folder, tmp_path, monkeypatch)
        else:
            finish(exe, repo, folder)
        assert not (folder / 'boundary-packet.json').exists()
        assert packet(exe, repo, folder, '--stage', 'recheck').returncode
    assert advance(exe, repo, root)['action'] == 'accept'
    summary = read(root / 'segments.json')
    assert summary['last_review_index'] == 1 and len(summary['seals']) == 3 and summary['coverage_refs'] == []
    assert not (root / 'segments/2/plan.json').exists()
    accepted = payload(packet(exe, repo, root, '--stage', 'recheck'))['result']
    assert accepted['valid'] and accepted['checked_head'] == accepted['review_head'] == sha(repo)
    assert payload(packet(exe, repo, root, '--stage', 'recheck'))['result'] == accepted
    assert len(read(chain_file(repo, recorded))['links']) == 1
    fact_branch(exe, repo, ledger)
    prepare_materials(exe, repo, ledger)
    payload(mdf(exe, 'consolidate', '--repo', str(repo)))
    advance_target(origin, 'after continuous repair')
    _, opts = integrate(exe, repo, tmp_path)
    payload(packet(exe, repo, root / 'next', *opts))
    assert read(root / 'next/plan.json')['plan']['round_number'] == 4
    complete_merge(exe, repo, root / 'next')


def test_cancel_chmod_old_id_and_sealed_prefix(python_exe, tmp_path):
    exe = python_exe
    repo, _, full = reviewed(exe, tmp_path)
    root, left = full / 'next', sha(repo)
    path = repo / 'src/own.py'
    for mode in (0o755, 0o644):
        path.chmod(mode)
        commit(repo)
    assert not git(repo, 'diff', left, 'HEAD').stdout
    first = dispatch(exe, repo, root, left)['recheck']
    folder = Path(first['run_dir'])
    assert packet(exe, repo, root, '--stage', 'recheck-next', '--against', left).returncode
    assert packet(exe, repo, root, '--stage', 'recheck').returncode
    row, = read(folder / 'shard-r1.json')['changes']
    assert row['before_oid'] == row['after_oid'] and (row['old_mode'], row['new_mode']) == ('100644', '100755')
    finish(exe, repo, folder, finding=True)
    second = Path(advance(exe, repo, root)['run_dir'])
    assert packet(exe, repo, folder, '--stage', 'boundary').returncode
    shard = read(second / 'shard-r1.json')
    assert shard['changes'][0]['new_mode'] == '100644'
    assert [f['id'] for f in shard['assigned_previous_findings']] == ['r2-r1-f1']
    wrong = dict(answer(shard), previous_findings=[])
    save(second / 'reports/r1.json', wrong)
    assert packet(exe, repo, root, '--stage', 'recheck-next').returncode
    finish(exe, repo, second)
    assert advance(exe, repo, root)['action'] == 'accept'
    old = folder / 'reports/r1.json'
    stamp = old.stat().st_mtime_ns
    os.utime(old, ns=(stamp, stamp + 1000000000))
    assert packet(exe, repo, root, '--stage', 'recheck').returncode
    os.utime(old, ns=(stamp, stamp))
    assert payload(packet(exe, repo, root, '--stage', 'recheck'))['result']['valid']


def test_move_chmod_and_unrepresentable_neighbor(python_exe, tmp_path):
    exe = python_exe
    repo, _, full = reviewed(exe, tmp_path)
    root, left = full / 'next', sha(repo)
    moved = repo / 'src/moved.py'
    (repo / 'src/own.py').rename(moved)
    moved.chmod(0o755)
    commit(repo)
    (repo / 'src/extra.py').write_text('extra\n')
    commit(repo)
    assert 'recheck' not in dispatch(exe, repo, root, left)
    assert read(root / 'plan.json')['plan']['exact_moves'] == {'src/own.py': 'src/moved.py'}
    rows = read(root / 'shard-r1.json')['changes']
    assert {(r['path'], r['old_mode'], r['new_mode']) for r in rows} == {
        ('src/own.py', '100644', '000000'), ('src/moved.py', '000000', '100755'), ('src/extra.py', '000000', '100644')}
    finish(exe, repo, root)
    payload(packet(exe, repo, root, '--stage', 'recheck'))
    left = sha(repo)
    moved.write_bytes(b'\0binary')
    commit(repo)
    moved.write_text('fixed\n')
    commit(repo)
    failed = packet(exe, repo, root / 'next', '--verify-recheck', '--single-incremental', '--against', left)
    assert failed.returncode and 'mode' in failed.stderr
    assert not (root / 'next').exists()


@pytest.mark.parametrize('consumer', [True, False])
def test_contract_coverage_and_extension(python_exe, tmp_path, consumer):
    exe = python_exe
    _, repo, _ = started(exe, tmp_path, extra_module=lib_module('default'))
    modules = repo / '.mdf/modules.yaml'
    modules.write_text(modules.read_text().replace('    ignore: []', '    contracts: ["src/api.py"]\n    ignore: []', 1))
    (repo / 'lib').mkdir(exist_ok=True)
    (repo / 'lib/use.py').write_text('old\n')
    (repo / 'src/api.py').write_text('old\n')
    commit(repo)
    root = complete_root(exe, repo, tmp_path)
    left = sha(repo)
    other = repo / 'other.py'
    (repo / 'src/api.py').write_text('new\n')
    other.write_text('v1\n')
    commit(repo)
    if consumer:
        (repo / 'lib/use.py').write_text('new\n')
    other.write_text('v2\n')
    commit(repo)
    first = Path(dispatch(exe, repo, root, left)['recheck']['run_dir'])
    finish(exe, repo, first)
    second = Path(advance(exe, repo, root)['run_dir'])
    save(second / 'reports/r1.json', answer(read(second / 'shard-r1.json')))
    staged = payload(packet(exe, repo, second, '--stage', 'boundary'))['result']
    assert staged['boundary_required'] == consumer
    if consumer:
        page = read(second / 'boundary-packet.json')
        edge, = page['boundaries']
        assert edge['boundary_id'].startswith('cum:') and len(edge['cumulative']['origins']) == 2
        assert 'src/api.py' not in read(second / 'shard-r1.json')['paths']
        row = boundary(page)
        save(second / 'reports/boundary.json', row)
        assert packet(exe, repo, root, '--stage', 'recheck-next').returncode
        row['checks'][0]['evidence'] = 'lib/use.py:1'
        save(second / 'reports/boundary.json', row)
    assert advance(exe, repo, root)['action'] == 'accept'
    before = read(root / 'segments.json')
    assert len(before['coverage_refs']) == 1
    old_time = (first / 'seal.json').stat().st_mtime_ns
    other.write_text('v3\n')
    commit(repo)
    assert packet(exe, repo, root, '--stage', 'recheck-next').returncode
    third = Path(dispatch(exe, repo, root, left)['recheck']['run_dir'])
    assert third == root / 'segments/2'
    finish(exe, repo, third)
    assert not (third / 'boundary-packet.json').exists()
    assert advance(exe, repo, root)['action'] == 'accept'
    after = read(root / 'segments.json')
    source = after['seals'][0]['source']
    archive = root.parent / ('recheck-source-' + source['layer_plan_sha256'])
    assert (archive / 'segments/0/seal.json').stat().st_mtime_ns == old_time
    assert after['coverage_refs'][0]['boundary_id'] == before['coverage_refs'][0]['boundary_id']
    assert payload(packet(exe, repo, root, '--stage', 'recheck'))['result']['valid']


def test_unsealed_extension_keeps_2a_and_blocks_source_drift(python_exe, tmp_path):
    exe = python_exe
    repo, ledger, full = reviewed(exe, tmp_path)
    left, root = sha(repo), full / 'next'
    for version in ('v2', 'own'):
        (repo / 'src/own.py').write_text(version + '\n')
        commit(repo)
    first = Path(dispatch(exe, repo, root, left)['recheck']['run_dir'])
    finish(exe, repo, first)
    second = Path(advance(exe, repo, root)['run_dir'])
    path = second / 'reports/r1.json'
    row = answer(read(second / 'shard-r1.json'))
    row['handoff_digest']['boundary_hints'] = ['src/own.py:1']
    save(path, row)
    stamp = path.stat().st_mtime_ns
    assert advance(exe, repo, root)['action'] == 'boundary'
    (repo / 'src/own.py').write_text('v3\n')
    commit(repo)
    resumed = dispatch(exe, repo, root, left)['recheck']
    assert resumed['index'] == 1 and resumed['action'] == 'boundary'
    assert read(path) == row and path.stat().st_mtime_ns == stamp
    payload(packet(exe, repo, second, '--stage', 'boundary'))
    assert advance(exe, repo, root)['action'] == 'review_2b'
    page = read(second / 'boundary-packet.json')
    assert page['expected_boundary_ids'] == ['hint:r1:0']
    save(second / 'reports/boundary.json', boundary(page))
    third = Path(advance(exe, repo, root)['run_dir'])
    finish(exe, repo, third)
    assert advance(exe, repo, root)['action'] == 'accept'
    key = read(root / 'source.json')['layer_plan_sha256']
    original = full / ('recheck-source-' + key) / 'segments/0/changes.json'
    prior = original.stat().st_mtime_ns
    os.utime(original, ns=(prior, prior + 1000000000))
    assert packet(exe, repo, root, '--stage', 'recheck').returncode
    assert not read(chain_file(repo, pointer(repo, ledger)))['links']
    os.utime(original, ns=(prior, prior))
    assert payload(packet(exe, repo, root, '--stage', 'recheck'))['result']['valid']


def test_intermediate_mode_and_report_are_not_waived(python_exe, tmp_path):
    exe = python_exe
    repo, ledger, full = reviewed(exe, tmp_path)
    left, root = sha(repo), full / 'next'
    report = ledger / 'verification-report.md'
    report.write_text('# Verification\n')
    report.chmod(0o755)
    (repo / 'src/own.py').write_text('v2\n')
    commit(repo)
    bad = sha(repo)
    report.chmod(0o644)
    (repo / 'src/own.py').write_text('v3\n')
    commit(repo)
    failed = packet(exe, repo, root, '--verify-recheck', '--single-incremental', '--against', left)
    from support_github_flow import error_of
    details = error_of(failed)['details']
    assert details['commit'] == bad and details['reason'] == 'mode' and details['path'].endswith('verification-report.md')
    assert not root.exists()


def test_failed_run_cannot_be_relabelled(python_exe, tmp_path):
    exe = python_exe
    _, repo, ledger = started(exe, tmp_path)
    modules = repo / '.mdf/modules.yaml'
    modules.write_text(modules.read_text().replace('<testcase/>', '<testcase><failure/></testcase>', 1))
    (repo / 'src/own.py').write_text('own\n')
    commit(repo)
    root = complete_root(exe, repo, tmp_path)
    left = sha(repo)
    failed = mdf(exe, 'verify', '--repo', str(repo), '--scope', 'branch')
    assert failed.returncode == 1
    path = ledger / 'verification-report.json'
    report = read(path)
    quick = next(row for row in report['results'] if row['id'] == 'quick:default')
    assert not quick['passed'] and quick['log']
    quick['passed'] = True
    save(path, dict(report, all_passed=True))
    (repo / 'src/own.py').write_text('changed\n')
    commit(repo)
    refused = packet(exe, repo, root, '--verify-recheck', '--single-incremental', '--against', left)
    from support_github_flow import error_of
    assert refused.returncode and error_of(refused)['details']['reason'] == 'failed_run'
    assert not root.exists()


def test_incremental_recheck_keeps_failed_log_and_requires_case_coverage(python_exe, tmp_path):
    from copy import deepcopy
    from mdf_core.execution.verify_history import contradicts_failure
    from mdf_core.execution.verify_run import run_verify_command
    from mdf_core.reviewing.attempt import identity

    exe = python_exe
    _, repo, ledger = started(exe, tmp_path)
    modules = repo / '.mdf/modules.yaml'
    runner = f"'{exe}' -B -m pytest -p no:cacheprovider --junitxml=$MDF_REPORT_DIR/r.xml tests/test_version.py"
    modules.write_text(modules.read_text().replace("echo '<testsuite><testcase/></testsuite>' > $MDF_REPORT_DIR/r.xml", runner, 2))
    (repo / 'tests').mkdir(exist_ok=True)
    (repo / 'tests/test_version.py').write_text(
        'from src.own import version\n\n'
        'def test_failed():\n    assert version() == 2\n\n'
        'def test_affected():\n    assert version() > 0\n\n'
        'def test_constant():\n    assert 1 + 1 == 2\n')
    source = repo / 'src/own.py'
    source.write_text('def version():\n    return 1\n')
    commit(repo)
    root = complete_root(exe, repo, tmp_path)
    left = sha(repo)
    assert mdf(exe, 'verify', '--repo', str(repo), '--scope', 'branch').returncode == 1
    path = ledger / 'verification-report.json'
    report = read(path)
    delivery = identity(repo, read(ledger / 'delivery.json'))
    failed = [item for item in report['results'] if not item['passed']]
    assert {item['id'] for item in failed} == {'quick:default', 'smoke:default'}
    logs = {repo / item['log'] / 'r.xml' for item in failed}
    originals = {p: (p.read_bytes(), p.stat().st_mtime_ns) for p in logs}
    for item in failed:
        assert item['details']['exit_code'] == 1 and item['report']['failed'] == 1 and item['report']['passed'] == 2
    source.write_text('def version():\n    return 2\n')
    commit(repo)
    # 两套请求选题相同。每次只跑一个受影响 test，共用两份独立结果，未受影响项复用首轮。
    runs = [run_verify_command(repo, runner + '::' + name, entry='quick', junit=True) for name in ('test_failed', 'test_affected')]
    assert all(run['exit_code'] == 0 and run['report']['tests'] == 1 for run in runs)
    report['all_passed'] = True
    for item in failed:
        snapshot = deepcopy(item)
        reused = dict(case='tests/test_version.py::test_constant', report=item['log'], reason='常量断言不依赖 version')
        item.update(passed=True, incremental=dict(original=snapshot, runs=runs, reused=[reused], reason='失败项与同实现消费方'))
    for missing in ([], runs[:1], runs[1:]):
        incomplete = deepcopy(report)
        next(item for item in incomplete['results'] if item['id'] == 'quick:default')['incremental']['runs'] = missing
        assert contradicts_failure(repo, delivery, incomplete)
    forged = deepcopy(report)
    next(item for item in forged['results'] if item['id'] == 'quick:default')['incremental']['original']['passed'] = True
    assert contradicts_failure(repo, delivery, forged)
    changed = deepcopy(report)
    next(item for item in changed['results'] if item['id'] == 'quick:default')['details']['exit_code'] = 0
    assert contradicts_failure(repo, delivery, changed)
    save(path, report)
    commit(repo)
    first = dispatch(exe, repo, root, left)
    removed = deepcopy(report)
    item = next(item for item in removed['results'] if item['id'] == 'quick:default')
    del item['log'], item['incremental']
    assert contradicts_failure(repo, delivery, removed)
    junit = deepcopy(report)
    for item in junit['results']:
        if 'incremental' in item:
            case = ElementTree.parse(repo / item['log'] / 'r.xml').find(".//testcase[@name='test_constant']")
            item['incremental']['reused'][0]['case'] = case.get('classname') + '::test_constant'
    assert not contradicts_failure(repo, delivery, junit)
    for i, run in enumerate(runs):
        (repo / run['log']).rename(tmp_path / f'pruned-{i}')
    assert dispatch(exe, repo, root, left) == first
    finish(exe, repo, root)
    accepted = payload(packet(exe, repo, root, '--stage', 'recheck'))['result']
    assert accepted['valid'] and payload(packet(exe, repo, root, '--stage', 'recheck'))['result'] == accepted
    assert read(path) == report
    assert {p: (p.read_bytes(), p.stat().st_mtime_ns) for p in logs} == originals
    from mdf_core.workspace.gitutil import git_common_dir
    from support_github_flow import error_of
    source = next((git_common_dir(repo) / 'mdf/verify-runs').glob('*/*/.mdf/reports/*/r.xml'))
    backup = source.rename(tmp_path / 'saved-original.xml')
    drift = error_of(packet(exe, repo, root, '--stage', 'recheck'))
    assert drift['details']['reason'] == 'failure_source' and drift['details']['missing_receipt']
    backup.rename(source)
    assert payload(packet(exe, repo, root, '--stage', 'recheck'))['result'] == accepted


def test_recheck_tail_checks_final_playbook_failure_by_report(python_exe, tmp_path):
    from mdf_core.workspace.gitutil import git_common_dir
    from test_playbooks import _write_junit, _write_playbook, PLAYBOOK
    from support_github_flow import error_of
    exe = python_exe
    from mdf_test_support import write_release_objectives
    from support_delivery import local_repo
    origin = local_repo(tmp_path)
    git(origin, 'tag', 'v1.2.0', 'master')
    repo = Path(payload(mdf(exe, 'start', '--repo', str(origin), '--kind', 'release', '--version', '1.3.0',
                            '--objectives-file', str(write_release_objectives(tmp_path))))['worktree'])
    ledger = repo / 'changes/unreleased/1.3.0'
    _write_playbook(repo, 'env/deploy.md', '[release]')
    (repo / 'src/own.py').write_text('before\n')
    commit(repo)
    root = complete_root(exe, repo, tmp_path)
    left = sha(repo)
    (repo / 'src/own.py').write_text('after\n')
    commit(repo)
    dispatch(exe, repo, root, left)
    finish(exe, repo, root)
    pending = payload(mdf(exe, 'verify', 'branch', '--repo', str(repo)))['result']['pending']
    directory = pending['report_dir']
    _write_junit(repo, directory, 'release', [(PLAYBOOK, 'S01', True), (PLAYBOOK, 'S02', False)])
    assert mdf(exe, 'verify', 'branch', '--record', directory, '--repo', str(repo)).returncode == 1
    path = ledger / 'verification-report.json'
    report = read(path)
    item = report['results'][-1]
    assert item['playbook'] == PLAYBOOK and not item['passed'] and 'log' not in item
    item['passed'] = True
    save(path, dict(report, all_passed=True))
    commit(repo)
    refused = packet(exe, repo, root, '--stage', 'recheck')
    assert refused.returncode and error_of(refused)['details']['reason'] == 'failed_run'
    assert not (root / 'recheck.json').exists()
    saved = list((git_common_dir(repo) / 'mdf/verify-runs').glob('*/*/.mdf/reports/*/agent.xml'))
    assert len(saved) == 1 and saved[0].read_bytes() == (repo / directory / 'agent.xml').read_bytes()


@pytest.mark.parametrize('regressed', [True, False])
def test_incremental_latest_case_result_and_readonly_replay(python_exe, tmp_path, regressed):
    pair_history(python_exe, tmp_path, regressed, mixed=not regressed)


def test_incremental_bound_sources_never_regenerated(python_exe, tmp_path):
    pair_history(python_exe, tmp_path, False, mixed=False)


def pair_history(python_exe, tmp_path, regressed, *, mixed):
    from copy import deepcopy
    from mdf_core.execution.verify_run import run_verify_command
    from mdf_core.foundation.errors import MDFError
    from mdf_core.workspace.gitutil import git_common_dir
    exe = python_exe
    _, repo, ledger = started(exe, tmp_path)
    modules = repo / '.mdf/modules.yaml'
    runner = f"'{exe}' -B -m pytest -p no:cacheprovider --junitxml=$MDF_REPORT_DIR/r.xml tests/test_pair.py"
    modules.write_text(modules.read_text().replace("echo '<testsuite><testcase/></testsuite>' > $MDF_REPORT_DIR/r.xml", runner, 1))
    (repo / 'tests').mkdir(exist_ok=True)
    (repo / 'tests/test_pair.py').write_text('from src.own import a, b\n\ndef test_a():\n    assert a\n\ndef test_b():\n    assert b\n')
    source = repo / 'src/own.py'
    source.write_text('a = b = False\n')
    commit(repo)
    root = complete_root(exe, repo, tmp_path)
    left = sha(repo)
    assert mdf(exe, 'verify', 'branch', '--repo', str(repo)).returncode == 1
    path = ledger / 'verification-report.json'
    report = read(path)
    quick = next(item for item in report['results'] if item['id'] == 'quick:default')
    assert quick['report']['failed'] == 2
    runs = []

    def retry(a, b, selector, exit_code):
        source.write_text(f'a = {a}\nb = {b}\n')
        commit(repo)
        try:
            run = run_verify_command(repo, runner + selector, entry='quick', junit=True)
        except MDFError as exc:
            run = exc.details
        assert run['exit_code'] == exit_code
        runs.append(run)

    retry(True, False, '' if mixed else '::test_a', 1 if mixed else 0)
    if regressed:
        retry(False, False, '::test_a', 1)
    retry(not regressed, True, '::test_b', 0)
    reuse = dict(case='tests/test_pair.py::test_a', report=runs[0]['log'], reason='末次只改 b')
    quick.update(passed=True, incremental=dict(original=deepcopy(quick), runs=runs, reused=[reuse], reason='逐项复测'))
    save(path, dict(report, all_passed=True))
    commit(repo)
    first = packet(exe, repo, root, '--verify-recheck', '--single-incremental', '--against', left)
    if regressed:
        from support_github_flow import error_of
        assert first.returncode and error_of(first)['details']['reason'] == 'failed_run'
        return
    current = payload(first)['result']['recheck']
    while current['action'] == 'review_2a':
        finish(exe, repo, Path(current['run_dir']))
        current = advance(exe, repo, root)
    assert current['action'] == 'accept'
    opts = ('--stage', 'recheck')
    accepted = payload(packet(exe, repo, root, *opts))['result']
    history = git_common_dir(repo) / 'mdf/verify-runs'
    saved, = history.glob('*/*/incremental-*')
    index, = history.glob('*/failures/*.json')
    for target in (saved, index):
        backup = target.rename(tmp_path / target.name)
        assert packet(exe, repo, root, *opts).returncode and not target.exists()
        backup.rename(target)
        assert payload(packet(exe, repo, root, *opts))['result'] == accepted
    for i, run in enumerate(runs):
        (repo / run['log']).rename(tmp_path / f'cleaned-{i}')
    assert payload(packet(exe, repo, root, *opts))['result'] == accepted


@pytest.mark.parametrize('entry', ['build', 'lint'])
def test_incremental_non_test_needs_real_logs(python_exe, tmp_path, entry):
    from copy import deepcopy
    from mdf_core.execution.verify_history import contradicts_failure
    from mdf_core.execution.verify_run import run_verify_command
    from mdf_core.reviewing.attempt import identity
    _, repo, ledger = started(python_exe, tmp_path)
    modules = repo / '.mdf/modules.yaml'
    modules.write_text(modules.read_text().replace(f'{entry}: "true"', f'{entry}: "test -f src/ready.py"'))
    commit(repo)
    assert mdf(python_exe, 'verify', 'branch', '--repo', str(repo)).returncode == 1
    report = read(ledger / 'verification-report.json')
    delivery = identity(repo, read(ledger / 'delivery.json'))
    item = next(row for row in report['results'] if row['entry'] == entry)
    assert not item['passed']
    (repo / 'src/ready.py').write_text('ready = True\n')
    commit(repo)
    fresh = run_verify_command(repo, item['command'], entry=entry, lint_checks=entry == 'lint')
    item.update(passed=True, incremental=dict(original=deepcopy(item), runs=[dict(fresh, log='.mdf/reports/missing')], reused=[], reason='已修复'))
    report['all_passed'] = True
    assert contradicts_failure(repo, delivery, report)
    item['incremental']['runs'] = [fresh]
    assert not contradicts_failure(repo, delivery, report)
    (repo / fresh['log']).rename(tmp_path / 'pruned-log')
    assert not contradicts_failure(repo, delivery, report)
