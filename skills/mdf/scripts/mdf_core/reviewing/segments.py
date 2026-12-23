"""Verify 连续修复。容器固定全窗，逐段从同一父链重建单人增量。"""
from hashlib import sha256
from pathlib import Path
from tempfile import TemporaryDirectory

from mdf_core.hub.envelope import review_overhead, snapshot
from mdf_core.lifecycle.delivery_state import digest, read_json
from mdf_core.workspace.gitutil import git_is_clean, review_object_reads
from . import packet_files, verdicts
from .capacity import exact_moves, measure_changes
from .context import rules_fingerprint
from .git_evidence import changes
from .incremental_route import old_findings
from .materials import commits_between, fail, proofs_for_range
from .rechecks import protect_write, reject_after_merge
from .report import require
from .worktree import git, sha


def segmented(record):
    return 'segments' in record['plan'].get('recheck', {})


def container(repo, left, head, rows, rules, previous, prior_plan, identity, parent_sha256, recovery, data):
    from .scope import changed_paths, collect
    steps, bodies = [], []
    commits = commits_between(repo, left, head)
    raw = changes(repo, {tip for tip, _ in commits})
    parent_tree = git(repo, 'rev-parse', left + '^{tree}').stdout.strip()
    for i, (tip, base) in enumerate(commits):
        code = [r for r in rows if r['commit'] == tip]
        materials = set(raw[tip]) - {r['path'] for r in code}
        patches = collect(repo, base, tip, materials)[1]
        items = list(code)
        for path in sorted(materials):
            row = raw[tip][path]
            items.append(dict(parent=base, commit=tip, path=path, old_mode=row['old'], new_mode=row['new'],
                              before_oid=row['before'], after_oid=row['after'], diff_sha256=sha256(patches[path].encode()).hexdigest()))
        items.sort(key=lambda r: r['path'])
        refs = proofs_for_range(repo, base, tip, data) if materials else []
        body = dict(changes=items, materials=sorted(materials), material_refs=refs)
        bodies.append(body)
        tip_tree = git(repo, 'rev-parse', tip + '^{tree}').stdout.strip()
        steps.append(dict(index=i, parent=base, commit=tip, parent_tree=parent_tree, tree=tip_tree, changes_sha256=digest(items),
                          materials_sha256=digest([body['materials'], refs]), review_required=bool(code)))
        parent_tree = tip_tree
    binding = dict(identity=identity, left=left, head=head, parent_sha256=parent_sha256,
                   changes_sha256=digest(rows), segments=steps, segments_sha256=digest(steps))
    moves = exact_moves(measure_changes(repo, left, head, changed_paths(repo, left, head))[0])
    plan = dict(purpose='verify_recheck', recheck=binding, mode='segmented', left=left, head=head, slots=[],
                boundaries=[], exact_moves=moves, dirty=False, single_incremental=True, rules_sha256=rules_fingerprint(rules),
                round_number=prior_plan['round_number'] + sum(s['review_required'] for s in steps))
    if recovery:
        plan['recovery'] = recovery
    plan['plan_sha256'] = digest(plan)
    return dict(review_plan=plan, previous_report=previous, prior_plan=prior_plan, bodies=bodies, rules=rules, review_snapshot=None)


def owner(layer):
    while layer.name == 'repair':
        layer = layer.parent
    return layer


def current(repo, layer, record):
    from .prepare import delivery_of
    protect_write(layer)
    require(owner(layer).name == 'next' and segmented(record), '只接受已登记的分段层')
    from .history import instance_pointer
    from .rechecks import last_parent
    data = delivery_of(repo)
    reject_after_merge(repo, data, record['left'])
    pointer = instance_pointer(repo, data)
    initial = record if owner(layer) == layer else read_json(owner(layer) / 'plan.json')
    require(pointer and initial['parent'] == last_parent(repo, data, pointer) and str(owner(layer).parent) == initial['parent']['last'],
            '分段原父已变化')
    require(git_is_clean(repo) and sha(repo, 'HEAD') == record['head'] and snapshot(repo) == record['snapshot_digest'],
            '分段派发现场漂移，请从原请求续办')


def stable_parent(record, ctx):
    request = {k: v for k, v in record['request'].items() if k != 'head'}
    parent = ctx.get('repair_parent') or record['parent']
    return digest([record['delivery'], request, record['left'], parent, ctx['previous_report']])


