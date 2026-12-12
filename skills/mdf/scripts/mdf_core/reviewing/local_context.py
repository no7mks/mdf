"""本地审查的可重算快照、隔离载荷与收口覆盖门。"""
import json
from pathlib import Path
from tempfile import NamedTemporaryFile

from mdf_core.foundation.errors import MDFError, emit
from mdf_core.hub.envelope import HUB_WRAPPER_BYTES, snapshot
from mdf_core.lifecycle.delivery_state import digest, read_json
from mdf_core.workspace.gitutil import git_is_clean, repo_path, require_git_root
from mdf_core.workspace.merge_policy import ancestor
from .boundaries import pages
from .capacity import MAX_BOUNDARY_BYTES, MAX_PACKET_BYTES, enforce
from .context import context
from .prepare import local, options, rule_changes
from .report import empty_boundary, receipts, references_path, require, validate_slot
from .scope import changed_paths, filter_diff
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


def shard_packet(repo, ctx, slot):
    from measure_code import measure
    plan = ctx['review_plan']
    paths = slot['paths']
    text = sorted(set(paths) - {row['path'] for row in slot['binary']})
    ref = None if plan['dirty'] else plan['head']
    measurement = measure(repo, text, ref=ref, policy_ref=ctx['policy_ref'] if ref else None, review=True)
    key = slot['slot_id']
    body = dict(dispatch_header=header(), rules=ctx['rules'], rules_sha256=ctx['rules_sha256'],
                context_sha256=ctx.get('context_sha256'), plan_sha256=plan['plan_sha256'],
                left=plan['left'], head=plan['head'], policy_ref=ctx['policy_ref'], round_number=plan['round_number'],
                snapshot_digest=ctx.get('snapshot_digest'), slot=slot, paths=paths, measurement=measurement,
                diff='' if slot['oversized_single_file'] else filter_diff(ctx['diff'], paths),
                assigned_previous_findings=plan['assigned_previous_findings'][key])
    if plan['integration']:
        body['commit_evidence'] = {k: v for k, v in plan['integration'].items() if k in ('own_commits', 'incoming_commits', 'merges', 'reasons')}
    return seal(body, MAX_PACKET_BYTES - HUB_WRAPPER_BYTES if ctx.get('snapshot_digest') else MAX_PACKET_BYTES)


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


def prepare_run(repo, root, request, context_file=None, *, saved=None, historical=False):
    stamp = saved['snapshot_digest'] if historical else snapshot(repo)
    if context_file:
        ctx = fixed_context(repo, context_file)
    else:
        extra = {}
        if root.name in ('repair', 'next') and (root.parent / 'plan.json').is_file():
            parent, prior = verify_run(repo, root.parent, historical=True)
            if request['against']:
                request = dict(request, against=sha(repo, request['against']))
            if root.name == 'repair':
                require(request['against'] == parent['head'] and request['single'] and not request['frozen'], '修复窗须从上轮 HEAD 增量复审')
            else:
                from mdf_core.workspace.clear_commits import load
                base = saved['prior_clear'] if historical else load(repo, 'code_review')
                left = request['against'] or base
                require(left and (parent['head'] == left or closing_only(repo, parent['head'], left)), '历史报告未覆盖本轮左端点')
            extra = dict(previous=prior, prior_plan=parent['plan'])
        ctx = local(repo, **request, **extra, ref=saved['head'] if historical else None,
                    prior_clear=saved['prior_clear'] if historical else None)
    ctx['snapshot_digest'] = stamp
    plan = ctx['review_plan']
    record = dict(plan=plan, request=request, prior_clear=ctx.get('clear_commit'), context_file=context_file, context_sha256=ctx.get('context_sha256'),
                  snapshot_digest=stamp, left=plan['left'], head=plan['head'], rules_sha256=plan['rules_sha256'],
                  plan_sha256=plan['plan_sha256'], dirty=plan['dirty'])
    if saved:
        require(record == saved, '审查计划或快照漂移')
    return ctx, record


