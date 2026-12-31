"""测试说明、真实执行配置和直接父轮说明修复的 CLI 覆盖。"""
import pytest

from mdf_core.foundation.errors import MDFError
from mdf_core.lifecycle.delivery_state import locate
from mdf_core.reviewing.materials import material_gap
from mdf_test_support import FIXTURE, SUITE_OK, mdf, payload
from support_delivery import commit
from support_review import adjudicate
from test_incremental_execution import begin, check_smart, integrate, smart
from test_incremental_plan import plan, started
from test_review_recheck import (answer, fact_branch, finish, packet, prepare_materials, read, recheck, record,
                                 reviewed, save, sha)

GUIDE = 'docs/system/testing/conventions.md'
SUITE = 'docs/system/testing/billing.md'


def test_recheck_then_testing_fact_can_catch_up(python_exe, tmp_path):
    exe = python_exe
    repo, ledger, full = reviewed(exe, tmp_path)
    left = sha(repo)
    (repo / 'src/own.py').write_text('fixed\n')
    commit(repo)
    recheck(exe, repo, left, full)
    base = sha(repo)
    guide = repo / GUIDE
    guide.write_text(guide.read_text() + '\n补充测试目的。\n')
    commit(repo)
    result = plan(exe, repo, '--base', base)
    assert result['verify']['action'] == result['review']['action'] == 'skip'
    assert result['fact']['facts'] == [GUIDE]
    fact_branch(exe, repo, ledger)
    prepare_materials(exe, repo, ledger)
    payload(mdf(exe, 'catch-up', '--repo', str(repo)))


def test_named_commands_in_plan_and_next(python_exe, tmp_path):
    exe = python_exe
    _, repo, _ = started(exe, tmp_path)
    modules = repo / '.mdf/modules.yaml'
    modules.write_text(modules.read_text().replace('named: []', 'named: [billing]'))
    doc = repo / SUITE
    doc.write_text('---\ncommand: fallback\ncommands: [first, second]\n---\n测试目的和用例构成。\n')
    commit(repo)
    full = tmp_path / 'full'
    payload(packet(exe, repo, full))
    finish(exe, repo, full)
    assert payload(record(exe, repo, full))['result']['recorded']
    base = sha(repo)
    doc.write_text(doc.read_text().replace('commands: [first, second]\n', ''))
    commit(repo)
    result = plan(exe, repo, '--base', base)
    assert result['review']['action'] == 'focused' and result['review']['paths'] == [SUITE]
    assert result['verify']['action'] == 'smart' and result['verify']['paths'] == [SUITE]
    with pytest.raises(MDFError) as blocked:
        material_gap(repo, base, sha(repo), locate(repo)[1])
    assert blocked.value.details['reason'] == 'config'
    assert blocked.value.details['commit'] == sha(repo) and blocked.value.details['path'] == SUITE
    nxt = full / 'next'
    payload(packet(exe, repo, nxt))
    part = read(nxt / 'shard-r1.json')
    assert part['paths'] == [SUITE] and part['slot']['diff_bytes'] > 0
    assert '-commands: [first, second]' in part['testing_diffs'][0]['diff']
    finish(exe, repo, nxt)
    assert payload(record(exe, repo, nxt))['result']['recorded']


def test_repair_only_the_reported_testing_page(python_exe, tmp_path):
    exe = python_exe
    _, repo, _ = started(exe, tmp_path)
    (repo / 'src/own.py').write_text('own\n')
    doc = repo / GUIDE
    doc.write_text(doc.read_text() + '\n错误说明\n')
    commit(repo)
    full = tmp_path / 'full'
    payload(packet(exe, repo, full))
    part = read(full / 'shard-r1.json')
    assert GUIDE not in part['paths']
    row = answer(part)
    line = len(doc.read_text().splitlines())
    row['findings'] = [dict(id='r1-r1-f1', priority=2, path=GUIDE, line=line, trigger='读取', impact='错误',
                            evidence=f'{GUIDE}:{line}')]
    save(full / 'reports/r1.json', row)
    payload(packet(exe, repo, full, '--stage', 'boundary'))
    adjudicate(exe, repo, full)
    base = sha(repo)
    doc.write_text(doc.read_text().replace('错误说明\n', ''))
    commit(repo)
    repair = full / 'repair'
    payload(packet(exe, repo, repair, '--single-incremental', '--against', base))
    part = read(repair / 'shard-r1.json')
    assert part['paths'] == [GUIDE] and not part['assigned_previous_findings'][0]['untouched_path']
    assert '-错误说明' in part['testing_diffs'][0]['diff'] and part['testing_diffs'][0]['lines']['deleted'] == [line]
    row = answer(part)
    for location in (f'{GUIDE}:1', 'docs/system/testing/index.md:1'):
        row['previous_findings'][0]['evidence'] = location
        save(repair / 'reports/r1.json', row)
        assert '实际变化行' in packet(exe, repo, repair, '--stage', 'boundary').stderr
    row['previous_findings'][0]['evidence'] = f'{GUIDE}:{line} 已删除错误说明'
    save(repair / 'reports/r1.json', row)
    payload(packet(exe, repo, repair, '--stage', 'boundary'))
    assert payload(record(exe, repo, full))['result']['recorded']


