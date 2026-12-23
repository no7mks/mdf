"""本地审查的可重算快照、隔离载荷与收口覆盖门。"""
import json
from contextlib import nullcontext
from pathlib import Path
from tempfile import NamedTemporaryFile

from mdf_core.foundation.errors import MDFError, emit
from mdf_core.hub.envelope import HUB_WRAPPER_BYTES, snapshot, review_overhead
from mdf_core.lifecycle.delivery_state import digest, read_json
from mdf_core.workspace.gitutil import git_is_clean, repo_path, require_git_root, review_object_reads
from mdf_core.workspace.merge_policy import ancestor
from .boundaries import pages
from . import attempt, history, packet_files, superseded, verdicts
from .capacity import MAX_PACKET_BYTES, enforce, serialized
from .context import context
from .prepare import delivery_of, local, options, rule_changes
from .report import receipts, references_path, require, validate_slot
from .scope import changed_paths
from .worktree import git, sha


def destination(repo, raw, readonly=False):
    path = Path(raw).expanduser().resolve()
    if readonly:
        from mdf_core.workspace.gitutil import git_common_dir
        main = git_common_dir(repo).parent
        if (main / '.git').is_dir() and path.is_relative_to(main):
            raise MDFError('只读输出必须在主 checkout 外', code='invalid_arguments')
    if path.is_relative_to(repo):
        if (readonly or repo / '.mdf/tmp' not in path.parents or
                git(repo, 'check-ignore', '-q', '--', str(path), check=False).returncode):
            raise MDFError('输出必须在 checkout 外或已忽略的 .mdf/tmp/ 下', code='invalid_arguments')
    return path


def write(path, value):
    require(not path.is_symlink(), '输出文件不得为 symlink')
    with NamedTemporaryFile('w', dir=path.parent, encoding='utf-8', delete=False) as stream:
        json.dump(value, stream, ensure_ascii=False)
    Path(stream.name).replace(path)


def seal(body, limit=MAX_PACKET_BYTES):
    body['packet_sha256'] = digest(body)
    enforce(body, limit)
    return body


def shard_packet(repo, ctx, slot, *, checked=None):
    from measure_code import measure
    plan = ctx['review_plan']
    paths = slot['paths']
    text = sorted(set(paths) - {row['path'] for row in slot['binary']})
    ref = None if plan['dirty'] else plan['head']
    key = slot['slot_id']
    measurement = measure(repo, text, ref=ref, policy_ref=ctx['policy_ref'] if ref else None, review=True)
    from .prompts import remaining_rules
    rules = ctx['rules']
    if ctx.get('hub_overhead'):
        rules = dict(rules, mdf=remaining_rules(rules['mdf']))
    body = dict(rules=rules, rules_content_sha256=digest(ctx['rules']), rules_sha256=ctx['rules_sha256'],
                context_sha256=ctx.get('context_sha256'), plan_sha256=plan['plan_sha256'],
                left=plan['left'], head=plan['head'], policy_ref=ctx['policy_ref'], round_number=plan['round_number'],
                snapshot_digest=ctx.get('snapshot_digest'), slot=slot, paths=paths, measurement=measurement,
                parent_adjudications=plan['parent_adjudications'][key],
                assigned_previous_findings=plan['assigned_previous_findings'][key])
    if plan.get('recheck', {}).get('changes'):
        body['changes'] = plan['recheck']['changes']
    for field in ('rule_diffs', 'policy_diffs'):
        if field in plan:
            body[field] = plan[field]
    if plan['dirty']:
        body.update(run_dir=ctx['run_dir'], layers={p: ctx['layers'][p] for p in paths})
    if 'target_ref_oids' in ctx:
        body['target_refs_sha256'] = digest(ctx['target_ref_oids'])
    if plan['integration']:
        body['commit_evidence'] = {k: v for k, v in plan['integration'].items() if k in ('own_commits', 'incoming_commits', 'merges', 'reasons')}
        if plan.get('rule_paths'):
            body['commit_evidence']['rule_paths'] = plan['rule_paths']
    reserve = ctx.get('hub_overhead', {}).get(key, HUB_WRAPPER_BYTES if ctx.get('snapshot_digest') else 0)
    if not ctx.get('snapshot_digest'):
        from .prompts import reviewer_prompt
        reserve = len(reviewer_prompt(plan['round_number'], key).encode())
    limit = MAX_PACKET_BYTES - reserve
    if checked is not None and not plan['integration']:
        # rules_content_sha256 绑定原文，另记是否按 Hub 协议裁剪。只复用签名，不共享可变载荷。
        inputs = digest([limit, bool(ctx.get('hub_overhead')), {k: v for k, v in body.items() if k != 'rules'}])
        prior = checked.get(('shard', key))
        if prior and prior[0] == inputs:
            return dict(body, packet_sha256=prior[1])
        packet = seal(body, limit)
        checked['shard', key] = inputs, packet['packet_sha256']
        return packet
    if plan['integration'] and serialized(dict(body, packet_sha256='0' * 64)) > limit:
        packet_files.compact_evidence(body, ctx)
    return seal(body, limit)


