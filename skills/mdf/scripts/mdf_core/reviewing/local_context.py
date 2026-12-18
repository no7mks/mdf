"""本地审查的可重算快照、隔离载荷与收口覆盖门。"""
import json
from contextlib import nullcontext
from pathlib import Path
from tempfile import NamedTemporaryFile

from mdf_core.foundation.errors import MDFError, emit
from mdf_core.hub.envelope import HUB_WRAPPER_BYTES, snapshot, review_overhead
from mdf_core.lifecycle.delivery_state import digest
from .reviewer_cli import read_json
from mdf_core.workspace.gitutil import git_is_clean, repo_path, require_git_root, review_object_reads
from mdf_core.workspace.merge_policy import ancestor
from .boundaries import pages
from . import attempt, history, packet_files, superseded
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


def header():
    path = Path(__file__).resolve().parents[3] / 'references/dispatch-header.md'
    return path.read_text().split('```text\n', 1)[1].split('\n```', 1)[0]


def seal(body, limit=MAX_PACKET_BYTES):
    body['packet_sha256'] = digest(body)
    enforce(body, limit)
    return body


def shard_packet(repo, ctx, slot, *, index_dir=None):
    from .dispatch import overhead, reviewer, budget
    plan = ctx['review_plan']
    key = slot['slot_id']
    checks = set(slot['assigned_boundary_ids'])
    edges = [e for e in plan['boundaries'] if e['boundary_id'] in checks]
    pointers = {p['path'] for p in slot['contracts']}
    pointers.update(e.get(key) for e in edges for key in ('source_path', 'target_path', 'contract', 'source') if e.get(key) in ctx['versions'])
    body = dict(dispatch_header=header(), rules=ctx['rules'], rules_sha256=ctx['rules_sha256'],
                context_sha256=ctx.get('context_sha256'), plan_sha256=plan['plan_sha256'],
                left=plan['left'], head=plan['head'], policy_ref=ctx.get('policy_ref', plan['head']), round_number=plan['round_number'],
                snapshot_digest=None if ctx.get('context_sha256') else ctx.get('snapshot_digest'),
                slot={k: v for k, v in slot.items() if k != 'measurement'}, measurement=dict(slot['measurement']),
                list_sha256=slot['list_sha256'], item_count=len(slot['items']), boundaries=edges,
                contract_versions={p: ctx['versions'].get(p, []) for p in sorted(pointers)},
                assigned_previous_findings=plan['assigned_previous_findings'][key])
    if 'delivery_binding' in ctx:
        body['delivery_binding'] = ctx['delivery_binding']
    if 'target_ref_oids' in ctx:
        body['target_refs_sha256'] = digest(ctx['target_ref_oids'])
    if plan['integration']:
        body['commit_evidence'] = {k: v for k, v in plan['integration'].items() if k in ('own_commits', 'incoming_commits', 'merges', 'reasons')}
        if plan.get('rule_paths'):
            body['commit_evidence']['rule_paths'] = plan['rule_paths']

    def reserve():
        directory = index_dir if 'item_pages' in body else None
        prompt = reviewer(key, plan['round_number'], index_dir=directory)
        return max(ctx.get('hub_overhead', {}).get(key, 0), overhead(prompt, 'cursor'))

    def oversized():
        return serialized(dict(body, packet_sha256='0' * 64)) + reserve() > MAX_PACKET_BYTES

    if plan['integration'] and oversized():
        packet_files.compact_evidence(body, ctx)
    if oversized() and slot['items']:
        packet_files.compact_items(body, ctx)
    body['packet_sha256'] = digest(body)
    budget(body, MAX_PACKET_BYTES, reserve())
    return body


