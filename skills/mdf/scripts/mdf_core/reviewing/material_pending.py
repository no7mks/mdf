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
    require(sha(repo, 'HEAD') == body['parent'] and oid(repo, safe(path).read_bytes()) == body['after_oid'], '准备后实际写入不符')
    result = dict(prepared_sha256=pending.stem, after_oid=body['after_oid'], output=output, object_check=check)
    immutable(pending.with_suffix('.result.json'), result)


def version_inputs(repo, data, version, requested):
    from mdf_core.lifecycle.hotfix_version import _tag_base
    base = _tag_base(repo, data['branch'])
    target = sha(repo, 'refs/heads/' + base)
    tags = git(repo, 'tag', '--merged', target, '--list', 'v*').stdout.splitlines()
    inputs = {tag: sha(repo, 'refs/tags/' + tag) for tag in tags if stable_semver(tag[1:]) is not None}
    if not requested:
        major, minor, patch = max(stable_semver(tag[1:]) for tag in inputs)
        require(version == f'{major}.{minor}.{patch + 1}', '定版输入漂移')
    return dict(slug=data['slug'], version=version, tag='v' + version, source='explicit' if requested else 'patch',
                base_ref=base, base_oid=target, tag_inputs=inputs)


def prepare_version(repo, root, data, version, requested):
    path = (root / 'delivery.json').relative_to(repo).as_posix()
    before = tree_entry(repo, 'HEAD', path)
    require(before and before['mode'] == '100644', '定版缺少原交付账本')
    raw = (json.dumps(dict(data, version=version), ensure_ascii=False, indent=2, sort_keys=True) + '\n').encode()
    payload = dict(path=path, before_oid=before['oid'], after_oid=oid(repo, raw), mode='100644',
                   **version_inputs(repo, data, version, requested))
    return prepare(repo, data, 'resolve_version', data['slug'], payload)


def prepare_bug(repo, root, data, args, identifier, path, version, expected):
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
        if log:
            folder = safe(repo / log)
            require(folder.is_relative_to(repo / '.mdf/reports'), '复现日志须属于本次仓库')
            for filename in ('stdout.log', 'stderr.log'):
                evidence.append(store(storage, filename, safe(folder / filename).read_bytes()))
            for xml in sorted(folder.rglob('*.xml')):
                evidence.append(store(storage, 'junit', safe(xml).read_bytes()))
        else:
            require(result.get('report') and isinstance(result['report'], str), '复现须关联原始日志或报告')
            evidence.append(store(storage, 'native', safe((repo / result['report']).absolute()).read_bytes()))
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
    payload = dict(id=identifier, path=name, before_oid=before['oid'], after_oid=oid(repo, expected.encode()), mode='100644',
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
            if not result_path.is_file():
                continue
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
            check = result['object_check']
            require(body['id'] == name.name and check and not any(f.get('severity') == 'error' for f in check['findings']), '关闭检查无效')
            records.append(original(storage, body['record_ref']))
            originals.extend([body['record_ref'], *body['reproduction_refs'], *body['review_refs']])
            covered[body['record_path']] = kind
            values.append(dict(id=body['id'], prepared_sha256=refs[0]['sha256'], output_sha256=refs[1]['sha256'],
                               object_check_ref=refs[1], record_oid=body['record_after_oid'], after_oid=body['after_oid']))
        else:
            require(body['slug'] == name.name and body['path'] in items, '定版未提交')
            values.append(body)
    if records:
        records.sort(key=len)
        require(all(b.startswith(a) for a, b in zip(records, records[1:])), '多 Bug 记录未按原前缀连续追加')
        entry = tree_entry(repo, tip, body['record_path'])
        require(entry and entry['oid'] == oid(repo, records[-1]), '记录内容未按准备件提交')
        require(not any(p.startswith('docs/bugs/') and p not in covered for p in items), '同笔有未核验的 Bug')
    require(values and covered, '准备范围为空')
    return record(repo, data, kind, [step(repo, base, tip, covered)], originals, values)


def seal(repo, data):
    root = directory(repo, data)
    pending = safe(root / 'pending')
    if not pending.exists():
        return []
    ident = identity(repo, data)
    entries = index(root, ident)
    head = sha(repo, 'HEAD')
    candidates = []
    for folder in pending.iterdir():
        require(safe(folder).is_dir() and len(folder.name) == len(head) and all(c in '0123456789abcdef' for c in folder.name), '准备件 parent 非法')
        if folder.name == head or not ancestor(repo, folder.name, head):
            continue
        commits = git(repo, 'rev-list', '--reverse', '--first-parent', head, '^' + folder.name).stdout.splitlines()
        if not commits:
            continue
        tip = commits[0]
        for group in safe(folder).iterdir():
            require(group.name in ('bug_close', 'resolve_version') and safe(group).is_dir(), '准备件种类非法')
            sealed = [r for r in entries if r['head'] == tip and r['kind'] == group.name]
            if sealed:
                for ref in sealed:
                    load(root, ident, ref)
                continue
            candidates.append((len(commits), folder.name, tip, safe(group)))
    if not candidates:
        return []
    ensure_clean(repo)
    open_scene(repo, data)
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
    completed = []
    for _, base, tip, group in sorted(candidates, reverse=True):
        commits_between(repo, base, head)
        try:
            require(ancestor(repo, left, base), '已验前缀不能重新补签')
            completed.append(seal_group(repo, data, root, base, tip, group.name, group))
        except MDFError as exc:
            fail(str(exc), left=left, head=head, commit=tip, path=group.name, missing_receipt=str(group),
                 reason='pending_material', next_action=f'恢复 {group} 的原件后执行 delivery seal-materials --repo {repo}')
    open_scene(repo, data)
    ensure_clean(repo)
    require(sha(repo, 'HEAD') == head, '补封期间 HEAD 漂移')
    return publish(repo, data, completed)