def fixed_context(repo, path):
    value = read_json(Path(path))
    if value.get('mode') == 'against':
        current = context(repo, against=value['against'])
        require(current == value, '独立 context 漂移')
        value.update(review_base=value['against'], review_head=value['head'], policy_ref=value['head'])
    else:
        previous = value['previous_report']
        left = previous['review_head'] if previous else value['review_base']
        current = context(repo, value['source'], value['review_head'], value['policy_ref'], left, previous)
        require(current == value, '交付 context 漂移')
    require(git_is_clean(repo) and sha(repo, 'HEAD') == value['review_head'], '只读快照漂移')
    return value


@review_object_reads()
def prepare_run(repo, root, request, context_file=None, *, saved=None, historical=False, original=None, prior_repair=None, prefix=None, storage=None):
    if saved and 'segment' in saved['plan']:
        from .segments import resume
        require(root.parent.name == 'segments', '段目录不符')
        return resume(repo, root.parent.parent, target=root)
    layer = _prepare_layer(repo, root, request, context_file, saved, historical, original, prior_repair, prefix, storage)
    pending = []
    prepared = next(layer)
    while prepared is None:
        pending.append((root, layer))
        root = root.parent
        saved = saved_layer(root)
        layer = _prepare_layer(repo, root, saved['request'], None, saved, True, None, None, prefix)
        prepared = next(layer)
    # 每次读取仍从子到父，复核从父到子。只有调用方可为目标层写汇总。
    while pending:
        parent = verify_prepared(repo, root, *prepared, historical=True, checked=prefix[root])
        root, layer = pending.pop()
        prepared = layer.send(parent)
    return prepared


def saved_layer(root):
    saved = read_json(root / 'plan.json')
    require(not saved['context_file'] and not saved['dirty'], '只读或 dirty 起审不可记录')
    return saved


