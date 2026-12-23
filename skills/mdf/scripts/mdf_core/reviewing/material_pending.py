"""Bug 关闭、重验与 slug 定版的提交前准备和首次合流前补封。"""
import json
from pathlib import Path

from mdf_core.foundation.textutil import stable_semver
from mdf_core.lifecycle.delivery_state import digest, read_json
from mdf_core.workspace.gitutil import current_branch, ensure_clean
from mdf_core.workspace.merge_policy import ancestor
from .attempt import identity, states
from .git_evidence import changes
from .material_records import directory, immutable, index, load, original, publish, record, safe, step, store, tree
from .materials import blob_bytes, commits_between, tree_entry
from .report import require
from .worktree import git, sha


def oid(repo, raw):
    import subprocess
    return subprocess.run(['git', '--no-replace-objects', 'hash-object', '--stdin'], input=raw, cwd=repo,
                          check=True, capture_output=True).stdout.decode().strip()


def open_scene(repo, data):
    require(current_branch(repo) == data['branch'], '材料须在 owner 处理')
    require(not any(not done and (s.get('review_snapshot') or s.get('merge_input')) for _, _, s, done in states(repo, data)),
            '合回或冻结后只读，恢复历史原件')


def prepare(repo, data, kind, name, payload):
    open_scene(repo, data)
    parent = sha(repo, 'HEAD')
    body = dict(identity=identity(repo, data), parent=parent, parent_tree=tree(repo, parent), kind=kind, **payload)
    require(Path(name).name == name and name not in ('.', '..'), '材料标识非法')
    folder = directory(repo, data) / 'pending' / parent / kind / name
    path = folder / (digest(body) + '.json')
    immutable(path, body)
    return path


def finish(repo, pending, path, output, check=None):
    body = read_json(pending)
    from mdf_core.lifecycle.delivery_state import locate
    require(identity(repo, locate(repo)[1]) == body['identity'], '写入期间交付身份漂移')
    require(sha(repo, 'HEAD') == body['parent'] and oid(repo, safe(path).read_bytes()) == body['after_oid'], '准备后实际写入不符')
    result = dict(prepared_sha256=pending.stem, after_oid=body['after_oid'], output=output, object_check=check)
    immutable(pending.with_suffix('.result.json'), result)


def version_inputs(repo, data, requested):
    from mdf_core.lifecycle.hotfix_version import _tag_base
    base = _tag_base(repo, data['branch'])
    target = sha(repo, 'refs/heads/' + base)
    tags = git(repo, 'for-each-ref', '--merged=' + target, '--format=%(refname:strip=2) %(objectname)', 'refs/tags/v*').stdout
    inputs = {tag: obj for tag, obj in (line.split() for line in tags.splitlines()) if stable_semver(tag[1:]) is not None}
    version = requested
    if not requested:
        from mdf_core.foundation.errors import MDFError
        if not inputs:
            raise MDFError(f'{base} 没有有效发布 tag，请显式指定 --version', code='missing_release_tag')
        major, minor, patch = max(stable_semver(tag[1:]) for tag in inputs)
        version = f'{major}.{minor}.{patch + 1}'
    if base.startswith('support/'):
        require(version.rsplit('.', 1)[0] == base.removeprefix('support/'), 'Hotfix 版本必须属于当前维护线')
    return dict(slug=data['slug'], version=version, tag='v' + version, source='explicit' if requested else 'patch',
                base_ref=base, base_oid=target, tag_inputs=inputs)


def prepare_version(repo, root, data, selection):
    version = selection['version']
    path = (root / 'delivery.json').relative_to(repo).as_posix()
    before = tree_entry(repo, 'HEAD', path)
    require(before and before['mode'] == '100644', '定版缺少原交付账本')
    raw = (json.dumps(dict(data, version=version), ensure_ascii=False, indent=2, sort_keys=True) + '\n').encode()
    payload = dict(path=path, before_oid=before['oid'], after_oid=oid(repo, raw), mode='100644',
                   **selection)
    return prepare(repo, data, 'resolve_version', data['slug'], payload)


