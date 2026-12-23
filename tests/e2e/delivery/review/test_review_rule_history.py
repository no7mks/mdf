"""规则路径、完整重审、Recheck 首验与恢复。"""
from pathlib import Path

import pytest

from mdf_core.foundation.errors import MDFError
from mdf_core.lifecycle.delivery_state import digest
from mdf_core.reviewing.materials import prove_prp_bytes
from mdf_core.reviewing.rechecks import freeze_parent
from mdf_test_support import mdf, payload
from support_delivery import commit
from support_github_flow import error_of
from test_incremental_plan import started
from test_review_recheck import finish, packet, pointer, read, record, reviewed, save, sha
from .test_review_recheck_blockers import chain_file


def dispatch(exe, repo, full):
    left = sha(repo)
    (repo / 'src/own.py').write_text(left + '\n')
    commit(repo)
    opts = ('--verify-recheck', '--single-incremental', '--against', left)
    root = full / 'next'
    payload(packet(exe, repo, root, *opts))
    finish(exe, repo, root)
    return root, opts


def note(repo, ledger):
    with (ledger / 'objectives.md').open('a') as stream:
        stream.write('\n收口记录\n')
    commit(repo)


def test_first_accept_and_resume(python_exe, tmp_path):
    exe = python_exe
    repo, ledger, full = reviewed(exe, tmp_path)
    data = read(ledger / 'delivery.json')
    original = pointer(repo, ledger)
    path = chain_file(repo, original)
    for index in range(2):
        root, _ = dispatch(exe, repo, full)
        right = sha(repo)
        note(repo, ledger)
        before = read(path)
        opts = ('--stage', 'recheck')
        result = payload(packet(exe, repo, root, *opts))['result']
        assert result['review_head'] == right and result['checked_head'] == sha(repo)
        marker = root / 'recheck.json'
        valid = read(marker)
        assert valid['index'] == index
        after = read(path)
        for bad in [-1, False, 0.0, '0', None, index + 2, 1 - index]:
            save(marker, dict(valid, index=bad))
            blocked = packet(exe, repo, root, *opts)
            assert blocked.returncode and error_of(blocked)['error'] == 'invalid_review_report'
            assert read(path) == after
            if bad is False:
                with pytest.raises(MDFError):
                    freeze_parent(repo, data, sha(repo))
        save(marker, valid)
        save(path, before)
        with pytest.raises(MDFError):
            freeze_parent(repo, data, sha(repo))
        for _ in range(2):
            assert payload(packet(exe, repo, root, *opts))['result'] == result
            assert read(path) == after
        full = root
    note(repo, ledger)
    assert len(freeze_parent(repo, data, sha(repo))['review_rechecks']) == 2
    assert pointer(repo, ledger) == original


def with_rules(exe, tmp, stages, raw):
    _, repo, ledger = started(exe, tmp)
    rule = repo / raw
    rule.parent.mkdir(parents=True, exist_ok=True)
    rule.write_text('# 原规则\n')
    with (repo / '.mdf/manifest.yaml').open('a') as manifest:
        manifest.write('rules:\n' + ''.join(f'  {stage}: {raw}\n' for stage in stages))
    (repo / 'src/own.py').write_text('own\n')
    commit(repo)
    full = (tmp / 'full').resolve()
    payload(packet(exe, repo, full))
    finish(exe, repo, full)
    assert payload(record(exe, repo, full))['result']['recorded']
    return repo, ledger, full, rule