def _prepare_layer(repo, root, request, context_file, saved, historical, original, prior_repair, prefix, storage=None):
    # 保全回放按原目录核对身份，所有文件仍从实际目录读取。
    original = original or root
    storage = storage or root
    checked = prefix.setdefault(root, {}) if prefix is not None and historical else None
    stamp = saved['snapshot_digest'] if historical else snapshot(repo)
    anchor = None
    delivery = None
    if context_file:
        ctx = fixed_context(repo, context_file)
    else:
        extra = {}
        bindings = {}
        abandoned = None
        data = delivery_of(repo)
        if data:
            delivery = attempt.identity(repo, data)
        if request['against']:
            request = dict(request, against=sha(repo, request['against']))
        frozen = request['frozen']
        active = attempt.active(repo, data) if frozen is not None and not historical else None
        snap = saved.get('review_snapshot') if historical else active[1]['review_snapshot'] if active else None
        if data and not snap and root.name != 'repair' and (not request['against'] or request['single'] or root.name == 'next'):
            if saved:
                anchor = saved['parent']
            else:
                pointer = history.instance_pointer(repo, data)
                from .rechecks import last_parent
                anchor = last_parent(repo, data, pointer) if pointer else None
        if request.get('verify_recheck') and not historical and not saved:
            from .rechecks import guard_dispatch
            guard = guard_dispatch(repo, root, request, data)
            request = dict(request, purpose='verify_recheck', identity=delivery, left=guard['left'],
                           head=guard['head'], parent_sha256=guard['parent_sha256'])
        if snap:
            left = snap['base']
            anchor = saved['parent'] if historical else history.predecessor(repo, data, left)
            if anchor and 'replaced' in anchor:
                require(ancestor(repo, read_json(Path(anchor['last']) / 'plan.json')['head'], snap['head']), '被替换轮次不在本次历史中')
            if anchor:
                require(root.name == 'next', '须从上轮已验目录的 next 派发')
                proofs = (snap or {}).get('material_proofs')
                observed = history.Evaluation()
                with observed.reading():
                    parent, prior, verified = history.verify_parent(repo, root.parent, anchor, left, data, proofs=proofs, frozen=snap)
                extra = dict(previous=prior, prior_plan=parent['plan'], history_verified=verified)
                if observed.nodes:
                    extra['observed'] = observed
            else:
                require(root.name not in ('repair', 'next'), '缺少必需父轮')
                history.manual_baseline(repo, data, left)
        elif anchor:
            require(original.name == 'next', '须从本实例上轮已验目录的 next 派发')
            from .rechecks import parent_checked
            left = request['against'] or parent_checked(anchor, anchor)
            binding = saved['plan'] if saved and request['against'] else None
            proofs = (saved.get('review_snapshot') or {}).get('material_proofs') if historical else None
            parent, prior, _ = history.verify_parent(repo, root.parent, anchor, left, data, proofs=proofs,
                                                      prefix=historical and request.get('verify_recheck'),
                                                      frozen=binding, bindings=bindings)
            if request['force'] and not request['against'] and not request['single']:
                from .preservation import replacement
                prior, abandoned = replacement(repo, root, data, anchor, prior, saved)
            extra = dict(previous=prior, prior_plan=parent['plan'])
        elif root.name in ('repair', 'next'):
            parent_saved = read_json(root.parent / 'plan.json')
            from .rechecks import is_recheck
            recheck_chain = is_recheck(parent_saved)
            if root.name == 'repair' and not historical and not saved:
                parent, prior = repair_parent(repo, root.parent, data)
            elif prior_repair is not None:
                parent, prior = prior_repair
                require(historical and root.name == 'repair' and parent_saved == parent, '修复父轮已变化')
            elif prefix is not None and root.parent in prefix and root.name == 'repair':
                # 保留从子到父的读取和首错顺序，等父层复核完再继续。
                parent, prior = yield None
            else:
                parent, prior = verify_run(repo, root.parent, historical=True, original=original.parent)
            if root.name == 'repair':
                require(request['against'] == parent['head'] and request['single'] and frozen is None, '修复窗须从上轮 HEAD 增量复审')
                if delivery:
                    from .recovery import binding
                    extra['recovery'] = binding(repo, root.parent, str(original.parent), parent, prior, saved)
                if recheck_chain:
                    owner = root.parent
                    while owner.name == 'repair':
                        owner = owner.parent
                    initial = read_json(owner / 'plan.json')
                    request = dict(request, purpose='verify_recheck', identity=initial['request'].get('identity') or delivery,
                                   parent_sha256=initial['plan'].get('recheck', {}).get('parent_sha256'))
            else:
                from mdf_core.workspace.clear_commits import load
                base = saved['prior_clear'] if historical else load(repo, 'code_review')
                left = request['against'] or base
                require(left and (parent['head'] == left or closing_only(repo, parent['head'], left)), '历史报告未覆盖本轮左端点')
            extra.update(previous=prior, prior_plan=parent['plan'])
        options = dict(request)
        ref = options.pop('extension', None)
        if ref:
            from .extensions import bind_source
            require(request.get('purpose') == 'verify_recheck', '仅专用 Recheck 可延伸')
            failures = bind_source(repo, original, storage, request, extra, saved)
        ctx = local(repo, **options, **extra, ref=saved['head'] if historical else None,
                    anchor=anchor, bound_plan=saved['plan'] if saved else None,
                    prior_clear=saved['prior_clear'] if historical else None, saved=saved if historical else None,
                    planned=checked,
                    repair=bool(delivery and original.name == 'repair'))
        if root.name == 'repair':
            ctx['repair_parent'] = parent
            switched = parent['plan_sha256'] if parent['plan'].get('abandoned') else parent['plan'].get('switch_root_sha256')
            if switched:
                plan = ctx['review_plan']
                plan.pop('plan_sha256')
                plan['switch_root_sha256'] = switched
                plan['plan_sha256'] = digest(plan)
            if not historical:
                owner = root.parent
                while owner.name == 'repair':
                    owner = owner.parent
                initial = read_json(owner / 'plan.json')
                if initial.get('review_snapshot'):
                    attempt.check_binding(repo, owner, initial)
        if snap:
            require(ctx['review_snapshot'] == snap, '待验合流快照发生变化')
        if anchor:
            plan = ctx['review_plan']
            plan.pop('plan_sha256')
            plan.update(bindings)
            if abandoned:
                require(plan.get('rule_diffs') or plan.get('policy_diffs'), '转完整轮须实际审查规则变化')
                plan['abandoned'] = abandoned
                for item in abandoned['failures']:
                    edge = item['edge']
                    if not any(e['boundary_id'] == edge['boundary_id'] for e in plan['boundaries']):
                        plan['boundaries'].append(dict(edge, boundary_id='old-' + digest(item), previous_check=item['check']))
            plan['parent_receipts_sha256'] = anchor.get('verification', anchor)['receipts_sha256']
            if 'replaced' in anchor:
                plan['superseded_sha256'] = anchor['replaced']['evidence_sha256']
            plan['plan_sha256'] = digest(plan)
        if ref:
            from .extensions import carry_edges
            plan = ctx['review_plan']
            plan.pop('plan_sha256')
            plan['source_sha256'] = digest(ref)
            if plan['mode'] == 'segmented':
                ctx['carried_edges'] = failures
            else:
                carry_edges(plan, failures)
            plan['plan_sha256'] = digest(plan)
    ctx['snapshot_digest'] = stamp
    plan = ctx['review_plan']
    if not context_file:
        ctx['hub_overhead'] = review_overhead(repo, root, delivery, data['slug'] if data else '', plan, stamp)
    # 已固定端点的合流和显式增量不依赖其他 worktree 的 clear。
    prior_clear = None if ctx.get('review_snapshot') or (request['single'] and request['against']) else ctx.get('clear_commit')
    record = dict(delivery=delivery, review_snapshot=ctx.get('review_snapshot'), parent=anchor,
                  plan=plan, request=request, prior_clear=prior_clear, context_file=context_file, context_sha256=ctx.get('context_sha256'),
                  snapshot_digest=stamp, left=plan['left'], head=plan['head'], rules_sha256=plan['rules_sha256'],
                  plan_sha256=plan['plan_sha256'], dirty=plan['dirty'])
    if delivery and not context_file:
        complete = not (request['against'] or request['single'] or request['frozen'])
        if root.name == 'repair':
            record['complete_history'] = parent.get('complete_history', False)
            if parent.get('review_snapshot') or parent.get('integration_repair'):
                record['integration_repair'] = True
                record['history_verified'] = parent['plan'].get('history_verified', parent.get('history_verified', False))
        elif complete:
            # 保留当时的目标 refs，防止后续合流把先前的本地侧线重新归为上游。
            ctx['target_ref_oids'] = saved['target_ref_oids'] if saved else attempt.inputs(repo, data, {}, plan['head'])
            record['target_ref_oids'] = ctx['target_ref_oids']
            record['complete_history'] = (plan['left'] == delivery['start'] or not ctx['clear_commit'] or request['force'] or ctx['rules_changed'] or
                                          (original.name == 'next' and parent.get('complete_history', False)))
    if plan['mode'] == 'segmented':
        record['container_plan_sha256'] = digest(record)
    if saved:
        require(record == saved, f'{root} 审查计划或快照漂移，轮次 {plan["round_number"]}，规则 {plan["rules_sha256"]}')
        root = storage
        if plan['dirty']:
            packet_files.dirty_layers(repo, root, ctx)
        ctx['packets'] = {}
        for slot in plan['slots']:
            expected = shard_packet(repo, ctx, slot, checked=checked)
            ctx['packets'][slot['slot_id']] = expected
            require(read_json(root / f"shard-{slot['slot_id']}.json") == expected, f'{root} 分片输入被修改，槽位 {slot["slot_id"]}')
        packet_files.index_files(root, ctx)
        if record['review_snapshot'] or record['delivery']:
            require(set(root.glob('shard-*.json')) == {root / f'shard-{key}.json' for key in ctx['packets']}, '分片集合不符')
        if record['review_snapshot'] and not historical:
            attempt.check_binding(repo, root, record)
    yield ctx, record