def prepare_step(repo, layer, outer, step, previous, prior, predecessor, parent_key):
    from .prepare import local, delivery_of
    from .local_context import shard_packet
    data = delivery_of(repo)
    i = step['index']
    folder = layer / 'segments' / str(i)
    recovery = outer['plan'].get('recovery')
    request = dict(against=step['parent'], single=True, purpose='verify_recheck', identity=outer['delivery'],
                   parent_sha256=outer['plan']['recheck']['parent_sha256'])
    ctx = local(repo, **request, ref=step['commit'], previous=previous, prior_plan=prior, recovery=recovery)
    plan = ctx['review_plan']
    plan.pop('plan_sha256')
    plan['segment'] = dict(parent_layer_sha256=parent_key, index=i, left=step['parent'], head=step['commit'],
                           step_sha256=digest(step), previous_seal_sha256=predecessor, authorization_sha256=digest(recovery or request))
    plan['plan_sha256'] = digest(plan)
    ctx['snapshot_digest'] = digest([step[k] for k in ('parent', 'commit', 'parent_tree', 'tree')])
    ctx['hub_overhead'] = review_overhead(repo, folder, outer['delivery'], data['slug'], plan, outer['snapshot_digest'])
    ctx['packets'] = {s['slot_id']: shard_packet(repo, ctx, s) for s in plan['slots']}
    record = dict(delivery=outer['delivery'], review_snapshot=None, parent=None, plan=plan, request=request,
                  prior_clear=None, context_file=None, context_sha256=None, snapshot_digest=outer['snapshot_digest'],
                  left=step['parent'], head=step['commit'], rules_sha256=plan['rules_sha256'], plan_sha256=plan['plan_sha256'], dirty=False)
    return ctx, record


def publish(folder, body, ctx, record, archived=None):
    from shutil import copy2
    from .local_context import write
    from .report import take_receipt, validate_slot
    folder.parent.mkdir(parents=True, exist_ok=True)
    with TemporaryDirectory(dir=folder.parent) as temp:
        stage = Path(temp)
        write(stage / 'changes.json', body)
        if record:
            (stage / 'reports').mkdir()
            write(stage / 'plan.json', record)
            for key, packet in ctx['packets'].items():
                write(stage / f'shard-{key}.json', packet)
            packet_files.index_files(stage, ctx, create=True)
            if archived and archived.exists():
                previous = read_json(archived / 'plan.json')
                require(previous['plan'] == record['plan'], '原段输入不符，请恢复原件')
                check_step(archived, ctx, previous)
                for slot in record['plan']['slots']:
                    key = slot['slot_id']
                    path = archived / 'reports' / (key + '.json')
                    if path.exists():
                        row = take_receipt(read_json(path), ctx['packets'][key])
                        validate_slot(ctx, slot, row)
                        copy2(path, stage / 'reports' / path.name)
        stage.replace(folder)


def check_step(folder, ctx, record):
    require(read_json(folder / 'plan.json') == record, f'{folder} 段计划漂移')
    packets = {p.stem[6:]: read_json(p) for p in folder.glob('shard-*.json')}
    require(packets == ctx['packets'], f'{folder} 分片输入漂移')
    packet_files.index_files(folder, ctx)


def pending(repo, folder, ctx):
    from .local_context import boundary_input
    reports = folder / 'reports'
    if any(not (reports / (key + '.json')).is_file() for key in ctx['packets']):
        return 'review_2a'
    _, batch = boundary_input(repo, folder, ctx)
    if not batch:
        handoff = folder / 'handoff.json'
        if not handoff.exists() or read_json(handoff) != dict(boundary_required=False, receipts_sha256=digest(verdicts.inputs(folder))):
            return 'boundary'
    if batch:
        if not (folder / 'boundary-packet.json').is_file():
            return 'boundary'
        if len(batch[1]) > 1 and any(not (folder / f'boundary-{i+1}.json').exists() for i in range(len(batch[1]))):
            return 'boundary'
        packet_files.check_inputs(folder, batch)
        names = ['boundary'] if len(batch[1]) == 1 else [f'boundary-{i+1}' for i in range(len(batch[1]))]
        if any(not (reports / (key + '.json')).is_file() for key in names):
            return 'review_2b'


def stamp(paths):
    return digest([[p.name, sha256(p.read_bytes()).hexdigest(), p.stat().st_mtime_ns] for p in sorted(paths)])