def prepare_bug(repo, root, data, args, identifier, path, version, expected):
    from mdf_core.lifecycle.support_line import support_hotfix
    from mdf_core.foundation.yamlutil import read_frontmatter
    from mdf_core.workspace.gitutil import branch_details
    require(not support_hotfix(repo, data['branch'], data=data), '维护线不得改写 Bug 副本')
    details = branch_details(data['branch'])
    require(details['kind'] in ('feature', 'bugfix') or (details['kind'] in ('release', 'hotfix')
            and (details['version'] or data.get('version')) == version), '关闭版本不是交付版本')
    manifests = [root / 'CHANGE.md']
    if details['kind'] == 'release':
        manifests.extend((repo / 'changes/unreleased').glob('*/CHANGE.md'))
    declared = [read_frontmatter(safe(p))[0] for p in set(manifests) if p.is_file()]
    if declared or details['kind'] in ('feature', 'bugfix'):
        require(any(identifier in item.get('fixed', []) for item in declared), 'Bug 不在本次待收入清单')
    name = path.relative_to(repo).as_posix()
    before = tree_entry(repo, 'HEAD', name)
    require(before and before['mode'] == '100644' and blob_bytes(repo, before['oid']) == path.read_bytes(), 'Bug 与提交前原件不符')
    file = safe((repo / args.delivery_record).absolute())
    require(file == root / 'bug-close.md' and file.is_file(), '须使用本次交付的 bug-close.md')
    record_path = file.relative_to(repo).as_posix()
    previous = tree_entry(repo, 'HEAD', record_path)
    prefix = blob_bytes(repo, previous['oid']) if previous else b''
    raw = file.read_bytes()
    require(raw.startswith(prefix) and identifier in raw[len(prefix):].decode(), '关闭记录须按 ID 追加并保留旧前缀')
    storage = directory(repo, data)
    evidence, reviews, commits, paths = [], [], set(), set()
    head = sha(repo, 'HEAD')
    for value in args.reproduction:
        source = safe(Path(value).absolute())
        result = read_json(source)
        require(result.get('id') == identifier and result.get('command') and result.get('exit_code') == 0
                and result.get('passed') is True and result.get('case'), '复现结果须含原命令、通过的 case、真实退出码和 Bug ID')
        require(type(result['exit_code']) is int and not result.get('timeout_seconds') and not result.get('unresolved'),
                '复现未完成或已超时')
        log = result.get('log')
        from mdf_core.execution.reports import _collect
        cases = {}
        require(not result.get('excluded') and not result.get('skipped'), '复现项仍在排除或跳过')
        if log:
            folder = safe(repo / log)
            require(folder.is_relative_to(repo / '.mdf/reports'), '复现日志须属于本次仓库')
            native = result.get('report')
            if isinstance(native, str):
                source_file = safe((repo / native).absolute())
                require(source_file.is_relative_to(folder), '报告与复现日志来源不一致')
            elif isinstance(native, dict):
                require(native.get('path') == log, '报告与复现日志目录不一致')
            for filename in ('stdout.log', 'stderr.log'):
                evidence.append(store(storage, filename, safe(folder / filename).read_bytes()))
            for xml in sorted(folder.rglob('*.xml')):
                _collect(safe(xml), cases)
                evidence.append(store(storage, 'junit', xml.read_bytes()))
            summary = safe(folder / 'summary.json')
            if summary.exists():
                summary_body = read_json(summary)
                require(not summary_body.get('fully_exempted'), '排除项不能证明复现通过')
                if not cases:
                    cases = {c['name']: c for c in summary_body['cases']}
                evidence.append(store(storage, 'summary', summary.read_bytes()))
        else:
            require(result.get('report') and isinstance(result['report'], str), '复现须关联原始日志或报告')
            file = safe((repo / result['report']).absolute())
            _collect(file, cases)
            evidence.append(store(storage, 'native', file.read_bytes()))
        if cases:
            selected = result['case']
            tests = [test['result'] for key, case in cases.items() for test in case['tests']
                     if selected in (test['name'], key + '::' + test['name'])]
            require(tests == ['passed'], '复现 test 必须唯一且实际通过')
        else:
            require(log and result['case'] in result['command'] and not result.get('report'), '点名命令未覆盖该复现 test')
        evidence.append(store(storage, 'reproduction', source.read_bytes()))
    for value in args.review:
        source = safe(Path(value).absolute())
        review = read_json(source)
        require(review.get('id') == identifier and review.get('reviewed_head') == head and review.get('decision') == 'pass'
                and not review.get('unresolved') and not review.get('incomplete') and review.get('evidence'), '修复审查缺失或未通过')
        require(review.get('fix_commits') and review.get('review_paths'), '修复范围缺失')
        reviewed = set()
        for fix in review['fix_commits']:
            require(sha(repo, fix) == fix and ancestor(repo, fix, head), '修复提交不在本次历史')
            touched = set(changes(repo, {fix})[fix])
            require(touched.intersection(review['review_paths']), '修复提交无已审路径')
            reviewed.update(touched)
            commits.add(fix)
        require(set(review['review_paths']) <= reviewed and not any(p.startswith(('docs/', 'changes/')) for p in review['review_paths']), '修复路径不符')
        paths.update(review['review_paths'])
        reviews.append(store(storage, 'review', source.read_bytes()))
    require(evidence and reviews, '须同时保全复现和审查')
    payload = dict(id=identifier, change_oids={p.relative_to(repo).as_posix(): oid(repo, p.read_bytes()) for p in manifests if p.is_file()},
                   path=name, before_oid=before['oid'], after_oid=oid(repo, expected.encode()), mode='100644',
                   fixed_in=version, record_path=record_path, record_before_oid=previous and previous['oid'], record_after_oid=oid(repo, raw),
                   reproduction_refs=evidence, review_refs=reviews, reviewed_head=head, fix_commits=sorted(commits),
                   review_paths=sorted(paths))
    payload['expected_after_oid'] = payload['after_oid']
    payload['record_ref'] = store(storage, 'bug_record', raw)
    return prepare(repo, data, 'bug_close', identifier, payload)