@pytest.mark.parametrize('stages,raw,linked', [
    (['code-review'], 'docs/system/review.md', True),
    (['design'], './docs/system/design.md', False),
    (['design', 'code-review'], '.agents//rules/review.md', True),
])
def test_full_rule_review(python_exe, tmp_path, stages, raw, linked):
    exe = python_exe
    repo, ledger, full, rule = with_rules(exe, tmp_path, stages, raw)
    old = pointer(repo, ledger)
    if linked:
        full, _ = dispatch(exe, repo, full)
        payload(packet(exe, repo, full, '--stage', 'recheck'))
    left = sha(repo)
    rule.write_text('# 新规则\n')
    commit(repo)
    nxt = full / 'next'
    blocked = packet(exe, repo, nxt, '--verify-recheck', '--single-incremental', '--against', left)
    assert blocked.returncode and error_of(blocked)['details']['reason'] == 'rules'
    preview = payload(mdf(exe, 'review-prepare', '--repo', str(repo), '--force'))['result']
    payload(packet(exe, repo, nxt, '--force'))
    saved = read(nxt / 'plan.json')
    assert saved['left'] == old['start'] == preview['left']
    changes = saved['plan']['rule_diffs']
    assert changes == preview['plan']['rule_diffs'] == read(nxt / 'shard-r1.json')['rule_diffs']
    assert changes[-1]['before']['content'] == '# 原规则\n'
    assert changes[-1]['after']['content'] == '# 新规则\n'
    finish(exe, repo, nxt)
    shard = nxt / 'shard-r1.json'
    original = shard.read_bytes()
    save(shard, dict(read(shard), rule_diffs=[]))
    assert record(exe, repo, nxt).returncode
    shard.write_bytes(original)
    assert payload(record(exe, repo, nxt))['result']['recorded']
    assert read(chain_file(repo, old))['archived']
    assert read(chain_file(repo, pointer(repo, ledger)))['links'] == []
    freeze_parent(repo, read(ledger / 'delivery.json'), sha(repo))


def test_resume_partial(python_exe, tmp_path):
    repo, _, full = reviewed(python_exe, tmp_path)
    root, opts = dispatch(python_exe, repo, full)
    before = files(root)
    payload(packet(python_exe, repo, root, *opts))
    assert files(root) == before


def files(root):
    return {p.relative_to(root): (p.read_bytes(), p.stat().st_mtime_ns) for p in root.rglob('*') if p.is_file()}


def test_status_in_milestone():
    old = b'---\nmilestone: "Fix status: ready parsing"\n# status: ready\nstatus: ready\n---\nstatus: ready\n'
    prove_prp_bytes(old, old.replace(b'\nstatus: ready', b'\nstatus: implemented', 1), 'a', 'b', 'b', 'p')


def sign(exe, repo, ledger, left, tmp):
    from mdf_core.reviewing.attempt import identity
    from mdf_core.reviewing.design_reviews import folder
    data = read(ledger / 'delivery.json')
    head = sha(repo)
    audit = payload(mdf(exe, 'fact-audit', '--repo', str(repo), '--against', left))
    context = audit['result']
    report = {k: context[k] for k in ('schema_version', 'mode', 'operation', 'against', 'worktree_sha256',
                                      'rules_sha256', 'context_sha256', 'paths', 'implementation_paths',
                                      'document_paths', 'related_documents')}
    report.update(findings=[], incomplete=[], warnings=[
        dict(index=i, disposition='accepted', evidence='仅修改标题')
        for i, _ in enumerate(context['audit']['warnings'])], decision='pass')
    files = {k: str(tmp.resolve() / f'{head}.{k}.json') for k in ('context', 'report', 'receipt', 'audit')}
    save(files['audit'], audit)
    save(files['context'], context)
    save(files['report'], report)
    assert not context['audit']['findings']
    receipt = payload(mdf(exe, 'fact-audit-report-check', '--repo', str(repo), '--context-file', files['context'],
                          '--report-file', files['report']))
    save(files['receipt'], receipt)
    path = folder(repo, data) / f'{left}..{head}.json'
    path.parent.mkdir(parents=True, exist_ok=True)
    save(path, dict(identity=identity(repo, data), left=left, head=head, reviewer='独立审阅者', evidence='design.md:1',
                    rationale='仅改标题，引用、契约、评审依据与已验实现均不变', decision='no_impact', **files))
    return path


