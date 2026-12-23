"""同一交付的 next 改走完整审查时，原子保全未验派发及其线索。"""
import hashlib
from pathlib import Path

from mdf_core.hub.store import hub_root, transaction
from mdf_core.lifecycle.delivery_state import digest, read_json, write_json
from mdf_core.workspace.gitutil import git_is_clean, review_object_reads
from mdf_core.workspace.merge_policy import ancestor
from .attempt import identity, states
from .incremental_route import old_findings
from .report import require, take_receipt, validate_slot
from .superseded import partial_boundary
from .worktree import sha


def inventory(root, *, files=None):
    require(root.is_dir() and not root.is_symlink(), f'须恢复原目录 {root}')
    files = {} if files is None else files
    for p in root.rglob('*'):
        require(not p.is_symlink() and (p.is_file() or p.is_dir()), f'保全目录含特殊路径 {p}')
        require(p.name not in {'next', 'verification.json', 'recheck.json'}, f'已验或已有后继，须原入口续办 {p}')
        if p.is_file():
            files[str(p.relative_to(root))] = [p.stat().st_mtime_ns, hashlib.sha256(p.read_bytes()).hexdigest()]
    return digest(files)


def check_scene(repo, data, root, info, anchor):
    from .history import instance_pointer
    from .rechecks import last_parent, reject_after_merge
    require(git_is_clean(repo) and sha(repo, 'HEAD') == info['head'], '转完整轮现场已变化')
    pointer = instance_pointer(repo, data)
    require(pointer and last_parent(repo, data, pointer) == anchor and str(root.parent) == anchor['last'], '转完整轮原父已变化')
    reject_after_merge(repo, data, anchor['head'])
    for _, _, state, _ in states(repo, data):
        for key in ('review_binding', 'previous_review', 'superseded'):
            link = state.get(key) or {}
            if link:
                path = Path(link['run_dir']).resolve()
                require(path != root and root not in path.parents and link.get('plan_sha256') not in info['plans'],
                        f'合流仍引用 {path}，须原入口续办')


def collect(repo, source, original, prior):
    """逐层验原输入和已有回执，未验收的 resolved 不关闭父轮旧项。"""
    from .local_context import boundary_input, prepare_run, validate_repair
    from .adjudication import summaries
    from .local_context import verify_prepared
    retained = summaries(prior)
    findings = old_findings(prior)
    plans, failed, folder = [], [], source
    parent = None
    while True:
        saved = read_json(folder / 'plan.json')
        require(not saved.get('review_snapshot') and not saved.get('integration_repair')
                and not saved['context_file'] and not saved['dirty'], f'不能移动在途绑定 {folder}')
        ctx, record = prepare_run(repo, original, saved['request'], saved=saved, historical=True, original=original, prior_repair=parent, storage=folder)
        if ctx.get('inherited_failures') is not None:
            inherited = ctx['previous_report']
            findings.update(old_findings(inherited))
            retained.update(summaries(inherited))
            failed.extend(ctx['inherited_failures'])
        if folder != source:
            validate_repair(repo, ctx['repair_parent'], ctx['previous_report'], record)
        plans.append(saved['plan_sha256'])
        if saved['plan']['mode'] == 'segmented':
            from .segments import scan, verify_summary
            from .boundaries import obligations
            observed = []
            state = scan(repo, original, ctx, record, storage=folder, prefix_only=True, observed=observed)
            for _, child_ctx, child_record, report in observed:
                plans.append(child_record['plan_sha256'])
                retained.update(summaries(report))
                findings.update(old_findings(report))
                edges = obligations(child_ctx['review_plan'], report['reviewers'])
                for check in report['boundary_review']['checks']:
                    if check['result'] == 'finding':
                        key = check['boundary_id']
                        failed.append(dict(edge=next(e for e in edges if e['boundary_id'] == key), check=check,
                                           plan_sha256=child_record['plan_sha256']))
            if (folder / 'segments.json').exists():
                verify_summary(repo, original, folder / 'segments.json', record, *state[:4], False)
                if not (folder / 'repair').exists():
                    break
                parent = verify_prepared(repo, folder, ctx, record, historical=True)
                folder = folder / 'repair'
                original = original / 'repair'
                continue
            require(not (folder / 'repair').exists(), '未封存层不能有修复窗')
            active = folder / 'segments' / str(len(state[0]))
            if not active.is_dir():
                break
            ctx, record = scan(repo, original, ctx, record, storage=folder, target=active)
            folder = active
            saved = record
            plans.append(saved['plan_sha256'])
        expected = set()
        reports = folder / 'reports'
        require(reports.is_dir(), f'缺失回执目录 {reports}')
        for slot in saved['plan']['slots']:
            key = slot['slot_id']
            file = reports / (key + '.json')
            if file.exists():
                row = take_receipt(read_json(file), ctx['packets'][key], complete=False)
                validate_slot(ctx, slot, row)
                findings.update((f['id'], f) for f in row['findings'])
                expected.add(key)
        if (folder / 'boundary-packet.json').exists():
            reviewers, batch = boundary_input(repo, folder, ctx)
            require(batch, '旧边界输入不符')
            found, checks = partial_boundary(ctx, folder, batch, expected)
            findings.update((f['id'], f) for f in found)
            for check in checks:
                if check['result'] == 'finding':
                    key = check['boundary_id']
                    from .boundaries import obligations
                    edge = next(e for e in obligations(ctx['review_plan'], reviewers) if e['boundary_id'] == key)
                    failed.append(dict(edge=edge, check=check, plan_sha256=saved['plan_sha256']))
        else:
            require(not any(folder.glob('boundary-*.json')), '旧包缺少边界索引')
        require(expected == {p.stem for p in reports.glob('*.json')}, '旧包回执无法归属')
        # 子窗只接收已完整回放的直接父层。末层缺少裁定时仍按部分回执处理。
        decided = (folder / 'adjudications.json').exists()
        child = (folder / 'repair').exists()
        if decided or child:
            parent = verify_prepared(repo, folder, ctx, record, historical=True)
            if decided:
                retained.update(summaries(parent[1]))
        if not child:
            break
        folder = folder / 'repair'
        original = original / 'repair'
    failed = list({digest(item): item for item in failed}.values())
    previous = dict(prior, reviewers=[], adjudications=[], retained_adjudications=retained, boundary_review=dict(findings=list(findings.values()),
                                                            checks=[v['check'] for v in failed]))
    return previous, plans, failed