def receipt(root, key, packet):
    actual = read_json(root / f'shard-{key}.json')
    require(actual == packet, '分片输入被修改')
    return checked_receipt(read_json(root / 'reports' / f'{key}.json'), packet)


def checked_receipt(row, packet, path="$"):
    from .report import take_receipt
    return take_receipt(row, packet, path)


def boundary_input(repo, root, ctx, *, checked=None):
    reviewers = []
    for slot in ctx['review_plan']['slots']:
        key = slot['slot_id']
        row = receipt(root, key, ctx['packets'][key])
        validate_slot(ctx, slot, row, checked=checked)
        reviewers.append(row)
    stamps = [(root / 'reports' / (row['slot_id'] + '.json')).stat().st_mtime_ns for row in reviewers]
    if 'segment_range' in ctx:
        from .cumulative import build
        build(ctx, reviewers)
    batches = pages(ctx, reviewers, digest(stamps), checked=checked)
    return reviewers, (packet_files.page_index(ctx, batches), batches) if batches else None


@review_object_reads()
def verify_run(repo, root, *, historical=False, aggregate=False, original=None, writing=False, prefix=None):
    saved = saved_layer(root)
    ctx, record = prepare_run(repo, root, saved['request'], saved=saved, historical=historical, original=original, prefix=prefix)
    checked = prefix.get(root, {}) if prefix else None
    return verify_prepared(repo, root, ctx, record, historical=historical, aggregate=aggregate, writing=writing, checked=checked)


def verify_prepared(repo, root, ctx, record, *, historical, aggregate=False, writing=False, checked=None):
    if record['plan']['mode'] == 'segmented':
        from .segments import scan
        return scan(repo, root, ctx, record)
    require(record['plan']['mode'] != 'skip', '跳过的轮次不得推进 clear')
    reviewers, boundary = boundary_input(repo, root, ctx, checked=checked)
    reports = root / 'reports'
    expected = {r['slot_id'] for r in reviewers}
    result = packet_files.boundary_result(root, ctx, boundary, expected, aggregate)
    if 'repair_parent' in ctx:
        validate_repair(repo, ctx['repair_parent'], ctx['previous_report'], record)
    summary = reports / 'boundary.json'
    missing = aggregate and boundary and len(boundary[1]) > 1 and not summary.exists()
    require({p.stem for p in reports.glob('*.json')} == (expected - {'boundary'} if missing else expected), '回执与本轮槽位不符')
    receipts(ctx, reviewers, result, checked=checked)
    if missing:
        write(summary, dict(result, packet_sha256=boundary[0]['packet_sha256']))
    own = set((ctx.get('previous_report') or {}).get('local_commits', ()))
    if historical and 'target_ref_oids' in record:
        from .git_evidence import reachable
        refs = record['target_ref_oids'].values()
        own.update(reachable(repo, '--no-merges', record['head'], '--not', record['delivery']['start'], *refs))
    if record['review_snapshot']:
        own.update(record['plan']['integration']['own_commits'])
    report = dict(reviewers=reviewers, boundary_review=result, local_commits=sorted(own))
    verdicts.replay(root, ctx, record, report, writing=writing)
    return record, report


