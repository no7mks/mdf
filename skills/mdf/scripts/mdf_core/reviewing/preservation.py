"""同一交付的 next 改走完整审查时，原子保全未验派发及其线索。"""
import hashlib
from pathlib import Path

from mdf_core.hub.envelope import snapshot
from mdf_core.hub.store import hub_root, transaction
from mdf_core.lifecycle.delivery_state import digest, read_json, write_json
from mdf_core.workspace.gitutil import git_is_clean
from mdf_core.workspace.merge_policy import ancestor
from .attempt import active as active_attempt, identity, states
from .evidence import (
    EvidenceSession,
    current_session,
    json_equal,
    read_recorded_json,
    require_same_evidence,
    verify_originals,
)
from .incremental_route import old_findings
from .report import require, take_receipt, validate_slot
from .superseded import partial_boundary
from .worktree import sha


def inventory(root, *, session=None):
    require(root.is_dir() and not root.is_symlink(), f'须恢复原目录 {root}')
    active = session or current_session()
    if active is not None:
        active.record_dir_identity(root, consumer='preserved_switch')
    files = {}
    for p in sorted(root.rglob('*')):
        require(not p.is_symlink() and (p.is_file() or p.is_dir()), f'保全目录含特殊路径 {p}')
        require(p.name not in {'next', 'verification.json', 'recheck.json'}, f'已验或已有后继，须原入口续办 {p}')
        if p.is_dir():
            if active is not None:
                active.record_dir_identity(p, consumer='preserved_switch')
        elif p.is_file():
            files[str(p.relative_to(root))] = [p.stat().st_mtime_ns, hashlib.sha256(p.read_bytes()).hexdigest()]
            if active is not None:
                active.record_file(p, consumer='preserved_switch')
    return digest(files)


def check_scene(repo, data, root, info, anchor):
    from .history import instance_pointer
    from .rechecks import last_parent, reject_after_merge
    require(git_is_clean(repo) and sha(repo, 'HEAD') == info['head'], '转完整轮现场已变化')
    pointer = instance_pointer(repo, data)
    require(pointer and json_equal(last_parent(repo, data, pointer), anchor) and str(root.parent) == anchor['last'],
            '转完整轮原父已变化')
    reject_after_merge(repo, data, anchor['head'])
    for _, _, state, _ in states(repo, data):
        for key in ('review_binding', 'previous_review', 'superseded'):
            link = state.get(key) or {}
            if link:
                path = Path(link['run_dir']).resolve()
                require(path != root and root not in path.parents and link.get('plan_sha256') not in info['plans'],
                        f'合流仍引用 {path}，须原入口续办')