@pytest.mark.parametrize('via', ['freeze', 'next', 'tail', 'ordinary'])
def test_design_history(python_exe, tmp_path, via):
    from mdf_core.reviewing.rechecks import check_frozen_parent
    exe = python_exe
    repo, ledger, full, rule = with_rules(exe, tmp_path, ['design'], './.agents//rules/design.md')
    data = read(ledger / 'delivery.json')
    old = pointer(repo, ledger)
    root, _ = dispatch(exe, repo, full)
    if via != 'tail':
        payload(packet(exe, repo, root, '--stage', 'recheck'))
    left = sha(repo)
    rule.write_text('# 设计\n')
    note(repo, ledger)
    if via == 'freeze':
        note(repo, ledger)
    right = sha(repo)
    statement = sign(exe, repo, ledger, left, tmp_path)
    note(repo, ledger)
    if via == 'tail':
        payload(packet(exe, repo, root, '--stage', 'recheck'))
        binding = read(chain_file(repo, old))['links'][0]
    elif via in ('next', 'ordinary'):
        if via == 'next':
            run, _ = dispatch(exe, repo, root)
            payload(packet(exe, repo, run, '--stage', 'recheck'))
        else:
            (repo / 'src/own.py').write_text('ordinary\n')
            commit(repo)
            run = root / 'next'
            payload(packet(exe, repo, run))
            finish(exe, repo, run)
            assert payload(record(exe, repo, run))['result']['recorded']
        binding = read(run / 'plan.json')['plan']
    else:
        source = Path(read(statement)['audit'])
        original = source.read_bytes()
        save(source, dict(read(source), mode='quick', semantic_review=False))
        with pytest.raises(MDFError, match='提供原 fact-audit --against'):
            freeze_parent(repo, data, sha(repo))
        source.write_bytes(original)
        binding = freeze_parent(repo, data, sha(repo))
    review, = binding['design_rule_reviews']
    assert review['left'] == left and review['head'] == right
    assert review['paths'] == ['.agents/rules/design.md']
    # freeze 直接复查首次成功冻结的快照，其他入口须另取合流父证据。
    base = sha(repo)
    snap = dict(base=base, **(binding if via == 'freeze' else freeze_parent(repo, data, base)))
    check_frozen_parent(repo, data, snap)
    original = read(statement)
    save(statement, dict(original, decision='unknown'))
    with pytest.raises(MDFError):
        check_frozen_parent(repo, data, snap)
    save(statement, original)
    audit = read(original['audit'])
    save(original['audit'], dict(audit, semantic_review=False))
    with pytest.raises(MDFError):
        check_frozen_parent(repo, data, snap)
    if via != 'ordinary':
        assert pointer(repo, ledger) == old