def seal_step(folder, step, body, record, report, predecessor):
    inputs = [p for p in folder.glob('*.json') if p.name not in ('seal.json', verdicts.NAME)]
    verdict = folder / verdicts.NAME
    return dict(index=step['index'], step_sha256=digest(step), plan_sha256=record and record['plan_sha256'],
                inputs_sha256=stamp(inputs), receipts_sha256=stamp((folder / 'reports').glob('*.json')) if record else None,
                adjudications_sha256=stamp([verdict]) if verdict.exists() else None,
                previous_seal_sha256=predecessor, material_refs=body['material_refs'], outstanding_ids=sorted(old_findings(report)))


def verify_file(path, value, writing, record, step):
    from .local_context import write
    if not path.exists() and writing:
        write(path, value)
    if not path.is_file() or read_json(path) != value:
        layer = path.parent if path.name == 'segments.json' else path.parent.parent.parent
        fail('分段原件缺失或漂移', left=record['left'], head=record['head'], commit=step['commit'],
             missing_receipt=str(path), reason='drift' if path.exists() else 'missing',
             next_action=f'恢复第 {step["index"]} 段原件和 mtime 后执行 review-packet --stage recheck-next --output-dir {layer}')


def status(layer, record, action, i=None, folder=None):
    return dict(root=str(owner(layer)), layer=str(layer), left=record['left'], head=record['head'],
                total=len(record['plan']['recheck']['segments']), index=i, run_dir=str(folder) if folder else None, action=action)


def scan(repo, layer, ctx, outer, *, advance=False, target=None, storage=None, prefix_only=False, observed=None):
    from .local_context import verify_prepared, validate_repair
    from .adjudication import closures
    from .cumulative import collect_coverage
    storage = storage or layer
    if 'repair_parent' in ctx:
        validate_repair(repo, ctx['repair_parent'], ctx['previous_report'], outer)
    plan = outer['plan']
    steps = plan['recheck']['segments']
    last = max(s['index'] for s in steps if s['review_required'])
    previous, prior = ctx['previous_report'], ctx['prior_plan']
    parent_key = stable_parent(outer, ctx)
    predecessor = digest(ctx.get('repair_parent') or outer['parent'])
    seals, coverage, origins = [], {}, []
    summary = storage / 'segments.json'
    writing = advance and not summary.exists()
    require(not (storage / 'plan.json').is_symlink() and read_json(storage / 'plan.json') == outer, '分段原计划漂移')
    require(not (storage / 'segments').is_symlink() and not summary.is_symlink() and not (storage / 'source.json').is_symlink(),
            '分段目录不得为 symlink')
    require(not any(storage.glob('shard-*.json')) and not any(storage.glob('boundary-*.json'))
            and not (storage / 'reports').exists() and not (storage / verdicts.NAME).exists(), '整层不得伪造单包')
    source = storage / 'source.json'
    archive = None
    if source.exists():
        seals, coverage, origins, previous, prior, predecessor = replay_source(repo, layer, outer, source, observed)
        archive = source_path(layer, read_json(source)['layer_plan_sha256'])
    offset = len(seals)
    paths = storage / 'segments'
    require(not paths.exists() or all(p.is_dir() and p.name in {str(i) for i in range(offset, len(steps))}
                                      for p in paths.iterdir()), '分段目录额外或重复')
    for step, body in zip(steps[len(seals):], ctx['bodies'][len(seals):]):
        i = step['index']
        folder = storage / 'segments' / str(i)
        seal = folder / 'seal.json'
        if prefix_only and not seal.exists():
            break
        require(not folder.is_symlink() and not any(p.is_symlink() for p in folder.rglob('*')), '分段原件不得为 symlink')
        child = record = None
        if step['review_required']:
            child, record = prepare_step(repo, layer, outer, step, previous, prior, predecessor, parent_key)
        if not folder.exists() and writing:
            current(repo, layer, outer)
            archived = archive / 'segments' / str(i) if i == offset and archive else None
            publish(folder, body, child, record, archived)
        verify_file(folder / 'changes.json', body, False, outer, step)
        active = writing and not seal.exists()
        if active:
            require(not (folder.parent / str(i + 1)).exists(), f'{folder} 已有后继，须恢复原 seal')
        elif not seal.is_file() and folder != target:
            verify_file(seal, None, False, outer, step)
        if record:
            check_step(folder, child, record)
            child['segment_range'] = (repo, outer, step, last, coverage, origins)
            if folder == target:
                require(not seal.exists() and not summary.exists() and not (folder.parent / str(i + 1)).exists(), '段已封存或已有后继')
                return child, record
            if active:
                action = pending(repo, folder, child)
                if action:
                    return status(layer, outer, action, i, folder)
            _, report = verify_prepared(repo, folder, child, record, historical=True, aggregate=active, writing=active)
            if active:
                if ((old_findings(report) or closures(record['plan'], report)) and not verdicts.revisions(folder)
                        or report['decision'] == 'needs-review'):
                    return status(layer, outer, 'adjudicate', i, folder)
                _, report = verify_prepared(repo, folder, child, record, historical=True)
            collect_coverage(child, folder, coverage, origins)
            if observed is not None:
                observed.append((folder, child, record, report))
            previous, prior = report, child['review_plan']
        else:
            require({p.name for p in folder.iterdir()} <= {'changes.json', 'seal.json'}, '纯材料步不得派发')
        value = seal_step(folder, step, body, record, previous, predecessor)
        if active:
            current(repo, layer, outer)
        verify_file(seal, value, active, outer, step)
        predecessor = digest(value)
        seals.append(dict(index=i, sha256=predecessor, mtime_ns=seal.stat().st_mtime_ns))
    if prefix_only:
        require(not any(p.exists() for p in (storage / 'segments' / str(j) / 'seal.json' for j in range(len(seals), len(steps)))),
                '封存前缀断开')
        return seals, coverage, origins, previous, prior, predecessor
    require(target is None, '目标段未登记')
    verify_summary(summary, outer, seals, coverage, origins, previous, writing)
    if advance:
        current(repo, layer, outer)
        return status(layer, outer, 'accept' if previous['decision'] == 'pass' else 'repair')
    # repair 只使用末段实际入审范围，累计来源不授予写权。
    previous = dict(previous, terminal_boundaries=[e for e in prior['boundaries'] if 'cumulative' not in e],
                    terminal_moves=prior['exact_moves'])
    return outer, previous