def collect_chain(repo, source, original, prior, *, session=None):
    """单轮线性逐层验原输入和已有回执，未验收的 resolved 不关闭父轮旧项。"""
    from .adjudication import summaries
    from .boundaries import obligations
    from .local_context import boundary_input, validate_repair
    from .replay import prepare_layer, verify_prepared_layer

    active = session or current_session(repo)
    retained = summaries(prior)
    findings = old_findings(prior)
    plans, failed, folder, orig = [], {}, source, original
    parent = None
    while True:
        saved = read_recorded_json(folder / 'plan.json', active, consumer='preserved_switch')
        require(not saved.get('review_snapshot') and not saved.get('integration_repair')
                and not saved['context_file'] and not saved['dirty'], f'不能移动在途绑定 {folder}')
        ctx, record = prepare_layer(
            repo,
            folder,
            saved['request'],
            None,
            session=active,
            saved=saved,
            historical=True,
            original=orig,
            direct_parent=parent,
        )
        if folder != source:
            validate_repair(repo, ctx['repair_parent'], ctx['previous_report'], record)
        plans.append(saved['plan_sha256'])
        expected = set()
        reports = folder / 'reports'
        require(not reports.is_symlink() and reports.is_dir(), f'缺失回执目录 {reports}')
        report_files = sorted(reports.glob('*.json'))
        if active is not None:
            active.record_dir_members(reports, '*.json', [p.name for p in report_files], consumer='preserved_switch')
        for slot in saved['plan']['slots']:
            key = slot['slot_id']
            file = reports / (key + '.json')
            if file.exists():
                raw_row = read_recorded_json(file, active, consumer='preserved_switch')
                row = take_receipt(raw_row, ctx['packets'][key], complete=False)
                validate_slot(ctx, slot, row)
                findings.update((f['id'], f) for f in row['findings'])
                expected.add(key)
        boundary_files = sorted(folder.glob('boundary-*.json'))
        if (folder / 'boundary-packet.json').exists():
            reviewers, batch = boundary_input(repo, folder, ctx)
            require(batch, '旧边界输入不符')
            found, checks = partial_boundary(ctx, folder, batch, expected)
            if active is not None:
                for bfile in boundary_files:
                    active.record_file(bfile, consumer='preserved_switch')
                active.record_dir_members(folder, 'boundary-*.json', [p.name for p in boundary_files],
                                          consumer='preserved_switch')
                for rfile in report_files:
                    active.record_file(rfile, consumer='preserved_switch')
            findings.update((f['id'], f) for f in found)
            for check in checks:
                if check['result'] == 'finding':
                    key = check['boundary_id']
                    edge = next(e for e in obligations(saved['plan'], reviewers) if e['boundary_id'] == key)
                    failed[key] = dict(edge=edge, check=check)
        else:
            require(not boundary_files, '旧包缺少边界索引')
            if active is not None:
                active.record_absence('boundary_packet_absent', str(folder / 'boundary-packet.json'),
                                      consumer='preserved_switch')
                active.record_dir_members(folder, 'boundary-*.json', [], consumer='preserved_switch')
        require(expected == {p.stem for p in report_files}, '旧包回执无法归属')
        verdict_file = folder / 'adjudications.json'
        repair_dir = folder / 'repair'
        require(not verdict_file.is_symlink() and not repair_dir.is_symlink(), f'保全目录含特殊路径 {folder}')
        decided = verdict_file.exists()
        child = repair_dir.exists()
        if decided or child:
            rec, rep, _ = verify_prepared_layer(
                repo,
                folder,
                ctx,
                record,
                session=active,
                historical=True,
                aggregate=False,
                write_summary=False,
                repair_validated=(folder != source),
            )
            parent = (rec, rep)
            if decided:
                retained.update(summaries(rep))
        elif active is not None:
            active.record_absence('no_adjudications', str(verdict_file), consumer='preserved_switch')
        if not child:
            if active is not None:
                active.record_absence('no_repair', str(repair_dir), consumer='preserved_switch')
                if not decided:
                    active.record_edge(
                        'preserved_leaf', str(folder), str(folder.parent) if folder != source else None,
                        left=record['left'], head=record['head'], dirty=record['dirty'], is_repair=(folder != source),
                    )
            break
        folder = repair_dir
        orig = orig / 'repair'
    previous = dict(
        prior,
        reviewers=[],
        adjudications=[],
        retained_adjudications=retained,
        boundary_review=dict(findings=list(findings.values()), checks=[v['check'] for v in failed.values()]),
    )
    return previous, plans, list(failed.values())


def collect(repo, source, original, prior):
    """兼容入口：单轮归约校验保全旧包链。"""
    return collect_chain(repo, source, original, prior)