def fixed_context(repo, path):
    value = read_json(Path(path))
    if value.get('mode') == 'against':
        current = context(repo, against=value['against'], max_shards=value['max_shards'])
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
def prepare_run(repo, root, request, context_file=None, *, saved=None, historical=False):
    stamp = saved['snapshot_digest'] if historical else snapshot(repo)
    anchor = None
    delivery = None
    request = dict(request)
    require(set(request) <= {'against', 'single', 'force', 'initial_base', 'frozen', 'repair_basis', 'max_shards'}, '未知的请求字段')
    if 'max_shards' in request:
        require(type(request['max_shards']) is int and request['max_shards'] > 0, '无效的原始分片上限')
    basis = request.pop('repair_basis', None)
    isolated = bool(context_file or request.get('max_shards'))
    if context_file:
        ctx = fixed_context(repo, context_file)
        if ctx.get('mode') == 'against':
            require(not saved or request.get('max_shards') == ctx['max_shards'], '不可替换独立请求上限')
            request['max_shards'] = ctx['max_shards']
        require(all(k == 'max_shards' or v in (False, None) for k, v in request.items()), '只读 context 禁止覆盖')
    else:
        extra = {}
        data = delivery_of(repo)
        if data:
            delivery = attempt.identity(repo, data)
        if request['against']:
            require(root.name != 'next' or request['single'], '独立 against 不可借用 next')
            request = dict(request, against=sha(repo, request['against']))
            require(request['single'] or 'max_shards' in request, '缺少原始独立请求')
        frozen = request['frozen']
        active = attempt.active(repo, data) if frozen is not None and not historical else None
        snap = saved.get('review_snapshot') if historical else active[1]['review_snapshot'] if active else None
        if snap:
            left = snap['base']
            anchor = saved['parent'] if historical else history.predecessor(repo, data, left)
            if anchor and 'replaced' in anchor:
                require(ancestor(repo, read_json(Path(anchor['last']) / 'plan.json')['head'], snap['head']), '被替换轮次不在本次历史中')
            if anchor:
                require(root.name == 'next', '须从上轮已验目录的 next 派发')
                parent, prior, verified = history.verify_parent(repo, root.parent, anchor, left, data)
                extra = dict(previous=prior, prior_plan=parent['plan'], history_verified=verified)
            else:
                require(root.name not in ('repair', 'next'), '缺少必需父轮')
                history.manual_baseline(repo, data, left)
        elif root.name in ('repair', 'next'):
            parent, prior = verify_run(repo, root.parent, historical=True)
            isolated = parent['isolated']
            require(not isolated or root.name == 'repair', '独立根不得经 next 续办')
            require(parent['delivery'] == delivery, '父轮交付身份不符')
            if root.name == 'repair':
                require(request['against'] == parent['head'] and request['single'] and frozen is None
                        and not request['force'] and not request['initial_base'], '修复窗须从上轮 HEAD 增量复审')
                basis = accepted_basis(root.parent, parent, prior)
                require(historical or git_is_clean(repo), '修复窗需要 clean HEAD')
            else:
                from mdf_core.workspace.clear_commits import load
                base = saved['prior_clear'] if historical else load(repo, 'code_review')
                left = request['against'] or base
                require(left and (parent['head'] == left or closing_only(repo, parent['head'], left)), '历史报告未覆盖本轮左端点')
            extra = dict(previous=prior, prior_plan=parent['plan'])
        ctx = local(repo, **request, **extra, isolated=isolated, ref=saved['head'] if historical else None,
                    prior_clear=saved['prior_clear'] if historical else None, saved=saved if historical else None)
        if root.name == 'repair':
            plan = ctx['review_plan']
            plan.pop('plan_sha256')
            plan['parent_plan_sha256'] = parent['plan_sha256']
            plan['accepted'] = basis['accepted']
            plan['plan_sha256'] = digest(plan)
            ctx['repair_parent'] = parent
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
            plan['parent_receipts_sha256'] = anchor.get('verification', anchor)['receipts_sha256']
            if 'replaced' in anchor:
                plan['superseded_sha256'] = anchor['replaced']['evidence_sha256']
            plan['plan_sha256'] = digest(plan)
    destination(repo, root, readonly=isolated)
    if basis:
        require(root.name == 'repair' and not context_file, '非法修复依据')
        request['repair_basis'] = basis
    ctx['snapshot_digest'] = stamp
    plan = ctx['review_plan']
    if not isolated:
        ctx['hub_overhead'] = review_overhead(repo, root, delivery, data['slug'] if data else '', plan, stamp)
    if not context_file:
        ctx['delivery_binding'] = digest([str(root), str(repo), ctx.get('hub_overhead', {}), request, delivery])
    # 已固定端点的合流和显式增量不依赖其他 worktree 的 clear。
    prior_clear = None if ctx.get('review_snapshot') or (request['single'] and request['against']) else ctx.get('clear_commit')
    binding = dict(repo=str(repo), branch=git(repo, "branch", "--show-current").stdout.strip(), run=str(root),
                   delivery=delivery, request=request, context_file=context_file, head=plan['head'], snapshot=stamp)
    record = dict(delivery=delivery, isolated=isolated, binding=binding, root_request_sha256=basis['root_request_sha256'] if basis else digest(binding),
                  review_snapshot=ctx.get('review_snapshot'), parent=anchor,
                  plan=plan, request=request, prior_clear=prior_clear, context_file=context_file, context_sha256=ctx.get('context_sha256'),
                  snapshot_digest=stamp, left=plan['left'], head=plan['head'], rules_sha256=plan['rules_sha256'],
                  plan_sha256=plan['plan_sha256'], dirty=plan['dirty'])
    if not context_file:
        record['delivery_binding'] = ctx['delivery_binding']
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
                                          (root.name == 'next' and parent.get('complete_history', False)))
    if basis:
        validate_repair(repo, parent, prior, record)
    if saved:
        require(not (root / 'request.json').is_symlink() and read_json(root / 'request.json') == binding, '原始请求或投递目录变化')
        packet_files.version_file(root, ctx)
        require(record == saved, '审查计划或快照漂移')
        ctx['packets'] = {}
        for slot in plan['slots']:
            expected = shard_packet(repo, ctx, slot)
            ctx['packets'][slot['slot_id']] = expected
            require(read_json(root / f"shard-{slot['slot_id']}.json") == expected, '分片输入被修改')
        packet_files.index_files(root, ctx)
        require(set(root.glob('shard-*.json')) == {root / f'shard-{key}.json' for key in ctx['packets']}, '分片集合不符')
        if not historical:
            require(snapshot(repo) == stamp, '重放期间工作区变化')
        if record['review_snapshot'] and not historical:
            attempt.check_binding(repo, root, record)
    return ctx, record