def receipt(root, key, packet):
    actual = read_json(root / f'shard-{key}.json')
    require(actual == packet, '分片输入被修改')
    row = read_json(root / 'reports' / f'{key}.json')
    require(row.pop('packet_sha256', None) == packet['packet_sha256'], '回执与分片不符')
    require(not row.get('incomplete'), '分片尚未完成')
    return row


def boundary_input(repo, root, ctx):
    reviewers = []
    for slot in ctx['review_plan']['slots']:
        key = slot['slot_id']
        row = receipt(root, key, shard_packet(repo, ctx, slot))
        validate_slot(ctx, slot, row)
        reviewers.append(row)
    batches = pages(ctx, reviewers)
    # 相同 JSON 重新交卷也使旧边界签收失效。
    stamps = [(root / 'reports' / (row['slot_id'] + '.json')).stat().st_mtime_ns for row in reviewers]
    if not batches:
        return reviewers, None
    for batch in batches:
        batch['submission_sha256'] = digest(stamps)
        seal(batch, MAX_BOUNDARY_BYTES)
    packet = batches[0] if len(batches) == 1 else seal(dict(rules_sha256=ctx['rules_sha256'], pages=[b['packet_sha256'] for b in batches]))
    return reviewers, (packet, batches)


def verify_run(repo, root, *, historical=False):
    saved = read_json(root / 'plan.json')
    require(not saved['context_file'] and not saved['dirty'], '只读或 dirty 起审不可记录')
    ctx, record = prepare_run(repo, root, saved['request'], saved=saved, historical=historical)
    require(record['plan']['mode'] != 'skip', '跳过的轮次不得推进 clear')
    reviewers, boundary = boundary_input(repo, root, ctx)
    reports = root / 'reports'
    expected = {r['slot_id'] for r in reviewers}
    if boundary:
        packet, batches = boundary
        expected.add('boundary')
        require(read_json(root / 'boundary-packet.json') == packet, '边界输入失效')
        if len(batches) > 1:
            for i, page in enumerate(batches):
                require(read_json(root / f'boundary-{i+1}.json') == page, '分页输入失效')
        result = read_json(reports / 'boundary.json')
        require(result.pop('packet_sha256', None) == packet['packet_sha256'] and not result.get('incomplete'), '边界回执失效')
    else:
        result = empty_boundary(ctx)
    require({p.stem for p in reports.glob('*.json')} == expected, '回执与本轮槽位不符')
    receipts(ctx, reviewers, result)
    return record, dict(reviewers=reviewers, boundary_review=result)


def closing_paths(repo):
    from mdf_core.lifecycle.delivery_state import locate
    folder = locate(repo)[0].relative_to(repo)
    return {(folder / name).as_posix() for name in ('code-review.md', 'objectives.md')}


def closing_only(repo, left, head):
    return ancestor(repo, left, head) and changed_paths(repo, left, head) <= closing_paths(repo)


def repair_paths(plan, report, touched, moves):
    boundary = report['boundary_review']
    findings = [f for row in [*report['reviewers'], boundary] for f in row['findings']]
    related = {f['path'] for f in findings}
    related.update(new for old, new in plan['exact_moves'].items() if old in related)
    evidence = [f['evidence'] for f in findings]
    failed = {c['boundary_id']: c['evidence'] for c in boundary['checks'] if c['result'] == 'finding'}
    evidence.extend(failed.values())
    for edge in plan['boundaries']:
        if edge['boundary_id'] in failed:
            related.update(edge[k] for k in ('contract', 'source_path', 'target_path') if edge.get(k))
    # 仅从 Git 给出的仓内变化路径中匹配完整引用，不能凭目录、模块或路径后缀放行。
    related.update(p for p in touched if any(references_path(text, p) for text in evidence))
    related.update(new for old, new in moves.items() if old in related)
    return related