def verify_summary(summary, outer, seals, coverage, origins, previous, writing):
    steps = outer['plan']['recheck']['segments']
    require(len(seals) == len(steps) and origins, '封存列表断开，恢复原件')
    keys = sorted(set(origins[-1]['keys']))
    require(set(keys) <= coverage.keys(), '累计交互覆盖不完整')
    result = dict(container_plan_sha256=outer['container_plan_sha256'], seals=seals, last_review_index=origins[-1]['origin']['index'],
                  terminal_report_sha256=digest(previous), coverage_refs=[coverage[k] for k in keys])
    verify_file(summary, result, writing, outer, steps[-1])


@review_object_reads()
def resume(repo, layer, *, target=None):
    from .local_context import prepare_run
    saved = read_json(layer / 'plan.json')
    current(repo, layer, saved)
    ctx, outer = prepare_run(repo, layer, saved['request'], saved=saved)
    require(segmented(outer), '仅接受分段 Recheck')
    return scan(repo, layer, ctx, outer, advance=target is None, target=target)


def source_path(layer, key):
    require(isinstance(key, str) and len(key) == 64 and set(key) <= set('0123456789abcdef'), '来源摘要非法')
    return layer.parent / ('recheck-source-' + key)


def replay_source(repo, layer, outer, source, observed):
    from .preservation import inventory
    from .local_context import prepare_run
    ref = read_json(source)
    key = ref['layer_plan_sha256']
    archive = source_path(layer, key)
    require(inventory(archive) == ref['inventory'], f'{archive} 保全原件漂移，恢复原件和时间')
    saved = read_json(archive / 'plan.json')
    require(saved['container_plan_sha256'] == key, '来源层摘要不符')
    ctx, old = prepare_run(repo, layer, saved['request'], saved=saved, historical=True)
    require(segmented(old), '来源须为已登记的分段层')
    steps = old['plan']['recheck']['segments']
    current_steps = outer['plan']['recheck']['segments']
    require(len(steps) < len(current_steps) and steps == current_steps[:len(steps)]
            and old['parent'] == outer['parent'] and old['delivery'] == outer['delivery']
            and old['plan'].get('recovery') == outer['plan'].get('recovery'), '延伸前缀或授权不符')
    state = scan(repo, layer, ctx, old, storage=archive, prefix_only=True, observed=observed)
    seals, coverage, origins, previous, prior, predecessor = state
    require(ref['seals'] == digest(seals), '来源封存前缀漂移')
    if (archive / 'segments.json').exists():
        verify_summary(archive / 'segments.json', old, seals, coverage, origins, previous, False)
    if len(seals) == len(steps):
        verdicts.require_pass(previous)
    for seal in seals:
        seal.setdefault('source', dict(layer_plan_sha256=key, index=seal['index'], seal_sha256=seal['sha256']))
    for item in coverage.values():
        item.setdefault('source', seals[item['index']]['source'])
    return state