def finish_bug(repo, pending, path, output):
    from mdf_core.inspection.check_engine import check_payload
    result, code = check_payload(repo, 'objects', 'paths', document_paths=[path.relative_to(repo).as_posix()])
    require(not code and not any(f.get('severity') == 'error' for f in result['findings']), '关闭后对象检查未通过，保留现场')
    finish(repo, pending, path, output, result)


def seal_group(repo, data, storage, base, tip, kind, folder):
    items = changes(repo, {tip})[tip]
    values, covered, originals, records = [], {}, [], []
    for name in sorted(folder.iterdir()):
        require(safe(name).is_dir(), '准备件目录异常')
        if kind == 'bug_close':
            entry = tree_entry(repo, tip, f"changes/unreleased/{data['slug']}/bug-close.md")
            if entry and name.name.encode() not in blob_bytes(repo, entry['oid']):
                continue
        matches = []
        for path in sorted(name.glob('*.json')):
            if path.name.endswith('.result.json'):
                continue
            body = read_json(safe(path))
            require(path.stem == digest(body) and body['parent'] == base and body['parent_tree'] == tree(repo, base)
                    and body['kind'] == kind and body['identity'] == identity(repo, data), f'{base} 准备件漂移')
            actual = tree_entry(repo, tip, body['path'])
            before = tree_entry(repo, base, body['path'])
            if not actual or actual['mode'] != '100644' or actual['oid'] != body['after_oid'] or not before or before['oid'] != body['before_oid']:
                continue
            result_path = safe(path.with_suffix('.result.json'))
            require(result_path.is_file(), f'缺少原始写后结果 {result_path}',
                    details=dict(path=body['path'], missing_receipt=str(result_path), reason='missing_result'))
            result = read_json(result_path)
            require(result['prepared_sha256'] == path.stem and result['after_oid'] == actual['oid'] and result['output']['ok'] is True, '写后结果不符')
            if kind == 'resolve_version':
                require(result['output']['result'] == dict(version=body['version'], tag=body['tag']), '定版结果不符')
                old = json.loads(blob_bytes(repo, before['oid']))
                new = json.loads(blob_bytes(repo, actual['oid']))
                require(old.get('version') is None and dict(old, version=body['version']) == new, '定版夹带其他字段')
            elif body['before_oid'] == body['after_oid']:
                require(result['output'].get('result') == dict(prepared=path.stem), '重验记录不符')
            else:
                require(result['output'] == dict(ok=True, operation='bug-close', id=body['id'], status='closed',
                                                  fixed_in=body['fixed_in']), '关闭结果不符')
            matches.append((body, result))
        require(len(matches) == 1, f'{tip} {name.name} 无唯一完整准备件和成功结果')
        body, result = matches[0]
        refs = [store(storage, 'prepared', body), store(storage, 'result', result)]
        originals.extend(refs)
        if body['path'] in items:
            covered[body['path']] = kind
        if kind == 'bug_close':
            for change, expected_oid in body['change_oids'].items():
                actual = tree_entry(repo, tip, change)
                require(actual and actual['oid'] == expected_oid and actual['mode'] == '100644', f'关闭清单漂移 {change}')
            check = result['object_check']
            require(body['id'] == name.name and check and not any(f.get('severity') == 'error' for f in check['findings']), '关闭检查无效')
            records.append((original(storage, body['record_ref']), body['id']))
            originals.extend([body['record_ref'], *body['reproduction_refs'], *body['review_refs']])
            covered[body['record_path']] = kind
            values.append(dict(id=body['id'], prepared_sha256=refs[0]['sha256'], output_sha256=refs[1]['sha256'],
                               object_check_ref=refs[1], record_oid=body['record_after_oid'], after_oid=body['after_oid']))
        else:
            require(body['slug'] == name.name and body['path'] in items, '定版未提交')
            values.append(body)
    if records:
        records.sort(key=lambda pair: len(pair[0]))
        prefix = blob_bytes(repo, body['record_before_oid']) or b''
        for raw, identifier in records:
            require(raw.startswith(prefix) and identifier.encode() in raw[len(prefix):], '多 Bug 记录未按 ID 逐次追加')
            prefix = raw
        entry = tree_entry(repo, tip, body['record_path'])
        require(entry and entry['oid'] == oid(repo, prefix), '记录内容未按准备件提交')
        require(not any(p.startswith('docs/bugs/') and p not in covered for p in items), '同笔有未核验的 Bug')
    require(values and covered, '准备范围为空')
    return record(repo, data, kind, [step(repo, base, tip, covered)], originals, values)


