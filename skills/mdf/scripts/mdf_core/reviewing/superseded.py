"""同一合流基线重新派发。已观察到的证据不得退回到尚未提交。"""
from pathlib import Path

from mdf_core.lifecycle.delivery_state import digest, write_json
from .reviewer_cli import read_json
from . import packet_files
from .incremental_route import old_findings
from .report import require, validate_boundary, validate_slot


def observed(root):
    """保留各次 Core 验收看到的文件；2A 即使同正文重交也算变化。"""
    files = {}
    folder = root
    while True:
        reports = folder / 'reports'
        require(reports.is_dir() and not reports.is_symlink(), '合流回执目录丢失')
        for path in [folder / 'plan.json', *folder.glob('boundary-*.json'), *reports.glob('*.json')]:
            stamp = path.stat().st_mtime_ns if path.parent == reports else None
            files[str(path.relative_to(root))] = digest([read_json(path), stamp])
        if not (folder / 'repair').exists():
            break
        folder = folder / 'repair'
        require(not folder.is_symlink(), '修复目录不得为 symlink')
    verification = root / 'verification.json'
    if verification.exists():
        files['verification.json'] = digest(read_json(verification))
    return files


def remember(repo, folder, record, *, verified=False):
    from .attempt import check_binding
    if not record.get('review_snapshot') and not record.get('integration_repair'):
        return
    root = folder
    while root.name == 'repair':
        root = root.parent
    path, state = check_binding(repo, root, read_json(root / 'plan.json'))
    evidence = observed(root)
    require(read_json(path) == state, '记录回执期间合流尝试发生变化')
    if 'verification.json' in state['observed'] and 'verification.json' not in evidence:
        require(any(k.startswith('reports/r') and evidence.get(k) != v for k, v in state['observed'].items()),
                '已验合流记录丢失')
    if verified:
        state['checked_review'] = evidence['verification.json']
    elif 'verification.json' not in evidence:
        state.pop('checked_review', None)
    else:
        require(state.get('checked_review') == evidence['verification.json'], '验收记录并非本次 Core 复核结果')
    write_json(path, dict(state, observed=evidence, reports_stamp=(folder / 'reports').stat().st_mtime_ns))


def freeze(state):
    link = state.pop('review_binding')
    root = Path(link['run_dir'])
    files = observed(root)
    require(state.get('observed') and all(files.get(k) == v for k, v in state.pop('observed').items()), '已检查的合流记录丢失或被修改')
    require(state.pop('checked_review', None) == files.get('verification.json'), '被替换轮的验收记录不符')
    return dict(link, evidence_sha256=digest(files), reports_stamp=state.pop('reports_stamp'))


def partial_boundary(ctx, root, batch, expected):
    reports = root / 'reports'
    if not batch:
        return [], []
    packet_files.check_inputs(root, batch)
    _, pages = batch
    findings, checks = [], []
    for page in pages:
        key = 'boundary' if len(pages) == 1 else f"boundary-{page['page_index']}"
        file = reports / (key + '.json')
        if not file.exists():
            continue
        expected.add(key)
        row = read_json(file)
        if len(pages) > 1:
            require(row.pop('page_index', None) == page['page_index'], '前轮页序不符')
        require(row.pop('packet_sha256', None) == page['packet_sha256'], '前轮边界指纹不符')
        validate_boundary(ctx, row, page['expected_boundary_ids'], page['assigned_previous_findings'])
        findings.extend(row['findings'])
        checks.extend(row['checks'])
    if len(pages) > 1 and (reports / 'boundary.json').exists():
        packet_files.boundary_result(root, ctx, batch, expected, False)
    return findings, checks


def recover(repo, root, last, link):
    """重放原始父链。未获验收的本轮只能提供线索，不能关闭旧项或证明覆盖。"""
    from .local_context import boundary_input, prepare_run, validate_repair
    require(digest(observed(root)) == link['evidence_sha256'], '被替换轮次的回执或历史发生变化')
    if (root / 'verification.json').exists():
        from .history import verification_result
        from .local_context import verify_run
        checked = read_json(root / 'verification.json')
        if checked['review_head'] == read_json(last / 'plan.json')['head']:
            require(checked == verification_result(root, checked['checked_head']), '前轮验收记录不符')
            return verify_run(repo, last, historical=True)
    saved = read_json(last / 'plan.json')
    ctx, record = prepare_run(repo, last, saved['request'], saved=saved, historical=True)
    if last != root:
        validate_repair(repo, ctx['repair_parent'], ctx['previous_report'], record)
    reports = last / 'reports'
    plan = record['plan']
    expected, reviewers = set(), []
    for slot in plan['slots']:
        key = slot['slot_id']
        file = reports / (key + '.json')
        if not file.exists():
            continue
        expected.add(key)
        row = read_json(file)
        require(row.get('packet_sha256') == ctx['packets'][key]['packet_sha256'], '前轮分片指纹不符')
        validate_slot(ctx, slot, row)
        reviewers.append(row)
    has_pages = (last / 'boundary-packet.json').exists()
    batch = None
    if has_pages:
        _, batch = boundary_input(repo, last, ctx)
        require(batch, '前轮边界派发无效')
    else:
        packet_files.check_inputs(last, None)
    findings, checks = partial_boundary(ctx, last, batch, expected)
    require(expected == {p.stem for p in reports.glob('*.json')}, '前轮回执集合不符')
    if not expected or (has_pages and not any(k.startswith('boundary') for k in expected)):
        require(reports.stat().st_mtime_ns == link['reports_stamp'], '前轮回执已被移除')
    # 只传线索。保留已派的旧项以及所有新发现，边界按原图和已提交 handoff 复核。
    prior = dict(superseded=True, reviewers=reviewers, boundary_review=dict(id='boundary', executed=True, findings=findings, checks=checks))
    if ctx.get('previous_report'):
        prior['local_commits'] = ctx['previous_report'].get('local_commits', [])
        checks.extend(c for c in ctx['previous_report']['boundary_review']['checks'] if c['result'] == 'finding')
    current = old_findings(prior)
    for slot, assigned in plan['assigned_previous_findings'].items():
        missing = [{k: v for k, v in f.items() if k not in ('current_path', 'untouched_path')} for f in assigned if f['id'] not in current]
        if slot == 'boundary':
            findings.extend(missing)
        elif missing:
            reviewers.append(dict(id=slot, slot_id=slot, findings=missing, boundary_checks=[], handoff_digest=dict(boundary_hints=[], exported_changes=[])))
    return record, prior