def receipt(root, key, packet):
    actual = read_json(root / f'shard-{key}.json')
    require(actual == packet, '分片输入被修改')
    row = read_json(root / 'reports' / f'{key}.json')
    require(row.get('packet_sha256') == packet['packet_sha256'], '回执与分片不符')
    require(not row.get('incomplete') and not row.get('unreviewed'), '分片尚未完成')
    return row


def boundary_input(repo, root, ctx):
    reviewers = []
    for slot in ctx['review_plan']['slots']:
        key = slot['slot_id']
        row = receipt(root, key, ctx['packets'][key])
        validate_slot(ctx, slot, row)
        reviewers.append(row)
    stamps = [(root / 'reports' / (row['slot_id'] + '.json')).stat().st_mtime_ns for row in reviewers]
    batches = pages(ctx, reviewers, digest(stamps))
    return reviewers, (packet_files.page_index(ctx, batches), batches) if batches else None


@review_object_reads()
def verify_run(repo, root, *, historical=False, aggregate=False):
    saved = read_json(root / 'plan.json')
    require(not saved['context_file'] and not saved['dirty'], '只读或 dirty 起审不可记录')
    ctx, record = prepare_run(repo, root, saved['request'], saved=saved, historical=historical)
    require(record['plan']['mode'] != 'skip', '跳过的轮次不得推进 clear')
    reviewers, boundary = boundary_input(repo, root, ctx)
    reports = root / 'reports'
    expected = {r['slot_id'] for r in reviewers}
    result = packet_files.boundary_result(root, ctx, boundary, expected, aggregate)
    if 'repair_parent' in ctx:
        validate_repair(repo, ctx['repair_parent'], ctx['previous_report'], record)
    require({p.stem for p in reports.glob('*.json')} == expected, '回执与本轮槽位不符')
    receipts(ctx, reviewers, result)
    own = set((ctx.get('previous_report') or {}).get('local_commits', ()))
    if historical and 'target_ref_oids' in record:
        from .git_evidence import reachable
        refs = record['target_ref_oids'].values()
        own.update(reachable(repo, '--no-merges', record['head'], '--not', record['delivery']['start'], *refs))
    if record['review_snapshot']:
        own.update(record['plan']['integration']['own_commits'])
    return record, dict(reviewers=reviewers, boundary_review=result, local_commits=sorted(own))