def test_switch_interrupted(python_exe, tmp_path, monkeypatch):
    exe = python_exe
    repo, ledger, full, rule = with_rules(exe, tmp_path, ['code-review'], './.agents/review.md')
    left = sha(repo)
    (repo / 'src/own.py').write_text('broken\n')
    commit(repo)
    root = full / 'next'
    payload(packet(exe, repo, root, '--verify-recheck', '--single-incremental', '--against', left))
    finish(exe, repo, root, finding=True)
    parent = sha(repo)
    (repo / 'src/own.py').write_text('repair\n')
    commit(repo)
    payload(packet(exe, repo, root / 'repair', '--against', parent, '--single-incremental'))
    before = files(root)
    old = read(root / 'plan.json')
    rule.write_text('新要求\n')
    commit(repo)
    assert packet(exe, repo, root, '--force').returncode
    assert files(root) == before
    stop = dict(stopped=True, identity=old['delivery'], plan_sha256=old['plan_sha256'], head=sha(repo),
                reason='规则变化', evidence='本次无 Hub 任务，原审阅者均已停止')
    save(full / 'review-stop.json', stop)
    archive = full / ('abandoned-' + digest(stop))
    rename = Path.rename
    for dest in (archive, root):
        def interrupt(path, target):
            if target == dest:
                raise OSError('模拟中断')
            return rename(path, target)

        with monkeypatch.context() as patch:
            patch.setattr(Path, 'rename', interrupt)
            assert packet(exe, repo, root, '--force').returncode
        assert files(root if dest == archive else archive) == before
    payload(packet(exe, repo, root, '--force'))
    after = files(root)
    assert files(archive) == before and not (root / 'repair').exists()
    new = read(root / 'plan.json')
    assert new['plan']['round_number'] == old['plan']['round_number']
    assert new['plan']['assigned_previous_findings']['r1'][0]['id'] == 'r2-r1-f1'
    payload(packet(exe, repo, root, '--force'))
    assert files(root) == after
    finish(exe, repo, root)
    assert payload(record(exe, repo, root))['result']['recorded']
    assert files(archive) == before
    freeze_parent(repo, read(ledger / 'delivery.json'), sha(repo))


def test_no_delivery(python_exe, tmp_path):
    from support_delivery import local_repo
    from mdf_test_support import git
    repo = local_repo(tmp_path)
    git(repo, 'checkout', '-qb', 'topic')
    left = sha(repo)
    (repo / 'src/own.py').write_text('x\n')
    commit(repo)
    root = tmp_path / 'run'
    opts = ('--verify-recheck', '--single-incremental', '--against')
    assert error_of(packet(python_exe, repo, root, *opts, left))['error'] == 'invalid_delivery'
    assert error_of(packet(python_exe, repo, root, *opts, 'no-such'))['error'] != 'invalid_delivery'
    assert not root.exists()
    payload(packet(python_exe, repo, root, '--against', left))


@pytest.mark.parametrize('broken', [False, True])
def test_feature_proof(python_exe, tmp_path, monkeypatch, broken):
    from mdf_core.lifecycle import consolidation, consolidate_proof
    from mdf_core.reviewing.materials import proof_path
    from test_review_recheck import prepare_materials
    exe = python_exe
    _, repo, ledger = started(exe, tmp_path)
    prp = repo / 'docs/proposals/prp-0001-service-health.md'
    prp.write_text(prp.read_text().replace('status: ready', 'status: ready\nmilestone: "Fix status: ready parsing"'))
    (repo / 'src/own.py').write_text('own\n')
    commit(repo)
    full = (tmp_path / 'run').resolve()
    payload(packet(exe, repo, full))
    finish(exe, repo, full)
    assert payload(record(exe, repo, full))['result']['recorded']
    prepare_materials(exe, repo, ledger)
    data = read(ledger / 'delivery.json')
    receipt = consolidation.record_path(repo, data['branch'])
    if broken:
        def fail_write(path, value):
            raise OSError('proof 写入中断')
        monkeypatch.setattr(consolidate_proof, 'write_json', fail_write)
    result = mdf(exe, 'consolidate', '--repo', str(repo))
    head = sha(repo)
    path = proof_path(repo, data, head)
    if broken:
        assert result.returncode and read(receipt)['pending'] and not path.exists()
        assert head in error_of(result)['message']
        return
    assert payload(result)['head'] == head
    refs = [dict(head=head, sha256=digest(read(path)))]
    assert read(receipt)['proofs'] == refs == freeze_parent(repo, data, head)['material_proofs']
    note(repo, ledger)
    payload(mdf(exe, 'consolidate', '--repo', str(repo), '--incremental'))
    assert read(receipt)['proofs'] == refs


