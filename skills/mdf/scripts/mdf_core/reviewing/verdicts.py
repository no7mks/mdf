"""本地交付层的裁定日志。回执是输入，追加的裁定是输出，二者分开绑定。"""
from pathlib import Path

from mdf_core.lifecycle.delivery_state import digest, read_json
from .adjudication import closures, outcome
from .evidence import current_session, json_equal
from .incremental_route import old_findings
from .report import require

NAME = 'adjudications.json'


def revisions(root):
    path = root / NAME
    require(not path.is_symlink(), f'{path} 不能是 symlink')
    if not path.exists():
        return []
    value = read_json(path)
    rows = value.get('revisions')
    require(set(value) == {'revisions'} and isinstance(rows, list) and rows, f'{path} revisions 无效')
    return rows


def inputs(root, *, pending_summary=None):
    # 与 boundary_input 同样绑定 2A 交卷时间。保留原始逐页回执，纠正不能使旧裁定失去依据。
    rows = [[p.name, read_json(p), p.stat().st_mtime_ns if p.name.startswith('r') else None]
            for p in sorted((root / 'reports').glob('*.json'))]
    if pending_summary is not None:
        summary_path, sealed_body = pending_summary
        if not any(row[0] == summary_path.name for row in rows):
            rows.append([summary_path.name, sealed_body, None])
            rows.sort(key=lambda item: item[0])
    return rows


def original(ctx, files):
    from .boundaries import pages
    from .packet_files import aggregate_pages, page_index
    from .report import empty_boundary, receipts, take_receipt

    require(isinstance(files, list) and all(isinstance(row, list) and len(row) == 3 and isinstance(row[0], str)
                                            for row in files), '历史裁定回执格式不符')
    raw = {name: (body, stamp) for name, body, stamp in files}
    require(len(raw) == len(files), '历史裁定回执重复')

    def take(name):
        filename = name + '.json'
        require(filename in raw, f'历史裁定缺少 {filename}')
        return raw.pop(filename)

    reviewers, stamps = [], []
    for slot in ctx['review_plan']['slots']:
        key = slot['slot_id']
        body, stamp = take(key)
        reviewers.append(take_receipt(body, ctx['packets'][key]))
        stamps.append(stamp)
    batches = pages(ctx, reviewers, digest(stamps))
    boundary = empty_boundary(ctx)
    if batches:
        summary, _ = take('boundary')
        boundary = take_receipt(summary, page_index(ctx, batches))
        if len(batches) > 1:
            rows = [take(f"boundary-{page['page_index']}")[0] for page in batches]
            require(aggregate_pages(ctx, batches, rows) == boundary, '历史裁定汇总不符')
    require(not raw, f'历史裁定回执多出 {sorted(raw)}')
    receipts(ctx, reviewers, boundary)
    return dict(reviewers=reviewers, boundary_review=boundary)


def evaluate(record, report, request, previous):
    require(isinstance(request, dict) and set(request) == {'plan_sha256', 'previous_sha256', 'basis', 'adjudications', 'closures'}
            and request['plan_sha256'] == record['plan_sha256'], '裁定请求字段或计划摘要不符')
    require(request['previous_sha256'] == (previous['sha256'] if previous else None), '前一裁定摘要已变化')
    basis = request['basis']
    require(isinstance(basis, str) and basis.strip(), '裁定须有依据')
    require(isinstance(request['adjudications'], list) and isinstance(request['closures'], list), '裁定及关闭须为数组')
    if previous:
        prior = previous['request']
        require(basis.strip() != prior['basis'].strip(), '订正需要新增依据与裁定证据')

        def proof(body):
            return {item['id']: [item.get(k) for k in ('reason', 'evidence', 'impact_basis', 'reproduction_result')]
                    for kind in ('closures', 'adjudications') for item in body[kind] if isinstance(item, dict) and isinstance(item.get('id'), str)}

        before, after = proof(prior), proof(request)
        require(before != after, '变更去向须补充事实依据')
        decisions = {d['id']: d for d in prior['adjudications']}
        for item in request['adjudications']:
            if isinstance(item, dict) and isinstance(item.get('id'), str) and item['id'] in decisions:
                key = item['id']
                require(item == decisions[key] or before[key] != after[key], f'{key} 改判缺少本项新增依据')
    report.update(adjudications=request['adjudications'], closures=request['closures'])
    report['decision'] = outcome(record['plan'], report, local=True)