def inspect_preserved_switch(repo, root, data, anchor, prior, saved, *, session=None):
    """在单次观察会话内完成切换停止依据、归档清单、规则变化与旧包链核验。"""
    active = session or current_session(repo)
    bound = saved['plan'].get('abandoned') if saved else None
    if saved and not bound:
        return prior, None
    journal = root.parent / '.review-switch.json'
    require(not journal.is_symlink(), '切换路径不得为 symlink')
    if journal.exists() and not saved:
        pending = read_recorded_json(journal, active, consumer='preserved_switch')
    else:
        pending = {}
        if not saved and not journal.exists() and active is not None:
            active.record_absence('no_switch_journal', str(journal), consumer='preserved_switch')
    info = bound or pending.get('abandoned')
    if not info and not (root / 'plan.json').exists():
        return prior, None
    if not info:
        old = read_recorded_json(root / 'plan.json', active, consumer='preserved_switch')
        require(all(k in old for k in ('head', 'plan_sha256', 'parent', 'delivery', 'request')),
                f'{root} 旧包来源不明，须恢复原派发记录')
        if old['head'] == sha(repo, 'HEAD'):
            return prior, None
        stop_file = root.parent / 'review-stop.json'
        require(stop_file.is_file() and not stop_file.is_symlink(), f'{root} 已占用，须原入口续办或提供停止依据 {stop_file}')
        proof = read_recorded_json(stop_file, active, consumer='preserved_switch')
        archive = root.parent / ('abandoned-' + digest(proof))
        require(not archive.exists() and not archive.is_symlink(), f'保全目录冲突 {archive}')
        if active is not None:
            active.record_absence('archive_absent', str(archive), consumer='preserved_switch')
        info = dict(original=str(root), archive=str(archive), stop=proof, head=sha(repo, 'HEAD'))
    stop = info['stop']
    require(stop.get('stopped') is True and json_equal(stop.get('identity'), identity(repo, data))
            and stop.get('head') == info['head']
            and all(isinstance(stop.get(k), str) and stop[k].strip() for k in ('reason', 'evidence')),
            f"停止依据或交付身份不符 {root.parent / 'review-stop.json'}")
    archive = root.parent / ('abandoned-' + digest(stop))
    require(info['archive'] == str(archive) and info['original'] == str(root)
            and info['head'] == (saved['head'] if saved else sha(repo, 'HEAD')), '须按原切换现场恢复')
    source = archive if archive.exists() else root
    if saved:
        require(source == archive, f'须恢复旧包 {archive}')
    stamp = inventory(source, session=active)
    if saved or pending:
        require(stamp == info['inventory'], f'旧包或停止依据发生变化 {source}')
    stop_file = root.parent / 'review-stop.json'
    require(stop_file.is_file() and not stop_file.is_symlink(), f'{root} 已占用，须原入口续办或提供停止依据 {stop_file}')
    live_stop = read_recorded_json(stop_file, active, consumer='preserved_switch')
    require(json_equal(live_stop, info['stop']), '原停止依据已变化')
    old = read_recorded_json(source / 'plan.json', active, consumer='preserved_switch')
    require(json_equal(old['parent'], anchor) and json_equal(old['delivery'], identity(repo, data))
            and old['plan_sha256'] == stop.get('plan_sha256') and ancestor(repo, old['head'], info['head']),
            f'未验目录归属不符 {source}')
    from .rule_review import policy_diffs, rule_diffs
    require(rule_diffs(repo, old['head'], info['head']) or policy_diffs(repo, old['head'], info['head']),
            '原请求起审后没有规则变化，须原入口续办')
    previous, plans, failures = collect_chain(repo, source, root, prior, session=active)
    chain_dirs = [source]
    while (chain_dirs[-1] / 'repair').exists():
        chain_dirs.append(chain_dirs[-1] / 'repair')
    tail_dir = chain_dirs[-1]
    actual = dict(info, inventory=stamp, plans=plans, failures=failures)
    if saved or pending:
        require(json_equal(info, actual), f'旧包或停止依据发生变化 {source}')
    if active is not None:
        active.record_edge(
            'preserved_switch', str(source), str(root.parent),
            stop_file=str(stop_file), tail_dir=str(tail_dir), chain_dirs=tuple(str(d) for d in chain_dirs),
            old_head=old['head'], new_head=info['head'],
        )
    return previous, actual