@pytest.mark.parametrize('raw', ['tests/design.md', 'src/design.md', 'docs/system/design.md'])
def test_shared_role(python_exe, tmp_path, raw):
    exe = python_exe
    repo, ledger, full, rule = with_rules(exe, tmp_path, ['design'], raw)
    if raw.startswith('docs/'):
        modules = repo / '.mdf/modules.yaml'
        modules.write_text(modules.read_text().replace('    ignore: []', f'    contracts: ["{raw}"]\n    ignore: []'))
        commit(repo)
        full = full / 'next'
        payload(packet(exe, repo, full))
        finish(exe, repo, full)
        assert payload(record(exe, repo, full))['result']['recorded']
    root, _ = dispatch(exe, repo, full)
    payload(packet(exe, repo, root, '--stage', 'recheck'))
    left = sha(repo)
    rule.write_text('# 新要求\n')
    commit(repo)
    nxt = root / 'next'
    # 兼任测试或实现也不能把规则变化当作普通代码补审。
    blocked = error_of(packet(exe, repo, nxt, '--verify-recheck', '--single-incremental', '--against', left))
    assert blocked['error'] == 'invalid_review_report'
    assert blocked['details']['reason'] == 'rules' and blocked['details']['path'] == raw
    assert not nxt.exists()
    payload(packet(exe, repo, nxt, '--force'))
    plan = read(nxt / 'plan.json')['plan']
    shard = read(nxt / 'shard-r1.json')
    change, = plan['rule_diffs']
    assert shard['rule_diffs'] == [change]
    assert change['stage'] == 'design' and change['left'] == left and change['head'] == sha(repo)
    assert change['before']['path'] == change['after']['path'] == raw
    assert change['before']['content'] == '# 原规则\n' and change['after']['content'] == '# 新要求\n'
    if raw.startswith('docs/'):
        assert raw in plan['contract_changes'] and plan['boundaries']
        assert any(edge['kind'] == 'contract_change' and edge['contract'] == raw for edge in plan['boundaries'])
    else:
        assert raw in shard['paths']
    finish(exe, repo, nxt)
    assert payload(record(exe, repo, nxt))['result']['recorded']


def test_hub_switch(python_exe, tmp_path, monkeypatch):
    import json
    from support_hub import hub, ids, report
    from test_review_recheck import answer
    exe = python_exe
    repo, ledger, full, rule = with_rules(exe, tmp_path, ['design'], '.agents/design.md')
    root, _ = dispatch(exe, repo, full)
    req = tmp_path / 'hub.json'

    def send(round_id='r2'):
        saved = read(root / 'plan.json')
        save(req, dict(delivery_slug='service-health', round=round_id, instructions='只读', run_dir=str(root),
                       single_incremental=saved['plan']['single_incremental'],
                       **{k: saved[k] for k in ('left', 'head', 'snapshot_digest', 'plan_sha256')}))
        return hub(repo, 'dispatch', '--kind', 'code-review', '--slot', 'reviewer-1', '--external', 'all',
                   '--payload-file', req)

    task = send()['task']
    row = answer(hub(repo, 'claim', '--worker-id', 'one', '--role', 'reviewer', '--isolated')['shared']['payload']['packet'])
    payload(report(repo, dict(task, worker_id='one'), monkeypatch, body=json.dumps(row)))
    hub(repo, 'release', *ids(task))
    pending = send('active')['task']
    old = read(root / 'plan.json')
    rule.write_text('# 新规则\n')
    commit(repo)
    save(full / 'review-stop.json', dict(stopped=True, identity=old['delivery'], plan_sha256=old['plan_sha256'],
                                         head=sha(repo), reason='规则变化', evidence='原审阅者已交卷'))
    assert packet(exe, repo, root, '--force').returncode
    assert read(root / 'plan.json') == old
    hub(repo, 'release', *ids(pending))
    payload(packet(exe, repo, root, '--force'))
    new = send()
    assert new['created'] and new['task']['round'] != task['round']
    assert not send()['created']


