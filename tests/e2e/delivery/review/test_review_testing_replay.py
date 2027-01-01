"""升级后历史重放沿用旧轮选集，新 repair 使用当前测试说明页规则。"""
import json
import os
import subprocess
import tarfile
from io import BytesIO
from pathlib import Path

import pytest

from mdf_core.foundation.errors import MDFError
from mdf_core.lifecycle.delivery_state import digest
from mdf_core.reviewing.replay import replay_repair_ancestry
from mdf_test_support import payload
from support_delivery import commit
from test_incremental_plan import started
from test_review_recheck import answer, finish, packet, read, record, save, sha

OLD = '0048757a24c6369cfb83b505952a9941b9760c82'
ROOT = Path(__file__).resolve().parents[4]
PAGE = 'docs/system/testing/jev-compatibility.md'
GUIDE = 'docs/system/testing/conventions.md'


def stamp(root):
    return {p.relative_to(root).as_posix(): (p.read_bytes(), p.stat().st_mtime_ns)
            for p in Path(root).rglob('*') if p.is_file()}


def old_cli(python_exe, tmp_path):
    dest = tmp_path / 'old-core'
    dest.mkdir()
    archive = subprocess.run(['git', '-C', str(ROOT), 'archive', OLD, 'skills/mdf'],
                             check=True, capture_output=True)
    with tarfile.open(fileobj=BytesIO(archive.stdout)) as tar:
        tar.extractall(dest, filter='data')
    return dest / 'skills/mdf/scripts/mdf.py'


def old_mdf(python_exe, script, *args):
    proc = subprocess.run([python_exe, '-B', str(script), *args], text=True, capture_output=True)
    return proc


def old_payload(proc):
    assert proc.returncode == 0, proc.stderr
    return json.loads(proc.stdout)


def write_page(repo, path, body):
    target = repo / path
    target.parent.mkdir(parents=True, exist_ok=True)
    target.write_text(
        f'---\ntitle: {target.stem}\ndoc_type: system-testing\nevidence:\n  - path: GLOSSARY.md\n---\n\n{body}\n',
        encoding='utf-8')


def fill(python_exe, script, repo, run, finding=None):
    run = Path(run)
    reports = run / 'reports'
    reports.mkdir(exist_ok=True)
    for shard_path in sorted(run.glob('shard-*.json')):
        row = answer(read(shard_path))
        if finding and row['slot_id'] == 'r1':
            row['findings'] = [finding]
        save(reports / f"{row['slot_id']}.json", row)
    staged = old_payload(old_mdf(python_exe, script, 'review-packet', '--repo', str(repo),
                                 '--output-dir', str(run), '--stage', 'boundary'))
    if staged['result']['boundary_required']:
        packet_row = read(run / 'boundary-packet.json')
        checks = [dict(boundary_id=key, result='ok', evidence='src/own.py:1')
                  for key in packet_row['expected_boundary_ids']]
        previous = [dict(id=item['id'], state='resolved', evidence=item.get('path', 'src/own.py') + ':1')
                    for item in packet_row.get('assigned_previous_findings', [])]
        save(reports / 'boundary.json', dict(
            packet_sha256=packet_row['packet_sha256'], id='boundary', rules_sha256=packet_row['rules_sha256'],
            checks=checks, executed=True, independence_degraded=False, findings=[],
            previous_findings=previous, incomplete=[]))
    if finding:
        req = dict(plan_sha256=read(run / 'plan.json')['plan_sha256'], previous_sha256=None, basis='核实测试说明',
                   adjudications=[dict(id=finding['id'], decision='accepted', reason='说明需修订',
                                       evidence=[finding['evidence']], needs_reproduction=False,
                                       impact_priority=finding['priority'], disposition='must_fix', impact_basis='',
                                       reproduction='static', reproduction_result='静态证据，未构造红测',
                                       processing_priority=min(3, finding['priority'] + 1))],
                   closures=[])
        path = run.parent / 'adj.json'
        save(path, req)
        old_payload(old_mdf(python_exe, script, 'review-packet', '--repo', str(repo), '--output-dir', str(run),
                            '--stage', 'adjudicate', '--adjudications-file', str(path)))


def finding(fid, path, line=1):
    return dict(id=fid, priority=2, path=path, line=line, trigger='读取', impact='错误', evidence=f'{path}:{line}')