def replacement(repo, root, data, anchor, prior, saved):
    """停止依据是主 Agent 的交接文件。force 本身不能表示旧任务已停。"""
    session = current_session(repo)
    if session is not None and session.two_pass:
        return inspect_preserved_switch(repo, root, data, anchor, prior, saved, session=session)
    with EvidenceSession(repo, phase='A', two_pass=True) as first:
        initial = inspect_preserved_switch(repo, root, data, anchor, prior, saved, session=first)
        first.assert_obligations()
    if initial[1] is None:
        return initial
    with EvidenceSession(repo, phase='B', two_pass=True) as second:
        checked = inspect_preserved_switch(repo, root, data, anchor, prior, saved, session=second)
        second.assert_obligations()
    source = Path(checked[1]['archive']) if Path(checked[1]['archive']).exists() else root
    require(json_equal(initial, checked), f'旧包或停止依据发生变化 {source}')
    require_same_evidence(first, second, exact=True, message=f'旧包或停止依据发生变化 {source}')
    return checked


def isolate(repo, root, data, record, stage, *, pass_a_session=None, request=None, raw=None, location=None):
    from .local_context import dispatch_location
    from .prepare import delivery_of
    from .rechecks import protect_write
    from .replay import prepare_layer

    info = record['plan']['abandoned']
    journal = root.parent / '.review-switch.json'
    archive = Path(info['archive'])
    require(not journal.is_symlink() and not journal.with_suffix('.tmp').is_symlink() and not archive.is_symlink(),
            '切换路径不得为 symlink')
    check_scene(repo, data, root, info, record['parent'])
    binding = dict(abandoned=info, plan_sha256=record['plan_sha256'], record_sha256=digest(record))
    if journal.exists():
        require(json_equal(read_json(journal), binding), f'仅可续办已暂存的完整请求 {journal}')
    else:
        require(not archive.exists(), f'保全目录冲突 {archive}')
    with transaction(hub_root(repo)) as state:
        for task in [*state['active'].values(), *state['native'].values()]:
            require(task.get('plan_sha256') not in info['plans'] and str(repo) not in task.get('write_set', []),
                    f'{root} 仍有在途任务或写入者，须先结清')
        # 取得 Hub 锁后再在全新空会话执行独立 Pass B，重选父、重读日志/回执/规则并比对。
        source = archive if archive.exists() else root
        with EvidenceSession(repo, phase='B', two_pass=True, staging_parent=root.parent) as session_b:
            session_b.record_git_attributes(consumer='git_facts')
            live_data = delivery_of(repo)
            require(live_data and json_equal(identity(repo, live_data), record['delivery']), '转完整轮现场已变化')
            require(not active_attempt(repo, live_data), '请按在途合流原请求续办')
            _, record_b = prepare_layer(
                repo,
                root,
                request or record['request'],
                None,
                session=session_b,
                saved=None,
                historical=False,
            )
            require(json_equal(record_b, record), f'隔离前旧包已变化 {source}')
            session_b.assert_obligations()
            if pass_a_session is not None:
                require_same_evidence(pass_a_session, session_b, exact=True, message=f'隔离前旧包已变化 {source}')
            originals = session_b.export_originals(head=record['head'], delivery=record['delivery'])
        # 首次隔离写入前实读核对关键原件、外部日志、clear、现场绑定与目录位置。
        verify_originals(repo, originals, require_clean=True, message=f'隔离前旧包已变化 {source}')
        check_scene(repo, delivery_of(repo), root, info, record['parent'])
        require(snapshot(repo) == record['snapshot_digest'], '落盘期间快照漂移')
        if raw is not None and location is not None:
            require(dispatch_location(repo, raw, root) == location, f'{root} 派发期间目录变化')
            protect_write(root)
        if not journal.exists():
            require(not archive.exists() and not archive.is_symlink(), f'保全目录冲突 {archive}')
            write_json(journal, binding)
        source = archive if archive.exists() else root
        require(inventory(source) == info['inventory'], f'隔离前旧包已变化 {source}')
        if source == root:
            root.rename(archive)
        require(not root.exists() and not root.is_symlink(), f'保留冲突目录 {root} 和 {archive}')
        stage.rename(root)