def seal(repo, data):
    root = directory(repo, data)
    pending = safe(root / 'pending')
    ident = identity(repo, data)
    entries = index(root, ident)
    head = sha(repo, 'HEAD')
    from .history import instance_pointer
    from .rechecks import last_parent, parent_checked
    from .materials import fail
    from mdf_core.foundation.errors import MDFError
    pointer = instance_pointer(repo, data)
    left = data['start_commit']
    if pointer:
        parent = last_parent(repo, data, pointer)
        left = parent_checked(parent, pointer)
        run = Path(parent['last']) / 'next' / 'plan.json'
        if run.is_file():
            left = read_json(run)['head']
    for _, _, state, done in states(repo, data):
        if done and state.get('review_snapshot') and ancestor(repo, left, done):
            left = done
    if left == head or not ancestor(repo, left, head):
        return []
    prefix = f"changes/unreleased/{data['slug']}/"
    ledger, audit = prefix + 'delivery.json', prefix + 'bug-close.md'
    lines = git(repo, 'rev-list', '--first-parent', '--reverse', '--parents', head, '^' + left).stdout.splitlines()
    pairs = [line.split() for line in lines if len(line.split()) == 2]
    delta = changes(repo, {tip for tip, _ in pairs})
    completed = []
    for tip, base in pairs:
        rows = delta[tip]
        needed = {}
        if audit in rows and rows[audit]['new'] != '000000':
            needed['bug_close'] = audit
        if ledger in rows and rows[ledger]['status'] == 'M':
            old, new = [json.loads(blob_bytes(repo, rows[ledger][side])) for side in ('before', 'after')]
            if old.get('version') is None and new.get('version') and data['branch'].startswith('hotfix/'):
                needed['resolve_version'] = ledger
        for name, row in rows.items():
            if (data['branch'].startswith(('hotfix/', 'release/')) and Path(name).parent == Path('docs/bugs')
                    and Path(name).name.startswith('bug-') and row['status'] == 'M' and name.endswith('.md')):
                from mdf_core.lifecycle.archive_proof import front
                if front(blob_bytes(repo, row['before'])).get('status') == 'fixed' and front(blob_bytes(repo, row['after'])).get('status') == 'closed':
                    needed['bug_close'] = name
        for kind, name in needed.items():
            refs = [r for r in entries if r['head'] == tip and r['kind'] == kind]
            if refs:
                for ref in refs:
                    load(root, ident, ref)
                continue
            group = safe(pending / base / kind)
            try:
                open_scene(repo, data)
                commits_between(repo, base, head)
                require(group.is_dir(), f'缺少提交前准备件 {group}')
                completed.append(seal_group(repo, data, root, base, tip, kind, group))
            except MDFError as exc:
                details = exc.details or {}
                missing = details.get('missing_receipt', str(group))
                fail(str(exc), left=left, head=head, commit=tip, path=details.get('path', name) if details.get('missing_receipt') else name,
                     missing_receipt=missing, reason=details.get('reason', 'pending_material'),
                     next_action=f'恢复 {missing} 的原件后执行 delivery seal-materials --repo {repo}')
    if not completed:
        return []
    open_scene(repo, data)
    ensure_clean(repo)
    require(sha(repo, 'HEAD') == head, '补封期间 HEAD 漂移')
    return publish(repo, data, completed)