def replay(repo, folder):
    return replay_repair_ancestry(repo, folder, historical=True, aggregate=False, write_summary=False)


def test_historical_replay_keeps_old_selection(python_exe, tmp_path):
    exe = python_exe
    script = old_cli(exe, tmp_path)
    _, repo, ledger = started(exe, tmp_path)
    write_page(repo, PAGE, '# Jev 兼容\n\n说明页正文。')
    (repo / 'src/own.py').write_text('own = 1\n')
    commit(repo)
    full = (tmp_path / 'full').resolve()
    old_payload(old_mdf(exe, script, 'review-packet', '--repo', str(repo), '--output-dir', str(full)))
    saved = read(full / 'plan.json')
    paths = [p for slot in saved['plan']['slots'] for p in slot['paths']]
    assert PAGE not in paths and 'testing_changes' not in saved['plan']
    fill(exe, script, repo, full)
    old_payload(old_mdf(exe, script, 'review-record', '--repo', str(repo), '--against', saved['left'],
                        '--head', saved['head'], '--run-dir', str(full)))
    before = stamp(full)
    outcome = replay(repo, full)
    assert outcome.record['plan_sha256'] == saved['plan_sha256']
    assert stamp(full) == before

    (repo / 'src/own.py').write_text('own = 2\n')
    commit(repo)
    nxt = full / 'next'
    old_payload(old_mdf(exe, script, 'review-packet', '--repo', str(repo), '--output-dir', str(nxt)))
    fill(exe, script, repo, nxt, finding=finding('r2-r1-f1', 'src/own.py'))
    parent = sha(repo)
    (repo / 'src/own.py').write_text('own = 3\n')
    commit(repo)
    repair = nxt / 'repair'
    old_payload(old_mdf(exe, script, 'review-packet', '--repo', str(repo), '--output-dir', str(repair),
                        '--against', parent, '--single-incremental'))
    fill(exe, script, repo, repair)
    nxt_plan = read(nxt / 'plan.json')
    old_payload(old_mdf(exe, script, 'review-record', '--repo', str(repo), '--against', nxt_plan['left'],
                        '--head', sha(repo), '--run-dir', str(nxt)))
    chain = stamp(full)
    leaf = replay(repo, repair)
    assert leaf.record['plan_sha256'] == read(repair / 'plan.json')['plan_sha256']
    assert stamp(full) == chain

    plan_path, shard_path, receipt = full / 'plan.json', full / 'shard-r1.json', full / 'reports/r1.json'
    original = {p: (p.read_bytes(), p.stat()) for p in (plan_path, shard_path, receipt)}

    def restore(path):
        raw, st = original[path]
        path.write_bytes(raw)
        os.utime(path, ns=(st.st_atime_ns, st.st_mtime_ns))

    save(plan_path, dict(read(plan_path), plan_sha256='0' * 64))
    with pytest.raises(MDFError, match='漂移'):
        replay(repo, full)
    restore(plan_path)
    save(shard_path, dict(read(shard_path), paths=[]))
    with pytest.raises(MDFError, match='分片|漂移'):
        replay(repo, full)
    restore(shard_path)
    save(receipt, dict(read(receipt), incomplete=['tamper']))
    with pytest.raises(MDFError):
        replay(repo, full)
    restore(receipt)
    replay(repo, repair)
    assert stamp(full) == chain
    assert ledger.exists()