def test_nested_pages_and_material_tail(python_exe, tmp_path):
    from test_review_recheck import answer, boundary
    from .test_review_recheck_blockers import _large_findings
    from support_review import adjudicate
    exe = python_exe
    repo, ledger, full = reviewed(exe, tmp_path)
    left = sha(repo)
    (repo / 'src/own.py').write_text('broken\n')
    commit(repo)
    root = full / 'next'
    payload(packet(exe, repo, root, '--verify-recheck', '--single-incremental', '--against', left))
    finish(exe, repo, root, finding=True)
    mid = root / 'repair'
    parent = sha(repo)
    (repo / 'src/own.py').write_text('partial\n')
    commit(repo)
    payload(packet(exe, repo, mid, '--single-incremental', '--against', parent))
    row = answer(read(mid / 'shard-r1.json'))
    row['handoff_digest']['boundary_hints'] = ['src/own.py:1']
    save(mid / 'reports/r1.json', row)
    payload(packet(exe, repo, mid, '--stage', 'boundary'))
    save(mid / 'reports/boundary.json', dict(boundary(read(mid / 'boundary-packet.json')), findings=_large_findings(3)))
    adjudicate(exe, repo, mid)
    last = mid / 'repair'
    parent = sha(repo)
    (repo / 'src/own.py').write_text('repaired\n')
    commit(repo)
    payload(packet(exe, repo, last, '--single-incremental', '--against', parent))
    finish(exe, repo, last)
    right = sha(repo)
    note(repo, ledger)
    summary = last / 'reports/boundary.json'
    page = last / 'reports/boundary-2.json'
    old = page.read_bytes()
    page.unlink()
    opts = ('--stage', 'recheck')
    assert packet(exe, repo, root, *opts).returncode and not summary.exists()
    page.write_bytes(old)
    result = payload(packet(exe, repo, root, *opts))['result']
    assert result['review_head'] == right and result['checked_head'] == sha(repo) and summary.is_file()
    summary.unlink()
    assert packet(exe, repo, root, *opts).returncode and not summary.exists()


@pytest.mark.parametrize('bad', [b'status : ready', b'status: "ready"', b'status: ready # note',
                                 b'status: ready\nstatus: ready', b'status: ready\nnested:\n  status: ready',
                                 b'status: ready\n"status": ready', b'status: ready\r', b'status: ready\n<<: *other'])
def test_invalid_status_shape(bad):
    raw = b'---\n' + bad + b'\n---\nbody\n'
    with pytest.raises(MDFError):
        prove_prp_bytes(raw, raw.replace(b'ready', b'implemented', 1), 'a', 'b', 'b', 'p')


def test_merge_design_snapshot_and_tail(python_exe, tmp_path):
    from mdf_core.lifecycle.target_integration import state_path
    from test_review_recheck import prepare_materials, integrate
    from .test_review_recheck_blockers import advance_target
    from test_review_integration import complete
    exe = python_exe
    repo, ledger, full, rule = with_rules(exe, tmp_path, ['design'], './.agents/design.md')
    root, _ = dispatch(exe, repo, full)
    payload(packet(exe, repo, root, '--stage', 'recheck'))
    left = sha(repo)
    rule.write_text('# 新标题\n')
    note(repo, ledger)
    statement = sign(exe, repo, ledger, left, tmp_path)
    prepare_materials(exe, repo, ledger)
    payload(mdf(exe, 'consolidate', '--repo', str(repo)))
    advance_target(tmp_path / 'repo', 'one')
    _, opts = integrate(exe, repo, tmp_path)
    state = read(state_path(repo, 'feature/service-health'))
    assert not state['review_bound'] and state['review_snapshot']['design_rule_reviews'][0]['left'] == left
    original = statement.read_bytes()
    statement.unlink()
    assert mdf(exe, 'incremental-integration', '--repo', str(repo)).returncode
    statement.write_bytes(original)
    run = root / 'next'
    payload(packet(exe, repo, run, *opts))
    finish(exe, repo, run)
    start = sha(repo)
    rule.write_text('# 另一标题\n')
    commit(repo)
    tail = sign(exe, repo, ledger, start, tmp_path)
    payload(packet(exe, repo, run, '--stage', 'verify'))
    assert read(run / 'verification.json')['design_rule_reviews'][0]['left'] == start
    payload(mdf(exe, 'consolidate', '--repo', str(repo), '--incremental'))
    body = tail.read_bytes()
    tail.unlink()
    assert complete(exe, repo).returncode
    tail.write_bytes(body)
    assert payload(complete(exe, repo))['completed']
    advance_target(tmp_path / 'repo', 'two')
    _, opts = integrate(exe, repo, tmp_path)
    payload(packet(exe, repo, run / 'next', *opts))