def repair_parent(repo, folder, data, *, first=True):
    """仅新窗首次验父可补多页汇总。已验及已被子轮使用的输入只读。"""
    from .rechecks import protect_write
    protect_write(folder / 'repair')
    require('segment' not in read_json(folder / 'plan.json')['plan'], '不能从历史段另开修复窗')
    root = folder
    while root.name == 'repair':
        root = root.parent
    pointer = history.instance_pointer(repo, data) if data else None
    require(str(root) != (pointer or {}).get('root') and not (folder / 'next/plan.json').exists(),
            '已验或已有后继的父轮只读，请从末次已验目录续办')
    first = first and not (folder / 'repair/plan.json').exists()
    initial = read_json(root / 'plan.json')
    if initial.get('review_snapshot'):
        _, state = attempt.check_binding(repo, root, initial)
        first = first and history.unverified_layer(root, folder, state)
    return verify_run(repo, folder, historical=True, aggregate=first)


def closing_paths(repo):
    from mdf_core.lifecycle.delivery_state import locate
    folder = locate(repo)[0].relative_to(repo)
    return {(folder / name).as_posix() for name in ('code-review.md', 'objectives.md')}


def closing_only(repo, left, head):
    from .materials import commits_between
    from mdf_core.lifecycle.incremental_plan import rule_paths
    allowed = closing_paths(repo)
    return (ancestor(repo, left, head) and changed_paths(repo, left, head) <= allowed
            and all(changed_paths(repo, base, tip) <= allowed - rule_paths(repo, base) - rule_paths(repo, tip)
                    for tip, base in commits_between(repo, left, head)))


def repair_paths(plan, report, touched, moves):
    boundary = report['boundary_review']
    findings = [f for row in [*report['reviewers'], boundary] for f in row['findings']]
    related = {f['path'] for f in findings}
    parent_moves = report.get('terminal_moves', plan.get('permission_moves', plan['exact_moves']))
    related.update(new for old, new in parent_moves.items() if old in related)
    evidence = [f['evidence'] for f in findings]
    failed = {c['boundary_id']: c['evidence'] for c in boundary['checks'] if c['result'] == 'finding' and not c['boundary_id'].startswith('cum:')}
    evidence.extend(failed.values())
    for edge in report.get('terminal_boundaries', plan['boundaries']):
        if edge['boundary_id'] in failed:
            related.update(edge[k] for k in ('contract', 'source_path', 'target_path') if edge.get(k))
    # 仅从 Git 给出的仓内变化路径中匹配完整引用，不能凭目录、模块或路径后缀放行。
    prose = 'classification' not in plan and not plan.get('indexes')
    related.update(p for p in touched if any(references_path(text, p, prose=prose) for text in evidence))
    related.update(new for old, new in moves.items() if old in related)
    return related


def related_paths(repo, record, report, touched, moves):
    related = repair_paths(record['plan'], report, touched, moves)
    anchor = record.get('parent')
    if anchor and 'replaced' in anchor:
        old, prior = superseded.recover(repo, Path(anchor['root']), Path(anchor['last']), anchor['replaced'])
        failures = dict(reviewers=[], boundary_review=dict(findings=[], checks=prior['boundary_review']['checks']))
        related.update(repair_paths(old['plan'], failures, touched, moves))
    return related


def authorized_moves(repo, parent, report, commits, extra, staged=None):
    from mdf_core.inspection.code_size import is_test_source
    from .capacity import exact_moves, measure_changes
    from .git_evidence import changes
    rows = changes(repo, {c for c, _ in commits})
    closing = closing_paths(repo)
    moved = set()
    for commit, base in commits:
        paths = set(rows[commit])
        permitted = related_paths(repo, parent, report, paths, {}) | moved
        pairs = exact_moves(measure_changes(repo, base, commit, paths)[0])
        moved.update(new for old, new in pairs.items() if old in permitted)
        bad = paths - permitted - moved - extra - closing - {p for p in paths if is_test_source(Path(p))}
        require(not bad, f'修复窗夹带未审改动 {base}..{commit} {sorted(bad)}，请回原入口')
    if staged:
        permitted = related_paths(repo, parent, report, set(staged), {}) | moved
        moved.update(new for old, new in exact_moves(staged).items() if old in permitted)
    return moved