def test_upstream_suite_command_review_and_verify(python_exe, tmp_path):
    exe = python_exe
    modules = (FIXTURE / '.mdf/modules.yaml').read_text().replace('named: []', 'named: [billing]')
    doc = f'---\ntitle: billing\ndoc_type: system-testing\nevidence:\n  - path: src/service.py\ncommand: "{SUITE_OK}"\n---\n\n目的与测试用例构成。\n'
    other, repo, _ = begin(exe, tmp_path, {'.mdf/modules.yaml': modules, SUITE: doc},
                           local={'src/own.py': 'own = 1\n'}, reviewed=True)
    base = sha(repo)
    test = 'grep -q healthy src/service.py'
    (other / SUITE).write_text(doc.replace(SUITE_OK, f'{test} && {SUITE_OK}'))
    (other / GUIDE).write_text((other / GUIDE).read_text() + '\n说明变更。\n')
    commit(other)
    result = integrate(exe, repo, base, sha(other))
    assert result['review']['paths'] == result['verify']['paths'] == [SUITE]
    assert result['fact']['facts'] == sorted([SUITE, GUIDE])
    path = tmp_path / 'review.json'
    save(path, result['review'])
    nxt = tmp_path / 'full/next'
    payload(packet(exe, repo, nxt, '--single-incremental', '--against', base, '--paths-file', str(path)))
    part = read(nxt / 'shard-r1.json')
    assert part['paths'] == [SUITE] and test in part['testing_diffs'][0]['diff']
    finish(exe, repo, nxt)
    assert payload(packet(exe, repo, nxt, '--stage', 'verify'))['result']['valid']
    check_smart(repo, result, test, smart(exe, repo, result, test))
    assert payload(mdf(exe, 'verify', 'billing', '--repo', str(repo)))['result']['all_passed']


def test_boundary_repair_receives_only_direct_page(python_exe, tmp_path):
    from test_review_packets import boundary
    exe = python_exe
    _, repo, _ = started(exe, tmp_path)
    (repo / 'src/own.py').write_text('own\n')
    commit(repo)
    full = tmp_path / 'full'
    payload(packet(exe, repo, full))
    row = answer(read(full / 'shard-r1.json'))
    row['handoff_digest']['boundary_hints'] = ['src/own.py:1']
    save(full / 'reports/r1.json', row)
    payload(packet(exe, repo, full, '--stage', 'boundary'))
    page = boundary(read(full / 'boundary-packet.json'))
    page['checks'][0].update(result='finding', evidence=GUIDE + ':8')
    page['findings'] = [dict(id='r1-boundary-f1', priority=2, path=GUIDE, line=8, trigger='读取', impact='错误',
                             evidence=GUIDE + ':8')]
    save(full / 'reports/boundary.json', page)
    adjudicate(exe, repo, full)
    base = sha(repo)
    for path in (GUIDE, 'docs/system/testing/index.md'):
        (repo / path).write_text((repo / path).read_text() + '\n补充说明\n')
    commit(repo)
    repair = full / 'repair'
    payload(packet(exe, repo, repair, '--single-incremental', '--against', base))
    part = read(repair / 'shard-r1.json')
    assert part['paths'] == [GUIDE] and not part['assigned_previous_findings']
    save(repair / 'reports/r1.json', answer(part))
    payload(packet(exe, repo, repair, '--stage', 'boundary'))
    page = read(repair / 'boundary-packet.json')
    assert page['testing_diffs'] == part['testing_diffs']
    assert [f['id'] for f in page['assigned_previous_findings']] == ['r1-boundary-f1']
    row = boundary(page)
    row['previous_findings'] = [dict(id='r1-boundary-f1', state='resolved', evidence=f'{GUIDE}:{len((repo / GUIDE).read_text().splitlines())}')]
    save(repair / 'reports/boundary.json', row)
    assert '无关改动' in record(exe, repo, full).stderr