def replay(root, ctx, record, report, *, writing=False, pending_summary=None):
    session = current_session()
    rows = revisions(root)
    path = root / NAME
    if session is not None:
        if path.exists():
            session.record_file(path, consumer='adjudications')
        else:
            session.record_absence('no_adjudications', str(path), consumer='adjudications')
    if not rows:
        if not writing and record['delivery'] and (old_findings(report) or closures(record['plan'], report)):
            require(False, f'缺少 {root / NAME}，请先在本层 --stage adjudicate')
        report.update(adjudications=[], closures=[], decision='pass')
        return
    files = inputs(root, pending_summary=pending_summary)
    previous = None
    for i, row in enumerate(rows):
        where = f'{root / NAME} revisions[{i}]'
        require(isinstance(row, dict) and {'request', 'receipts'} <= row.keys(), f'{where} 字段缺失')
        saved = row['receipts']
        current = json_equal(saved, files)
        require(writing or i < len(rows) - 1 or current, f'{where} 输入摘要漂移，核实纠正依据')
        source = report if current else original(ctx, saved)
        evaluate(record, source, row['request'], previous)
        require(json_equal(row, revision(record, saved, row['request'], source['decision'])), f'{where} 输入或裁定摘要漂移')
        previous = row
    report['adjudications_sha256'] = previous['sha256']


def revision(record, files, request, decision):
    body = dict(inputs_sha256=digest([record, files]), receipts=files, request=request, decision=decision)
    return dict(**body, sha256=digest(body))


def require_pass(report):
    require(report['decision'] == 'pass', f"末层裁定 {report['decision']}，复开、必修或待核项尚未解决")


def writable(repo, root):
    from . import attempt, history
    from .prepare import delivery_of
    from .rechecks import protect_write
    protect_write(root)
    owner = root
    while owner.name == 'repair':
        owner = owner.parent
    require(not (root / 'repair/plan.json').exists() and not (root / 'next/plan.json').exists(), f'{root} 已有后继')
    data = delivery_of(repo)
    pointer = history.instance_pointer(repo, data) if data else None
    require((pointer or {}).get('root') != str(owner), f'{owner} 已验收')
    base = read_json(owner / 'plan.json')
    if base['review_snapshot']:
        _, state = attempt.check_binding(repo, owner, base)
        require(history.unverified_layer(owner, root, state), '合流层已验收')
    require(not any(p.name.startswith('abandoned-') and (p.parent / '.review-switch.json').exists() for p in [root, *root.parents]),
            '已保全层不可写')


def append(repo, root, path):
    from .local_context import verify_run, write
    from .superseded import remember
    from mdf_core.hub.envelope import snapshot
    path = Path(path).resolve()
    require(not path.is_relative_to(repo) and not path.is_relative_to(root), '裁定输入须在 checkout 和本层之外')
    request = read_json(path)
    saved = read_json(root / 'plan.json')
    require(saved['delivery'] and not saved['dirty'] and not saved['context_file']
            and (not saved['request']['against'] or root.name in ('repair', 'next') or saved['review_snapshot']),
            '仅限 clean 有账本交付层')
    rows = revisions(root)
    match = next((row for row in rows if isinstance(row, dict) and digest(row.get('request')) == digest(request)), None)
    if not match:
        writable(repo, root)
    record, report = verify_run(repo, root, historical=bool(match), aggregate=not match, writing=not match)
    if match:
        return dict(sha256=match['sha256'], decision=match['decision'])
    evaluate(record, report, request, rows[-1] if rows else None)
    row = revision(record, inputs(root), request, report['decision'])
    require(snapshot(repo) == record['snapshot_digest'] and revisions(root) == rows and inputs(root) == row['receipts'], '裁定期间输入漂移')
    write(root / NAME, dict(revisions=[*rows, row]))
    remember(repo, root, record)
    return dict(sha256=row['sha256'], decision=report['decision'])