def closing_paths(repo):
    from mdf_core.lifecycle.delivery_state import locate
    folder = locate(repo)[0].relative_to(repo)
    return {(folder / name).as_posix() for name in ('code-review.md', 'objectives.md')}


def closing_only(repo, left, head):
    return ancestor(repo, left, head) and changed_paths(repo, left, head) <= closing_paths(repo)


def basis_of(root, record, report, accepted):
    rows = [*report['reviewers'], report['boundary_review']]
    ids = {f['id'] for row in rows for f in row['findings']}
    require(isinstance(accepted, list) and all(isinstance(key, str) for key in accepted), '采纳 ID 必须为字符串列表')
    require(accepted and len(set(accepted)) == len(accepted) and set(accepted) <= ids, '采纳 ID 缺失、重复或不属于父轮')
    replies = [(p.name, read_json(p), p.stat().st_mtime_ns) for p in sorted((root / 'reports').glob('*.json'))]
    return dict(parent_plan_sha256=record['plan_sha256'], parent_head=record['head'], root_request_sha256=record['root_request_sha256'],
                receipts_sha256=digest(replies), accepted=sorted(accepted))


def accepted_basis(root, record, report):
    file = root / 'repair-basis.json'
    require(file.is_file() and not file.is_symlink(), '缺少裁定依据')
    bound = read_json(file)
    require(bound == basis_of(root, record, report, bound.get('accepted')), '裁定与父轮签收不符')
    return bound


def repair_paths(plan, report, accepted, moves):
    from .attestation import edge_paths
    related = set()
    edges = {e['boundary_id']: e for e in plan['boundaries']}
    accepted = set(accepted)
    for row in [*report['reviewers'], report['boundary_review']]:
        for finding in row['findings']:
            if finding['id'] in accepted:
                related.add(finding['path'])
                related.update(a['path'] for a in finding['anchors'] if a['path'])
        for check in row['checks'] if row['id'] == 'boundary' else row['boundary_checks']:
            if check['result'] != 'finding' or not accepted.intersection(check['finding_ids']):
                continue
            edge = edges.get(check['boundary_id'])
            if edge:
                require(isinstance(check.get('locations'), list), '失败边缺少定位清单')
                # 只使用本份已验回执中的精确定位，不能凭模块首文件、同目录或自由文本授权。
                related.update(edge_paths(edge).intersection(p['path'] for p in check['locations']))
    for mapping in (plan['exact_moves'], moves):
        related.update(new for old, new in mapping.items() if old in related)
    return related


def validate_repair(repo, record, report, repair):
    from mdf_core.inspection.code_size import is_test_source
    left, tip = record['head'], repair['head']
    require(left == repair['left'] and left != tip and ancestor(repo, left, tip), '修复窗端点不符')
    require(not rule_changes(repo, left, tip, False), '修复窗规则变化')
    if record.get('review_snapshot') or record.get('integration_repair') or record['isolated']:
        from .git_evidence import changes, reachable
        from mdf_core.lifecycle.incremental_plan import rule_paths
        commits = reachable(repo, tip, '^' + left)
        require(not reachable(repo, '--merges', tip, '^' + left), '修复窗不得包含新合流')
        rules = rule_paths(repo, left) | rule_paths(repo, tip)
        touched_all = {p for items in changes(repo, commits).values() for p in items}
        require(not rules.intersection(touched_all), '修复窗途中规则变化')
    touched = changed_paths(repo, left, tip)
    related = repair_paths(record['plan'], report, repair['request']['repair_basis']['accepted'], repair['plan']['exact_moves'])
    require(touched & related, '修复窗缺少对应 finding')
    allowed = related | {p for p in touched if is_test_source(Path(p))}
    if record["delivery"]:
        allowed |= closing_paths(repo)
    if record.get('review_snapshot') or record.get('integration_repair') or record['isolated']:
        require(touched_all <= allowed, '修复窗夹带未审改动')
    require(touched <= allowed, '修复窗存在无关改动')