def validate_repair(repo, record, report, repair, *, prefix=False):
    from mdf_core.inspection.code_size import is_test_source
    from mdf_core.lifecycle.delivery_state import locate
    from .fact_rules import rule_paths_at
    from .git_evidence import changes
    from .materials import commits_between
    from .rechecks import is_recheck, window_rows
    left, tip = record['head'], repair['head']
    moves = repair['plan'].get('permission_moves', repair['plan']['exact_moves'])
    extra = set(repair['plan'].get('recovery', {}).get('paths', []))
    require(left == repair['left'] and left != tip and ancestor(repo, left, tip), '修复窗端点不符')
    require(not rule_changes(repo, left, tip, False), '修复窗规则变化')
    touched = changed_paths(repo, left, tip)
    closing = closing_paths(repo)

    moved = set()

    def check(items, steps=()):
        related = related_paths(repo, record, report, items, moves) | extra | moved
        unrelated = items - related - closing - {p for p in items if is_test_source(Path(p))}
        for commit, names in steps:
            bad = unrelated.intersection(names)
            require(not bad, f'修复窗夹带未审改动 {left}..{tip} {commit} {sorted(bad)}，请回原入口')
        # 在途前缀可先提交相关测试或收口材料，完整窗口仍须命中相关路径。
        require(prefix or items & related,
                f'修复窗缺少对应 finding {left}..{tip} {sorted(items)}，请核对原范围和本窗补审绑定')
        require(not unrelated, f'修复窗存在无关改动 {sorted(unrelated)}')

    if extra or prefix or is_recheck(record) or record.get('review_snapshot') or record.get('integration_repair'):
        commits = commits_between(repo, left, tip)
        changed = changes(repo, {c for c, _ in commits})
        steps = [(c, set(changed[c])) for c, _ in commits]
        for commit, base in commits:
            rules = rule_paths_at(repo, base, required=True) | rule_paths_at(repo, commit, required=True)
            bad = rules.intersection(changed[commit])
            require(not bad, f'修复窗途中规则变化 {commit} {sorted(bad)}，回完整审查')
        all_paths = set().union(*(names for _, names in steps))
        if is_recheck(record):
            window_rows(repo, left, tip, locate(repo)[1], extra)
            moved = authorized_moves(repo, record, report, commits, extra)
            moves = {}
            require(not any(path.endswith('verification-report.md') for path in all_paths), '修复窗夹带未审改动')
        check(all_paths, steps)
    check(touched)


def coverage_gate(repo, left, head, pointer, run_dir):
    if not run_dir:
        return 'run_dir_required'
    root = destination(repo, run_dir)
    saved = read_json(root / 'plan.json')
    from .rechecks import last_parent
    data = delivery_of(repo)
    expected = last_parent(repo, data, pointer) if pointer and data else pointer
    require(saved['parent'] == expected, '完整交付父轮已变化或断链')
    prefix = {}
    record, report = verify_run(repo, root, prefix=prefix, historical=saved['head'] != head, aggregate=not (root / 'repair').exists())
    request = record['request']
    require(record['left'] == left, '左端点已变化')
    require(not request['against'] and not request['single'] and request['frozen'] is None, '局部审查不得推进 clear')
    while record['head'] != head:
        left = record['head']
        require(ancestor(repo, left, head) and not rule_changes(repo, left, head, False), '修复窗历史或规则变化')
        if closing_only(repo, left, head) and not (root / 'repair').exists():
            break
        root = root / 'repair'
        tip = read_json(root / 'plan.json')['head']
        require(tip != left and ancestor(repo, left, tip) and ancestor(repo, tip, head), '修复窗端点不符')
        repair, result = verify_run(repo, root, prefix=prefix, historical=tip != head, aggregate=not (root / 'repair').exists())
        require(repair['left'] == left and repair['head'] == tip, '修复窗端点不符')
        record, report = repair, result
    require(not (root / 'repair').exists(), '修复链末端与 HEAD 不符')
    verdicts.require_pass(report)
    return None


