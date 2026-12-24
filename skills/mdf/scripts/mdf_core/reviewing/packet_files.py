"""本地清单、分页签收、汇总与精确文件集合。"""
from mdf_core.foundation.errors import MDFError
from mdf_core.hub.envelope import HUB_WRAPPER_BYTES
from mdf_core.lifecycle.delivery_state import digest, read_json
from .capacity import MAX_BOUNDARY_BYTES, enforce, serialized
from .evidence import json_equal
from .report import empty_boundary, fail, object_copy, require, take_receipt, validate_boundary
from .schema import child

LIMIT = MAX_BOUNDARY_BYTES - HUB_WRAPPER_BYTES


def dirty_layers(repo, root, ctx, stage=None):
    """同一 blob 只存一份。重放时从真实 index 和工作区逐字节核对。"""
    from .capacity import working_blob
    from .git_evidence import blob_contents
    from .worktree import git, sha

    def save(oid, data):
        file = (stage or root) / f'layer-{oid}'
        if stage and not file.exists():
            file.write_bytes(data)
            file.chmod(0o400)
        else:
            require(not file.is_symlink() and file.is_file() and not file.stat().st_mode & 0o222
                    and file.read_bytes() == data, '审查分层文件缺失或漂移')

    plan = ctx['review_plan']
    paths = {p for slot in plan['slots'] for p in slot['paths']}
    index = {}
    for entry in filter(None, git(repo, 'ls-files', '--stage', '-z').stdout.split('\0')):
        header, path = entry.split('\t', 1)
        if path in paths:
            mode, oid, number = header.split()
            require(number == '0', '冲突 index 须先完成冲突解决')
            index[path] = dict(mode=mode, oid=oid)
    for oid, raw in blob_contents(repo, (v['oid'] for v in index.values() if v['mode'] != '160000')):
        save(oid, raw)
    others = set(git(repo, 'ls-files', '--others', '--exclude-standard', '-z').stdout.split('\0'))
    algorithm = 'sha1' if len(plan['head']) == 40 else 'sha256'
    ctx['run_dir'] = str(root)
    ctx['layers'] = {}
    for path in sorted(paths):
        staged = index.get(path)
        current = working_blob(repo, path, algorithm, save) if staged or path in others else None
        if staged and staged['mode'] == '160000' and not current and (repo / path).is_dir():
            current = dict(mode='160000', oid=sha(repo / path, 'HEAD')) if (repo / path / '.git').exists() else staged
        ctx['layers'][path] = dict(index=staged, worktree=None if path in others else current,
                                   untracked=current if path in others else None)


def indexes(ctx):
    return {**ctx['review_plan'].get('indexes', {}), **ctx.get('commit_indexes', {})}


def index_files(root, ctx, *, create=False):
    from .local_context import write
    files = set()
    for key, entries in indexes(ctx).items():
        value = dict(items=entries, sha256=key)
        enforce(value, LIMIT)
        file = root / f'index-{key}.json'
        if create:
            write(file, value)
        require(not file.is_symlink() and json_equal(read_json(file), value) and digest(entries) == key, '审查索引内容或顺序被修改')
        files.add(file)
    require(set(root.glob('index-*.json')) == files, '审查索引不符')


def compact_evidence(body, ctx):
    from .interaction import windows
    import json
    raw = json.dumps(body.pop('commit_evidence'), ensure_ascii=False)
    chunks = [raw[i:i + 12000] for i in range(0, len(raw), 12000)]
    keys = []
    for chunk in windows(chunks):
        key = digest(chunk)
        ctx.setdefault('commit_indexes', {})[key] = chunk
        keys.append(key)
    body['commit_evidence'] = dict(left=body['left'], head=body['head'], indexes=keys, sha256=digest(raw))


def page_index(ctx, batches):
    from .local_context import seal
    if len(batches) == 1:
        return batches[0]
    packet = dict(rules_sha256=ctx['rules_sha256'], plan_sha256=ctx['review_plan']['plan_sha256'],
                  total_pages=len(batches), pages=[p['packet_sha256'] for p in batches])
    limit = MAX_BOUNDARY_BYTES - ctx.get('hub_overhead', {}).get('boundary_index', HUB_WRAPPER_BYTES)
    if serialized(dict(packet, packet_sha256='0' * 64)) > limit:
        packet['pages_sha256'] = digest(packet.pop('pages'))
    return seal(packet, limit)