def coverage_gate(repo, left, head, initial_base, run_dir):
    if not run_dir:
        normal = local(repo, initial_base=initial_base)
        if normal['review_base'] != left:
            normal = local(repo, initial_base=initial_base, force=True)
        plan = normal['review_plan']
        if plan['mode'] == 'skip':
            return 'skip_review'
        return 'run_dir_required'
    root = destination(repo, run_dir)
    saved = read_json(root / 'plan.json')
    record, report = verify_run(repo, root, historical=saved['head'] != head, aggregate=True)
    request = record['request']
    require(record['left'] == left, '左端点已变化')
    require(not request['against'] and not request['single'] and request['frozen'] is None, '局部审查不得推进 clear')
    while record['head'] != head:
        left = record['head']
        require(ancestor(repo, left, head) and not rule_changes(repo, left, head, False), '修复窗历史或规则变化')
        if closing_only(repo, left, head) and not (root / 'repair').exists():
            return None
        root = root / 'repair'
        tip = read_json(root / 'plan.json')['head']
        require(tip != left and ancestor(repo, left, tip) and ancestor(repo, tip, head), '修复窗端点不符')
        repair, result = verify_run(repo, root, historical=tip != head, aggregate=True)
        require(repair['left'] == left and repair['head'] == tip, '修复窗端点不符')
        record, report = repair, result
    return None


def publish_shards(repo, root, ctx, record, pending):
    from tempfile import TemporaryDirectory
    from mdf_core.lifecycle.delivery_state import write_json
    packets = {f"shard-{slot['slot_id']}.json": shard_packet(repo, ctx, slot) for slot in record['plan']['slots']}
    if not pending and root.exists() and any(root.iterdir()):
        require(read_json(root / 'plan.json') == record, '不得改写原 run 的输入')
        prepare_run(repo, root, record['request'], record['context_file'], saved=record)
        return list(packets)
    if pending:
        path, state = pending
        require(record['review_snapshot'] == state['review_snapshot'] and not record['dirty'], '合流派发须固定 clean HEAD')
        if state.get('review_bound'):
            attempt.check_binding(repo, root, record)
            require(read_json(root / 'plan.json') == record, '仅允许同一输入续办')
            prepare_run(repo, root, record['request'], saved=record)
            return list(packets)
        require(not root.exists() or not any(root.iterdir()), '首次合流派发须使用空目录')
    elif (root / 'plan.json').is_file():
        require(not read_json(root / 'plan.json').get('review_snapshot'), '不得覆盖合流记录')
    else:
        require(not any(root.glob('boundary-*.json')) and not (root / 'reports/boundary.json').exists(), '输出目录含未归属的边界文件')
    root.parent.mkdir(parents=True, exist_ok=True)
    with TemporaryDirectory(dir=root.parent) as folder:
        stage = Path(folder)
        (stage / 'reports').mkdir()
        packet_files.index_files(stage, ctx, create=True)
        write(stage / 'request.json', record['binding'])
        packet_files.version_file(stage, ctx, create=True)
        for name, packet in {**packets, 'plan.json': record}.items():
            write(stage / name, packet)
            require(read_json(stage / name) == packet, '派发落盘不完整')
        require(snapshot(repo) == record['snapshot_digest'], '落盘期间快照漂移')
        if pending:
            require(attempt.active(repo, delivery_of(repo)) == pending, '派发期间合流尝试变化')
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
        else:
            stage.replace(root)
    return list(packets)