def replacement(repo, root, data, anchor, prior, saved):
    """停止依据是主 Agent 的交接文件。force 本身不能表示旧任务已停。"""
    bound = saved['plan'].get('abandoned') if saved else None
    if saved and not bound:
        return prior, None
    journal = root.parent / '.review-switch.json'
    pending = read_json(journal) if journal.exists() and not saved else {}
    info = bound or pending.get('abandoned')
    if not info and not (root / 'plan.json').exists():
        return prior, None
    if not info:
        old = read_json(root / 'plan.json')
        require(all(k in old for k in ('head', 'plan_sha256', 'parent', 'delivery', 'request')),
                f'{root} 旧包来源不明，须恢复原派发记录')
        if old['head'] == sha(repo, 'HEAD'):
            return prior, None
        stop = root.parent / 'review-stop.json'
        require(stop.is_file() and not stop.is_symlink(), f'{root} 已占用，须原入口续办或提供停止依据 {stop}')
        proof = read_json(stop)
        archive = root.parent / ('abandoned-' + digest(proof))
        require(not archive.exists() and not archive.is_symlink(), f'保全目录冲突 {archive}')
        info = dict(original=str(root), archive=str(archive), stop=proof, head=sha(repo, 'HEAD'))
    stop = info['stop']
    require(stop.get('stopped') is True and stop.get('identity') == identity(repo, data) and stop.get('head') == info['head']
            and all(isinstance(stop.get(k), str) and stop[k].strip() for k in ('reason', 'evidence')),
            f"停止依据或交付身份不符 {root.parent / 'review-stop.json'}")
    archive = root.parent / ('abandoned-' + digest(stop))
    require(info['archive'] == str(archive) and info['original'] == str(root)
            and info['head'] == (saved['head'] if saved else sha(repo, 'HEAD')), '须按原切换现场恢复')
    source = archive if archive.exists() else root
    if saved:
        require(source == archive, f'须恢复旧包 {archive}')
    elif pending:
        require(read_json(root.parent / 'review-stop.json') == info['stop'], '原停止依据已变化')
    stamp = inventory(source)
    if saved or pending:
        require(stamp == info['inventory'], f'旧包或停止依据发生变化 {source}')
    old = read_json(source / 'plan.json')
    require(old['parent'] == anchor and old['delivery'] == identity(repo, data)
            and old['plan_sha256'] == stop.get('plan_sha256') and ancestor(repo, old['head'], info['head']),
            f'未验目录归属不符 {source}')
    from .rule_review import rule_diffs, policy_diffs
    require(rule_diffs(repo, old['head'], info['head']) or policy_diffs(repo, old['head'], info['head']),
            '原请求起审后没有规则变化，须原入口续办')
    initial = collect(repo, source, root, prior)
    with review_object_reads(fresh=True):
        checked = collect(repo, source, root, prior)
    require(initial == checked, f'旧包或停止依据发生变化 {source}')
    previous, plans, failures = checked
    require(inventory(source) == stamp, f'旧包或停止依据发生变化 {source}')
    layers = [old['plan_sha256']]
    layer = source
    while (layer / 'repair').exists():
        layer = layer / 'repair'
        layers.append(read_json(layer / 'plan.json')['plan_sha256'])
    actual = dict(info, inventory=stamp, plans=plans, layer_plans=layers, failures=failures)
    if saved or pending:
        require(info == actual, f'旧包或停止依据发生变化 {source}')
    return previous, actual


def isolate(repo, root, data, record, stage):
    info = record['plan']['abandoned']
    journal = root.parent / '.review-switch.json'
    archive = Path(info['archive'])
    require(not journal.is_symlink() and not journal.with_suffix('.tmp').is_symlink() and not archive.is_symlink(), '切换路径不得为 symlink')
    check_scene(repo, data, root, info, record['parent'])
    binding = dict(abandoned=info, plan_sha256=record['plan_sha256'], record_sha256=digest(record))
    if journal.exists():
        require(read_json(journal) == binding, f'仅可续办已暂存的完整请求 {journal}')
    else:
        require(not archive.exists(), f'保全目录冲突 {archive}')
    with transaction(hub_root(repo)) as state:
        for task in [*state['active'].values(), *state['native'].values()]:
            require(task.get('plan_sha256') not in info['plans'] and str(repo) not in task.get('write_set', []),
                    f'{root} 仍有在途任务或写入者，须先结清')
        if not journal.exists():
            require(not archive.exists() and not archive.is_symlink(), f'保全目录冲突 {archive}')
            write_json(journal, binding)
        source = archive if archive.exists() else root
        require(inventory(source) == info['inventory'], f'隔离前旧包已变化 {source}')
        if source == root:
            root.rename(archive)
        require(not root.exists() and not root.is_symlink(), f'保留冲突目录 {root} 和 {archive}')
        stage.rename(root)
