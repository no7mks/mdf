"""未绑定的 Verify Recheck 在线性历史上延伸。先复验旧输入，再原子隔离并发布新层。"""
from pathlib import Path
from tempfile import TemporaryDirectory

from mdf_core.hub import store
from mdf_core.lifecycle.delivery_state import digest, read_json
from mdf_core.workspace.gitutil import review_object_reads
from . import packet_files, verdicts
from .preservation import inventory
from .rechecks import is_recheck
from .report import require
from .segments import current, scan, segmented, source_path, stable_parent, status


def journal_path(layer):
    return layer.parent / ('.' + layer.name + '-extension.json')


def resume_request(layer, request, head):
    if not (request.get('verify_recheck') or layer.name == 'repair' and request['single'] and request['against']):
        return request
    path = layer / 'plan.json'
    if path.is_file():
        saved = read_json(path)
        ref = saved.get('request', {}).get('extension')
        if saved.get('head') == head and ref:
            return dict(request, extension=ref)
    return request


def bind_source(repo, layer, disk, request, extra, saved):
    """单包变化须重新审阅。已有 finding、失败边和裁定只能作为旧项传入。"""
    from .preservation import collect
    from .segments import evidence_error
    from .worktree import sha
    ref = request['extension']
    record = saved or dict(left=request['against'], head=sha(repo, 'HEAD'))
    if saved or ((disk / 'plan.json').is_file() and read_json(disk / 'plan.json')['request'].get('extension') == ref):
        path = disk / 'source.json'
        if not path.is_file() or path.is_symlink() or read_json(path) != ref:
            evidence_error(repo, layer, record, path)
    archive = source_path(layer, ref['layer_plan_sha256'])
    source = archive if saved or archive.exists() else layer
    files = {}
    if not source.is_dir():
        evidence_error(repo, layer, record, source)
    if inventory(source, files=files) != ref['inventory']:
        names = sorted(files.keys() | ref['files'].keys())
        name = next((n for n in names if files.get(n) != ref['files'].get(n)), 'plan.json')
        parts = Path(name).parts
        step = None
        if parts[0] == 'segments' and len(parts) > 1 and parts[1].isdecimal():
            steps = record.get('plan', {}).get('recheck', {}).get('segments', [])
            if int(parts[1]) < len(steps):
                step = steps[int(parts[1])]
        evidence_error(repo, layer, record, source / name, step)
    old = read_json(source / 'plan.json')
    if ref['segmented']:
        require(old.get('container_plan_sha256') == ref['layer_plan_sha256'] and segmented(old), '来源层不符')
        if old['request'].get('extension'):
            return bind_source(repo, layer, source, old['request'], extra, old)
        return []
    require(digest(old) == ref['layer_plan_sha256'] and is_recheck(old) and not segmented(old), '原单包来源不符')
    previous, _, failures = collect(repo, source, layer, extra['previous'])
    extra.update(previous=previous, prior_plan=old['plan'])
    return failures


def inherit_pending(child, folder, step):
    repo, outer, _, _, coverage, origins = child['segment_range']
    inherited = []
    seen = set()
    current = folder
    while current.exists():
        saved = read_json(current / 'plan.json')
        require(saved['plan'] == child['review_plan'], '未封段计划漂移')
        rows = verdicts.revisions(current)
        inherited.append((saved, rows))
        previous = read_json(current.parent.parent / 'plan.json')
        ref = previous['request'].get('extension')
        if not ref or not ref['segmented']:
            break
        key = ref['layer_plan_sha256']
        require(key not in seen, '来源链循环')
        seen.add(key)
        prior = source_path(current.parent.parent, key) / 'segments' / current.name
        if not (prior / verdicts.NAME).is_file() and not any((prior / 'reports').glob('boundary*.json')):
            break
        current = prior
    prefix = []
    for saved, rows in reversed(inherited):
        require(rows[:len(prefix)] == [row for _, row in prefix], '未封段裁定前缀不符')
        prefix.extend((saved, row) for row in rows[len(prefix):])
    child['prior_segment'] = prefix
    last = max(s['index'] for s in previous['plan']['recheck']['segments'] if s['review_required'])
    child['segment_range'] = (repo, previous, step, last, coverage, origins)


def carry_edges(plan, failures):
    for item in failures:
        edge = dict(item['edge'], boundary_id='old-' + digest(item), previous_check=item['check'],
                    previous_plan_sha256=item['plan_sha256'])
        plan['boundaries'].append(edge)


def check_open(repo, layer, record, hub):
    from .recovery import journal, load
    current(repo, layer, record)
    require(not (layer / 'repair').exists() and not (layer / 'next').exists(), '已有后继，不能延伸')
    events = load(journal(repo, record['delivery']))
    require(not any(row.get('run') == str(layer) for row in events), '已有补审绑定，须从原层开 repair')
    for task in [*hub['active'].values(), *hub['native'].values()]:
        run = task.get('review_dir')
        require(not (run and Path(run).is_relative_to(layer)) and str(repo) not in task.get('write_set', []), '须先结清在途任务')