def command_packet(args):
    repo = repo_path(args.repo)
    require_git_root(repo)
    root = destination(repo, args.output_dir, readonly=bool(args.context_file))
    if args.stage != "shards" and any((args.against, args.initial_base, args.force, args.max_shards, args.single_incremental, args.paths_file)):
        raise MDFError("续办不接受请求覆盖", code="invalid_arguments")
    reports = root / 'reports'
    require(not reports.is_symlink(), '回执目录不得为 symlink')
    result = dict(output_dir=str(root), stage=args.stage)
    if args.stage == 'adjudicate':
        require(not args.context_file and args.accept, '须给出采纳 ID')
        record, report = verify_run(repo, root, aggregate=True)
        basis = basis_of(root, record, report, args.accept)
        file = root / 'repair-basis.json'
        require(not file.exists() or read_json(file) == basis, '不得替换已冻结的裁定')
        require(git_is_clean(repo) and snapshot(repo) == record['snapshot_digest'], '裁定前快照变化')
        if not file.exists():
            with file.open('x', encoding='utf-8') as stream:
                json.dump(basis, stream, ensure_ascii=False)
        return emit(dict(ok=True, operation='review-packet', result=basis))
    require(not args.accept, '--accept 仅适用于 adjudicate')
    if args.stage == 'verify':
        require(not any((args.context_file, args.against, args.initial_base, args.force, args.max_shards,
                         args.single_incremental, args.paths_file)), 'verify 只接受本地合流目录')
        from mdf_core.lifecycle.pull_finish import finish_lock
        with finish_lock(repo):
            result = history.verify_integration(repo, root, sha(repo, 'HEAD'))
        return emit(dict(ok=True, operation='review-packet', result=result))
    if args.stage == 'shards':
        from mdf_core.lifecycle.pull_finish import finish_lock
        request = options(args)
        path = str(Path(args.context_file).resolve()) if args.context_file else None
        require(not path or not any(v is not None and v is not False for v in request.values()), 'context-file 不接受覆盖参数')
        with finish_lock(repo) if request['frozen'] is not None or (root.name == 'repair' and not path) else nullcontext():
            pending = attempt.active(repo, delivery_of(repo)) if request['frozen'] is not None else None
            ctx, record = prepare_run(repo, root, request, path)
            files = publish_shards(repo, root, ctx, record, pending)
            if record.get('integration_repair'):
                superseded.remember(repo, root, record)
        result.update(files=files, plan_sha256=record['plan_sha256'], snapshot_digest=record['snapshot_digest'])
        return emit(dict(ok=True, operation='review-packet', result=result))
    saved = read_json(root / 'plan.json')
    from mdf_core.lifecycle.pull_finish import finish_lock
    with finish_lock(repo) if saved.get('review_snapshot') or saved.get('integration_repair') else nullcontext():
        if args.context_file:
            require(str(Path(args.context_file).resolve()) == saved['context_file'], 'context-file 与 2A 不符')
        destination(repo, root, readonly=saved['isolated'])
        ctx, record = prepare_run(repo, root, saved['request'], saved['context_file'], saved=saved)
        _, boundary = boundary_input(repo, root, ctx)
        result.update(boundary_required=bool(boundary))
        require(snapshot(repo) == record['snapshot_digest'], '落盘期间快照漂移')
        from tempfile import TemporaryDirectory
        with TemporaryDirectory(dir=root.parent) as folder:
            temp = Path(folder)
            old = root / 'boundary-packet.json'
            if boundary:
                packet, batches = boundary
                if len(batches) > 1:
                    for i, page in enumerate(batches):
                        write(temp / f'boundary-{i+1}.json', page)
                write(temp / old.name, packet)
                packet_files.check_inputs(temp, boundary)
                result.update(packet_sha256=packet['packet_sha256'], pages=len(batches))
            require(snapshot(repo) == record['snapshot_digest'], '发布前快照变化')
            if (not boundary and old.is_file()) or (boundary and (not old.is_file() or read_json(old) != boundary[0])):
                (reports / 'boundary.json').unlink(missing_ok=True)
                for page in reports.glob('boundary-*.json'):
                    page.unlink()
                (root / 'verification.json').unlink(missing_ok=True)
                for path in root.glob('boundary-*.json'):
                    if path == old or path.stem.removeprefix('boundary-').isdigit():
                        path.unlink()
            if boundary:
                for page in temp.glob('boundary-[0-9]*.json'):
                    page.replace(root / page.name)
                (temp / old.name).replace(old)
        superseded.remember(repo, root, record)
    emit(dict(ok=True, operation='review-packet', result=result))