def extend(repo, layer, ctx, record, saved, journal):
    from mdf_core.hub.store import hub_root, transaction
    from .preservation import inventory
    from .local_context import prepare_run
    require(segmented(saved) and not (layer / 'repair').exists() and not (layer / 'next').exists(), '仅可延伸未绑定的分段层')
    from .recovery import journal as event_log, load
    events = load(event_log(repo, record['delivery']))
    require(not any(row.get('run') == str(layer) for row in events), '已有补审绑定，须从原层开 repair')
    old_ctx, old = prepare_run(repo, layer, saved['request'], saved=saved, historical=True)
    steps = old['plan']['recheck']['segments']
    new = record['plan']['recheck']['segments']
    require(stable_parent(old, old_ctx) == stable_parent(record, ctx) and len(new) > len(steps)
            and new[:len(steps)] == steps and any(s['review_required'] for s in new[len(steps):])
            and not old['plan'].get('recovery'), '原输入不同或仅材料尾段，请从原请求验收')
    key = old['container_plan_sha256']
    archive = source_path(layer, key)
    require(not archive.exists() and not archive.is_symlink(), '来源层已存在')
    before = inventory(layer)
    state = scan(repo, layer, old_ctx, old, prefix_only=True)
    if len(state[0]) < len(steps):
        folder = layer / 'segments' / str(len(state[0]))
        if folder.exists():
            child, prior = scan(repo, layer, old_ctx, old, target=folder)
            check_step(folder, child, prior)
            if any(folder.glob('boundary-*.json')) or (folder / verdicts.NAME).exists():
                from .local_context import boundary_input
                _, batch = boundary_input(repo, folder, child)
                packet_files.check_inputs(folder, batch)
    if (layer / 'segments.json').exists():
        verify_summary(layer / 'segments.json', old, *state[:4], False)
    if len(state[0]) == len(steps):
        verdicts.require_pass(state[3])
    source = dict(layer_plan_sha256=key, inventory=before, seals=digest(state[0]))
    with transaction(hub_root(repo)) as hub:
        for task in [*hub['active'].values(), *hub['native'].values()]:
            require(not str(task.get('review_dir', '')).startswith(str(layer) + '/') and str(repo) not in task.get('write_set', []),
                    '须先结清在途任务')
        current(repo, layer, record)
        require(inventory(layer) == before, '保全期间原件漂移')
        binding = dict(container=record['container_plan_sha256'], source=source)
        verify_file(journal, binding, True, record, steps[0])
        layer.rename(archive)


@review_object_reads()
def dispatch(repo, layer, ctx, record):
    from .local_context import write, validate_repair
    current(repo, layer, record)
    if 'repair_parent' in ctx:
        validate_repair(repo, ctx['repair_parent'], ctx['previous_report'], record)
    journal = layer.parent / ('.' + layer.name + '-extension.json')
    require(not journal.is_symlink() and not (layer / 'plan.json').is_symlink(), '派发路径不得为 symlink')
    if (layer / 'plan.json').exists():
        saved = read_json(layer / 'plan.json')
        if saved != record:
            extend(repo, layer, ctx, record, saved, journal)
    if not (layer / 'plan.json').exists():
        require(not layer.exists() or not any(layer.iterdir()), '须从空目录派发')
        with TemporaryDirectory(dir=layer.parent) as temp:
            stage = Path(temp)
            write(stage / 'plan.json', record)
            if journal.exists():
                binding = read_json(journal)
                require(binding['container'] == record['container_plan_sha256'], '请续办原线性延伸')
                write(stage / 'source.json', binding['source'])
            stage.replace(layer)
    if journal.exists():
        require(read_json(journal) == dict(container=record['container_plan_sha256'], source=read_json(layer / 'source.json')),
                '延伸请求不符')
        journal.unlink()
    return scan(repo, layer, ctx, record, advance=True)