def _read_boundary_input(file):
    require(not file.is_symlink(), f'边界输入不得为 symlink {file.name}')
    if not file.exists():
        raise MDFError(f'无法读取记录: {file.name}，请恢复原件或重跑 --stage boundary', code='invalid_delivery')
    return read_json(file)


def check_inputs(root, boundary):
    expected = set()
    if boundary:
        packet, batches = boundary
        expected.add(root / 'boundary-packet.json')
        require(json_equal(_read_boundary_input(root / 'boundary-packet.json'), packet),
                '边界输入失效，请恢复原件或重跑 --stage boundary')
        if len(batches) > 1:
            for page in batches:
                file = root / f"boundary-{page['page_index']}.json"
                expected.add(file)
                require(json_equal(_read_boundary_input(file), page),
                        '分页输入失效，请恢复原件或重跑 --stage boundary')
    require(set(root.glob('boundary-*.json')) == expected,
            '边界输入文件集合不符，请恢复原件或重跑 --stage boundary')


def validate_page(ctx, row, page, number, *, packet_only=False, path="$"):
    validate_boundary(ctx, row, page['expected_boundary_ids'], page['assigned_previous_findings'],
                                 packet_only=packet_only, path=path)
    retained = {item['id'] for item in row.get('previous_findings', [])}
    findings_path = child(path, "findings")
    for index, finding in enumerate(row['findings']):
        if finding['id'] not in retained:
            require(finding['id'] == f"r{page['round_number']}-boundary-f{number}", '跨页 finding 序号不连续',
                    child(f"{findings_path}[{index}]", "id"))
            number += 1
    return number


def page_context(ctx, page):
    plan = dict(ctx['review_plan'])
    plan['boundaries'] = page.get('boundaries', plan.get('boundaries', []))
    plan['assigned_previous_findings'] = dict(plan.get('assigned_previous_findings', {}),
                                              boundary=page['assigned_previous_findings'])
    plan['parent_adjudications'] = dict(boundary=page['parent_adjudications'])
    return dict(ctx, review_plan=plan, rules_sha256=page.get('rules_sha256', ctx['rules_sha256']))


def aggregate_pages(ctx, pages, rows, *, packet_only=False, path="$"):
    result = empty_boundary(ctx)
    pages_path = "$.pages" if path == "$" else child(path, "pages")
    if not isinstance(rows, list):
        fail(pages_path, "必须为 array")
    require(len(rows) == len(pages), '分页回执数量不符', pages_path)
    number = 1
    for index, (page, raw) in enumerate(zip(pages, rows)):
        item_path = f"{pages_path}[{index}]"
        row = take_receipt(raw, page, item_path, page_index=page['page_index'])
        number = validate_page(page_context(ctx, page), row, page, number, packet_only=packet_only, path=item_path)
        result['executed'] = True
        result['independence_degraded'] |= row['independence_degraded']
        for key in ('checks', 'findings', 'previous_findings', 'incomplete'):
            result[key].extend(row.get(key, []))
    return result


def boundary_result(root, ctx, boundary, expected, aggregate):
    check_inputs(root, boundary)
    if not boundary:
        return empty_boundary(ctx)
    reports = root / 'reports'
    packet, pages = boundary
    expected.add('boundary')
    summary = reports / 'boundary.json'
    if len(pages) == 1:
        result = take_receipt(read_json(summary), packet)
        return result
    names = [f'boundary-{i+1}' for i in range(len(pages))]
    expected.update(names)
    rows = [read_json(reports / (key + '.json')) for key in names]
    result = aggregate_pages(ctx, pages, rows)
    sealed = dict(result, packet_sha256=packet['packet_sha256'])
    if not aggregate or summary.exists():
        require(json_equal(read_json(summary), sealed), '边界汇总不符')
    return result


def validate_pages_receipt(ctx, pages, receipt, *, packet_only=False):
    body = object_copy(receipt)
    extra = [key for key in body if key != "pages"]
    if extra:
        fail(child("$", extra[0]), "为额外字段")
    if "pages" not in body:
        fail("$.pages", "缺失")
    return aggregate_pages(ctx, pages, body["pages"], packet_only=packet_only)