def publish_shards(repo, root, ctx, record, pending):
    from tempfile import TemporaryDirectory
    from mdf_core.lifecycle.delivery_state import write_json
    from .rechecks import protect_write
    protect_write(root)
    slots = {f"shard-{slot['slot_id']}.json": slot for slot in record['plan']['slots']}
    managed = record['delivery'] and not record['context_file'] and root.name in ('next', 'repair')
    switch = record['plan'].get('abandoned')
    if pending:
        path, state = pending
        require(record['review_snapshot'] == state['review_snapshot'] and not record['dirty'], '合流派发须固定 clean HEAD')
        if state.get('review_bound'):
            attempt.check_binding(repo, root, record)
            require(read_json(root / 'plan.json') == record, '仅允许同一输入续办')
            prepare_run(repo, root, record['request'], saved=record)
            return list(slots)
        require(not root.exists() or not any(root.iterdir()), '首次合流派发须使用空目录')
    elif managed:
        if (root / 'plan.json').is_file():
            require(not any(p.is_symlink() for p in root.rglob('*')), f'派发输入不得含 symlink {root}')
            old = read_json(root / 'plan.json')
            if old == record:
                resumed, _ = prepare_run(repo, root, record['request'], saved=record)
                if any(root.glob('boundary-*.json')) or any((root / 'reports').glob('boundary*.json')):
                    _, batch = boundary_input(repo, root, resumed)
                    packet_files.check_inputs(root, batch)
                return list(slots)
            require(switch and old.get('plan_sha256') == switch['plans'][0],
                    f'{root} 输入不同，须按原请求续办，转完整轮先保全旧包')
        elif root.exists():
            require(not any(root.iterdir()), f'{root} 非空，须恢复原派发输入')
        if not switch and root.name == 'next':
            require(not (root.parent / '.review-switch.json').exists(), '请续办原完整轮切换')
    elif (root / 'plan.json').is_file():
        old = read_json(root / 'plan.json')
        require(not old.get('review_snapshot'), '不得覆盖合流记录')
        require(not (root / verdicts.NAME).exists(), '已有裁定记录，不得覆盖派发输入')
        require(root.name not in ('next', 'repair') or not old.get('delivery'), '不得覆盖本地交付记录')
    else:
        require(not any(root.glob('boundary-*.json')) and not (root / 'reports/boundary.json').exists(), '输出目录含未归属的边界文件')
    root.parent.mkdir(parents=True, exist_ok=True)
    with TemporaryDirectory(dir=root.parent) as folder:
        stage = Path(folder)
        (stage / 'reports').mkdir()
        if record['dirty']:
            packet_files.dirty_layers(repo, root, ctx, stage)
        packets = {name: shard_packet(repo, ctx, slot) for name, slot in slots.items()}
        packet_files.index_files(stage, ctx, create=True)
        for name, packet in {**packets, 'plan.json': record}.items():
            write(stage / name, packet)
            require(read_json(stage / name) == packet, '派发落盘不完整')
        require(snapshot(repo) == record['snapshot_digest'], '落盘期间快照漂移')
        if pending:
            require(attempt.active(repo, delivery_of(repo)) == pending, '派发期间合流尝试变化')
            if record['parent']:
                from .rechecks import check_frozen_parent
                with history.Evaluation().reading():
                    check_frozen_parent(repo, delivery_of(repo), record['review_snapshot'], anchor=record['parent'])
            stage.replace(root)
            try:
                require(snapshot(repo) == record['snapshot_digest'] and read_json(path) == state, '绑定前快照漂移')
                if state.get('superseded'):
                    previous = state['superseded']
                    require(digest(superseded.observed(Path(previous['run_dir']))) == previous['evidence_sha256'], '派发期间前轮变化')
                write_json(path, dict(state, review_binding=attempt.binding(root, record), review_bound=True,
                                      observed=superseded.observed(root), reports_stamp=(root / 'reports').stat().st_mtime_ns))
            except BaseException:
                root.replace(stage)
                raise
        elif switch:
            from .preservation import isolate
            isolate(repo, root, delivery_of(repo), record, stage)
        elif managed:
            require(not root.exists() or not any(root.iterdir()), f'派发期间目录已占用 {root}')
            stage.replace(root)
        else:
            (root / 'reports').mkdir(parents=True, exist_ok=True)
            for file in stage.glob('layer-*'):
                file.replace(root / file.name)
            for file in stage.glob('*.json'):
                file.replace(root / file.name)
    return list(packets)