def test_unverified_repair_redispatch_selects_testing_page(python_exe, tmp_path):
    exe = python_exe
    script = old_cli(exe, tmp_path)
    _, repo, ledger = started(exe, tmp_path)
    write_page(repo, PAGE, '# Jev 兼容\n\n说明页正文。')
    (repo / 'src/own.py').write_text('own = 1\n')
    guide = repo / GUIDE
    line = len(guide.read_text().splitlines())
    commit(repo)
    full = (tmp_path / 'full').resolve()
    old_payload(old_mdf(exe, script, 'review-packet', '--repo', str(repo), '--output-dir', str(full)))
    fill(exe, script, repo, full, finding=finding('r1-r1-f1', GUIDE, line))
    parent = sha(repo)
    guide.write_text(guide.read_text() + '\n修订说明。\n')
    commit(repo)
    repair = full / 'repair'
    old_payload(old_mdf(exe, script, 'review-packet', '--repo', str(repo), '--output-dir', str(repair),
                        '--against', parent, '--single-incremental'))
    old_paths = [p for slot in read(repair / 'plan.json')['plan']['slots'] for p in slot['paths']]
    assert GUIDE not in old_paths
    before = stamp(repair)
    retry = packet(exe, repo, repair, '--against', parent, '--single-incremental')
    assert retry.returncode and ('漂移' in retry.stderr or '不匹配' in retry.stderr or '输入不同' in retry.stderr)
    assert stamp(repair) == before
    archive = tmp_path / 'repair-archive'
    repair.rename(archive)
    payload(packet(exe, repo, repair, '--against', parent, '--single-incremental'))
    part = read(repair / 'shard-r1.json')
    assert GUIDE in part['paths'] and part['testing_diffs']
    row = answer(part)
    changed = len(guide.read_text().splitlines())
    row['previous_findings'] = [dict(id='r1-r1-f1', state='resolved', evidence=f'{GUIDE}:{changed} 已修订说明')]
    save(repair / 'reports/r1.json', row)
    payload(packet(exe, repo, repair, '--stage', 'boundary'))
    assert stamp(archive) == before
    assert ledger.exists()


def test_rule_change_still_requires_full_review(python_exe, tmp_path):
    exe = python_exe
    script = old_cli(exe, tmp_path)
    _, repo, _ = started(exe, tmp_path)
    write_page(repo, PAGE, '# Jev 兼容\n\n说明页正文。')
    (repo / 'src/own.py').write_text('own = 1\n')
    commit(repo)
    full = (tmp_path / 'full').resolve()
    old_payload(old_mdf(exe, script, 'review-packet', '--repo', str(repo), '--output-dir', str(full)))
    fill(exe, script, repo, full)
    saved = read(full / 'plan.json')
    old_payload(old_mdf(exe, script, 'review-record', '--repo', str(repo), '--against', saved['left'],
                        '--head', saved['head'], '--run-dir', str(full)))
    (repo / 'AGENTS.md').write_text((repo / 'AGENTS.md').read_text() + '\n规则变化。\n')
    commit(repo)
    nxt = full / 'next'
    payload(packet(exe, repo, nxt))
    saved_next = read(nxt / 'plan.json')
    start = read(repo / 'changes/unreleased/service-health/delivery.json')['start_commit']
    assert saved_next['left'] == start and saved_next['plan']['rules_changed']
    finish(exe, repo, nxt)
    assert payload(record(exe, repo, nxt))['result']['recorded']


def reseal(row):
    body = {key: value for key, value in row.items() if key != 'packet_sha256'}
    row['packet_sha256'] = digest(body)
    return row


def test_saved_shard_protocol_tamper_is_rejected(python_exe, tmp_path):
    exe = python_exe
    _, repo, _ = started(exe, tmp_path)
    (repo / 'src/own.py').write_text('own = 1\n')
    commit(repo)
    full = (tmp_path / 'full').resolve()
    payload(packet(exe, repo, full))
    finish(exe, repo, full)
    payload(record(exe, repo, full))
    shard_path, receipt = full / 'shard-r1.json', full / 'reports/r1.json'
    original_shard, original_receipt = read(shard_path), read(receipt)
    replay(repo, full)

    tampered = dict(original_shard, rules=dict(original_shard['rules'], mdf=original_shard['rules']['mdf'] + '\n篡改'))
    save(shard_path, reseal(tampered))
    save(receipt, dict(original_receipt, packet_sha256=tampered['packet_sha256']))
    with pytest.raises(MDFError, match='分片|漂移'):
        replay(repo, full)
    save(shard_path, original_shard)
    save(receipt, original_receipt)

    tampered = dict(original_shard, rules_content_sha256='0' * 64)
    save(shard_path, reseal(tampered))
    save(receipt, dict(original_receipt, packet_sha256=tampered['packet_sha256']))
    with pytest.raises(MDFError, match='分片|漂移'):
        replay(repo, full)
    save(shard_path, original_shard)
    save(receipt, original_receipt)

    save(shard_path, dict(original_shard, packet_sha256='0' * 64))
    with pytest.raises(MDFError, match='分片|漂移'):
        replay(repo, full)
    save(shard_path, original_shard)
    replay(repo, full)