def recover_boundary(repo, hub, folder, record, batch):
    from mdf_core.hub.operations import result
    from mdf_core.hub.review_gate import check_submit_review, input_stamp
    from .local_context import write
    if not batch or len(batch[1]) != 1 or (folder / 'reports/boundary.json').exists():
        return False
    matches = [task for task in hub['history'].values()
               if task.get('kind') == 'code-review-boundary' and task.get('outcome') == 'accepted'
               and task['review_dir'] == str(folder) and task['plan_sha256'] == record['plan_sha256']
               and task['instance'] == record['delivery']['instance'] and task['snapshot'] == record['snapshot_digest']
               and task['review_input_sha256'] == input_stamp(batch[0])]
    if not matches:
        return False
    task = max(matches, key=lambda t: t['finished'])
    root = store.hub_root(repo)
    receipt = store.receipt(root, task['task_id'], task['attempt'])
    require(read_json(receipt) == task, f'须恢复原 Hub 验收记录 {receipt}')
    row = result(root, task)
    check_submit_review(root, task, row)
    # 变更后的累计范围仍须独立判断。只有带发现或旧项的原交卷须先接续原段裁定。
    if not row.get('findings') and not row.get('previous_findings'):
        return False
    write(folder / 'reports/boundary.json', row)
    return True


def prepare_source(repo, layer, ctx, record, saved, hub):
    from .local_context import prepare_run, verify_prepared
    from .rechecks import window_rows
    from .prepare import delivery_of
    require(is_recheck(saved) and not saved['plan'].get('recovery'), '仅可延伸未绑定的专用 Recheck')
    old_ctx, old = prepare_run(repo, layer, saved['request'], saved=saved, historical=True)
    require(stable_parent(old, old_ctx) == stable_parent(record, ctx) and old['head'] != record['head'],
            '延伸的原请求或父轮不符')
    require(window_rows(repo, old['head'], record['head'], delivery_of(repo)), '仅材料尾段，请从原请求验收')
    seals = []
    if segmented(old):
        require(segmented(record), '原分段层不能合包')
        before = old['plan']['recheck']['segments']
        require(record['plan']['recheck']['segments'][:len(before)] == before, '延伸前缀不符')
        # 只补已交齐的原页、汇总和封存。不在旧现场新派任务。
        result = scan(repo, layer, old_ctx, old, finalize=True)
        if result and result['action'] == 'repair':
            return None
        if result and result['action'] == 'review_2b':
            from .local_context import boundary_input
            from .superseded import partial_boundary
            active = Path(result['run_dir'])
            child, child_record = scan(repo, layer, old_ctx, old, target=active)
            _, batch = boundary_input(repo, active, child)
            if recover_boundary(repo, hub, active, child_record, batch):
                result = scan(repo, layer, old_ctx, old, finalize=True)
                if result and result['action'] == 'repair':
                    return None
            else:
                partial_boundary(child, active, batch, set())
        seals = scan(repo, layer, old_ctx, old, prefix_only=True)[0]
    elif verdicts.revisions(layer):
        _, report = verify_prepared(repo, layer, old_ctx, old, historical=True)
        verdicts.require_pass(report)
    files = {}
    return dict(layer_plan_sha256=old.get('container_plan_sha256') or digest(old), inventory=inventory(layer, files=files),
                files=files, seals=digest(seals), segmented=segmented(old))


def extend(repo, layer, request, ctx, record):
    from .local_context import prepare_run, shard_packet, write, validate_repair
    from .worktree import sha
    journal = journal_path(layer)
    path = layer / 'plan.json'
    require(not journal.is_symlink() and not path.is_symlink(), '延伸路径不得为 symlink')
    saved = read_json(path) if path.is_file() else None
    if not journal.exists() and (not saved or saved == record):
        return ctx, record, None
    with store.transaction(store.hub_root(repo)) as hub, review_object_reads(fresh=True):
        check_open(repo, layer, record, hub)
        require(sha(repo, 'HEAD') == record['head'], '延伸现场已变化')
        fresh, rebuilt = prepare_run(repo, layer, request)
        require(rebuilt == record and (read_json(path) if path.is_file() else None) == saved, '等待期间原请求或父证据漂移')
        if saved == record:
            require(read_json(journal) == dict(record=digest(record), source=read_json(layer / 'source.json')), '延伸请求不符')
            journal.unlink()
            return fresh, rebuilt, None
        if saved:
            ref = prepare_source(repo, layer, fresh, rebuilt, saved, hub)
            if ref is None:
                return ctx, saved, status(layer, saved, 'repair')
        else:
            ref = read_json(journal)['source']
        archive = source_path(layer, ref['layer_plan_sha256'])
        require(not archive.is_symlink() and archive.exists() == (saved is None), '来源层冲突或缺失')
        ctx, record = prepare_run(repo, layer, dict(request, extension=ref))
        if 'repair_parent' in ctx:
            validate_repair(repo, ctx['repair_parent'], ctx['repair_report'], record)
        binding = dict(record=digest(record), source=ref)
        with TemporaryDirectory(dir=layer.parent) as temp:
            stage = Path(temp)
            write(stage / 'plan.json', record)
            write(stage / 'source.json', ref)
            if not segmented(record):
                (stage / 'reports').mkdir()
                for slot in record['plan']['slots']:
                    write(stage / f"shard-{slot['slot_id']}.json", shard_packet(repo, ctx, slot))
                packet_files.index_files(stage, ctx, create=True)
            check_open(repo, layer, record, hub)
            require(inventory(layer if saved else archive) == ref['inventory'], '保全期间原件漂移')
            if journal.exists():
                require(read_json(journal) == binding, '请续办原线性延伸')
            else:
                write(journal, binding)
            if saved:
                layer.rename(archive)
            require(not layer.exists() and not layer.is_symlink(), '保留冲突目录')
            stage.replace(layer)
            journal.unlink()
    return ctx, record, None