def coverage_gate(repo, left, head, initial_base, run_dir):
    if not run_dir:
        normal = local(repo, initial_base=initial_base)
        if normal['review_base'] != left:
            normal = local(repo, initial_base=initial_base, force=True)
        plan = normal['review_plan']
        if plan['mode'] == 'skip':
            return 'skip_review'
        if plan['mode'] == 'sharded' or plan['boundaries']:
            return 'run_dir_required'
        return None
    root = destination(repo, run_dir)
    saved = read_json(root / 'plan.json')
    record, report = verify_run(repo, root, historical=saved['head'] != head)
    request = record['request']
    require(record['left'] == left, '左端点已变化')
    require(not request['against'] and not request['single'] and request['frozen'] is None, '局部审查不得推进 clear')
    while record['head'] != head:
        left = record['head']
        require(ancestor(repo, left, head) and not rule_changes(repo, left, head, False), '修复窗历史或规则变化')
        if closing_only(repo, left, head):
            return None
        root = root / 'repair'
        tip = read_json(root / 'plan.json')['head']
        require(tip != left and ancestor(repo, left, tip) and ancestor(repo, tip, head), '修复窗端点不符')
        repair, result = verify_run(repo, root, historical=tip != head)
        require(repair['left'] == left and repair['head'] == tip, '修复窗端点不符')
        touched = changed_paths(repo, left, tip)
        related = repair_paths(record['plan'], report, touched, repair['plan']['exact_moves'])
        require(touched & related, '修复窗缺少对应 finding')
        from mdf_core.inspection.code_size import is_test_source
        allowed = related | {p for p in touched if is_test_source(Path(p))}
        require(touched <= allowed | closing_paths(repo), '修复窗存在无关改动')
        record, report = repair, result
    return None


def command_packet(args):
    repo = repo_path(args.repo)
    require_git_root(repo)
    root = destination(repo, args.output_dir, readonly=bool(args.context_file))
    reports = root / 'reports'
    require(not reports.is_symlink(), '回执目录不得为 symlink')
    result = dict(output_dir=str(root), stage=args.stage)
    if args.stage == 'shards':
        request = options(args)
        path = str(Path(args.context_file).resolve()) if args.context_file else None
        require(not path or not any(v is not None and v is not False for v in request.values()), 'context-file 不接受覆盖参数')
        ctx, record = prepare_run(repo, root, request, path)
        if not (root / 'plan.json').is_file():
            require(not any(root.glob('boundary-*.json')) and not (reports / 'boundary.json').exists(),
                    '输出目录含未归属的边界文件')
        reports.mkdir(parents=True, exist_ok=True)
        write(root / 'plan.json', record)
        files = []
        for slot in record['plan']['slots']:
            packet = shard_packet(repo, ctx, slot)
            key = slot['slot_id']
            name = f'shard-{key}.json'
            write(root / name, packet)
            files.append(name)
        result.update(files=files, plan_sha256=record['plan_sha256'], snapshot_digest=record['snapshot_digest'])
        boundary = None
    else:
        saved = read_json(root / 'plan.json')
        if args.context_file:
            require(str(Path(args.context_file).resolve()) == saved['context_file'], 'context-file 与 2A 不符')
        destination(repo, root, readonly=bool(saved['context_file']))
        ctx, record = prepare_run(repo, root, saved['request'], saved['context_file'], saved=saved)
        _, boundary = boundary_input(repo, root, ctx)
        result.update(boundary_required=bool(boundary))
    require(snapshot(repo) == record['snapshot_digest'], '落盘期间快照漂移')
    old = root / 'boundary-packet.json'
    if not boundary or not old.is_file() or read_json(old) != boundary[0]:
        (reports / 'boundary.json').unlink(missing_ok=True)
        for path in root.glob('boundary-*.json'):
            if path == old or path.stem.removeprefix('boundary-').isdigit():
                path.unlink()
    if boundary:
        packet, batches = boundary
        if len(batches) > 1:
            for i, page in enumerate(batches):
                write(root / f'boundary-{i+1}.json', page)
        write(old, packet)
        result.update(packet_sha256=packet['packet_sha256'], pages=len(batches))
    emit(dict(ok=True, operation='review-packet', result=result))