def test_target_switch_and_equivalent_spelling(python_exe, tmp_path):
    from mdf_core.reviewing.prepare import rule_changes
    exe = python_exe
    repo, ledger, full, rule = with_rules(exe, tmp_path, ['code-review'], './docs/system/review.md')
    manifest = repo / '.mdf/manifest.yaml'
    left = sha(repo)
    manifest.write_text(manifest.read_text().replace('./docs/system/', 'docs//system/'))
    commit(repo)
    equivalent = sha(repo)
    assert not rule_changes(repo, left, equivalent, False)
    new = repo / '.agents/next.md'
    new.parent.mkdir(exist_ok=True)
    new.write_text('# 新规则\n')
    manifest.write_text(manifest.read_text().replace('docs//system/review.md', './.agents//next.md'))
    commit(repo)
    assert rule_changes(repo, equivalent, sha(repo), False)
    nxt = full / 'next'
    payload(packet(exe, repo, nxt, '--force'))
    plan = read(nxt / 'plan.json')['plan']
    assert plan['rule_diffs'][-1]['before']['path'] == 'docs/system/review.md'
    assert plan['rule_diffs'][-1]['after']['path'] == '.agents/next.md'
    assert '.mdf/manifest.yaml' in read(nxt / 'shard-r1.json')['paths']
    finish(exe, repo, nxt)
    assert payload(record(exe, repo, nxt))['result']['recorded']
    manifest.write_text(manifest.read_text().replace('./.agents//next.md', 'docs/../.agents/next.md'))
    commit(repo)
    with pytest.raises(MDFError):
        rule_changes(repo, equivalent, sha(repo), False)


def test_recheck_live_last_and_hidden_code(python_exe, tmp_path):
    from stat import S_IMODE

    exe = python_exe
    repo, ledger, full = reviewed(exe, tmp_path)
    left = sha(repo)
    own = repo / 'src/own.py'
    own.write_text('broken\n')
    commit(repo)
    root = full / 'next'
    payload(packet(exe, repo, root, '--verify-recheck', '--single-incremental', '--against', left))
    finish(exe, repo, root, finding=True)
    parent = sha(repo)
    own.write_text('fixed\n')
    commit(repo)
    run = root / 'repair'
    own.chmod(0o644)
    before = S_IMODE(own.lstat().st_mode)
    assert before == 0o644
    payload(packet(exe, repo, run, '--single-incremental', '--against', parent))
    finish(exe, repo, run)
    own.chmod(0o600)
    assert S_IMODE(own.lstat().st_mode) == 0o600
    opts = ('--stage', 'recheck')
    error = error_of(packet(exe, repo, root, *opts))
    assert error['error'] == 'invalid_review_report' and f'{run} 审查计划或快照漂移' in error['message']
    assert not (root / 'recheck.json').exists()
    own.chmod(before)
    assert S_IMODE(own.lstat().st_mode) == before
    own.write_text('hidden\n')
    commit(repo)
    own.write_text('fixed\n')
    commit(repo)
    assert packet(exe, repo, root, *opts).returncode and not (root / 'recheck.json').exists()