def command_packet(args):
    repo = repo_path(args.repo)
    require_git_root(repo)
    raw = Path(args.output_dir).expanduser().absolute()
    root = destination(repo, args.output_dir, readonly=bool(args.context_file))
    if root.name in ('next', 'repair') or raw.name in ('next', 'repair'):
        require(not raw.is_symlink() and not raw.parent.is_symlink(), '本地接续目录不得为 symlink')
    reports = root / 'reports'
    require(not reports.is_symlink(), '回执目录不得为 symlink')
    result = dict(output_dir=str(root), stage=args.stage)
    from .rechecks import is_recheck, protect_write
    source = getattr(args, 'adjudications_file', None)
    require(bool(source) == (args.stage == 'adjudicate'), 'adjudicate 须且仅可搭配 --adjudications-file')
    if args.stage == 'adjudicate':
        from mdf_core.lifecycle.pull_finish import finish_lock
        require(not any((args.context_file, args.against, args.initial_base, args.force, args.no_capacity_guard,
                         args.single_incremental, args.paths_file, args.verify_recheck)), 'adjudicate 只接受已派发的当前层')
        with finish_lock(repo):
            result.update(verdicts.append(repo, root, source))
        return emit(dict(ok=True, operation='review-packet', result=result))
    if args.stage == 'recheck-next':
        from mdf_core.lifecycle.pull_finish import finish_lock
        from .segments import resume
        require(not any((args.context_file, args.against, args.initial_base, args.force, args.no_capacity_guard,
                         args.single_incremental, args.paths_file, args.verify_recheck)), 'recheck-next 只接受分段层目录')
        with finish_lock(repo):
            result['recheck'] = resume(repo, root)
        return emit(dict(ok=True, operation='review-packet', result=result))
    if args.stage == 'recheck':
        require(not any((args.context_file, args.against, args.initial_base, args.force, args.no_capacity_guard,
                         args.single_incremental, args.paths_file, getattr(args, 'verify_recheck', False))),
                'stage recheck 只接受这次 Recheck 根')
        from mdf_core.lifecycle.pull_finish import finish_lock
        from .rechecks import accept_recheck
        with finish_lock(repo):
            result = accept_recheck(repo, root)
        return emit(dict(ok=True, operation='review-packet', result=result))
    if args.stage == 'verify':
        require(not any((args.context_file, args.against, args.initial_base, args.force, args.no_capacity_guard,
                         args.single_incremental, args.paths_file, getattr(args, 'verify_recheck', False))),
                'verify 只接受本地合流目录')
        from mdf_core.lifecycle.pull_finish import finish_lock
        with finish_lock(repo):
            result = history.verify_integration(repo, root, sha(repo, 'HEAD'))
        return emit(dict(ok=True, operation='review-packet', result=result))
    if args.stage == 'shards':
        from mdf_core.lifecycle.pull_finish import finish_lock
        require(not any(p.name == 'segments' and (p.parent / 'plan.json').is_file() for p in root.parents),
                '分段目录仅由 recheck-next 派发')
        request = options(args)
        path = str(Path(args.context_file).resolve()) if args.context_file else None
        require(not path or not any(v is not None and v is not False for v in request.values()), 'context-file 不接受覆盖参数')
        locked = not path and (root.name in ('next', 'repair') or request['frozen'] is not None)
        with finish_lock(repo) if locked else nullcontext():
            pending = attempt.active(repo, delivery_of(repo)) if request['frozen'] is not None else None
            if locked and request['single'] and request['against'] and not pending:
                from .extensions import resume_request
                request = resume_request(root, request, sha(repo, 'HEAD'))
            ctx, record = prepare_run(repo, root, request, path)
            stop = None
            if is_recheck(record):
                from .extensions import extend
                ctx, record, stop = extend(repo, root, request, ctx, record)
            if stop:
                result['recheck'] = stop
                files = []
            elif record['plan']['mode'] == 'segmented':
                from .segments import dispatch
                result['recheck'] = dispatch(repo, root, ctx, record)
                files = []
            else:
                files = publish_shards(repo, root, ctx, record, pending)
            if record.get('integration_repair'):
                superseded.remember(repo, root, record)
        result.update(files=files, plan_sha256=record['plan_sha256'], snapshot_digest=record['snapshot_digest'])
        return emit(dict(ok=True, operation='review-packet', result=result))
    saved = read_json(root / 'plan.json')
    from mdf_core.lifecycle.pull_finish import finish_lock
    protect_write(root)
    locked = saved.get('delivery') or root.name in ('next', 'repair') or is_recheck(saved)
    with finish_lock(repo) if locked else nullcontext():
        protect_write(root)
        require(read_json(root / 'plan.json') == saved, '原包已移动')
        if args.context_file:
            require(str(Path(args.context_file).resolve()) == saved['context_file'], 'context-file 与 2A 不符')
        destination(repo, root, readonly=bool(saved['context_file']))
        ctx, record = prepare_run(repo, root, saved['request'], saved['context_file'], saved=saved)
        require(record['plan']['mode'] != 'skip', '跳过的轮次不运行 boundary')
        require(record['plan']['mode'] != 'segmented', '仅实际审查段运行 boundary')
        _, boundary = boundary_input(repo, root, ctx)
        result.update(boundary_required=bool(boundary))
        require(snapshot(repo) == record['snapshot_digest'], '落盘期间快照漂移')
        old = root / 'boundary-packet.json'
        if (not boundary and old.is_file()) or (boundary and (not old.is_file() or read_json(old) != boundary[0])):
            if (root / verdicts.NAME).exists():
                verdicts.writable(repo, root)
            (reports / 'boundary.json').unlink(missing_ok=True)
            for page in reports.glob('boundary-*.json'):
                page.unlink()
            (root / 'verification.json').unlink(missing_ok=True)
            for path in root.glob('boundary-*.json'):
                if path == old or path.stem.removeprefix('boundary-').isdigit():
                    path.unlink()
        if boundary:
            packet, batches = boundary
            if len(batches) > 1:
                for i, page in enumerate(batches):
                    page_file = root / f'boundary-{i+1}.json'
                    if not page_file.exists() or read_json(page_file) != page:
                        write(page_file, page)
            if not old.exists() or read_json(old) != packet:
                write(old, packet)
            result.update(packet_sha256=packet['packet_sha256'], pages=len(batches))
        if 'segment' in record['plan'] and not boundary:
            path = root / 'handoff.json'
            handoff = dict(boundary_required=False, receipts_sha256=digest(verdicts.inputs(root)))
            if not path.exists() or read_json(path) != handoff:
                write(path, handoff)
        superseded.remember(repo, root, record)
    emit(dict(ok=True, operation='review-packet', result=result))
