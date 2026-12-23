"""收敛实际 writer 的确定性输入与输出。历史只读 Git 对象和发布时的原件。"""
import json
import re
from pathlib import Path

from mdf_core.execution.modules import source_modules
from mdf_core.foundation.yamlutil import frontmatter_span, parse_yaml, set_frontmatter_field
from mdf_core.reviewing.attempt import delivery_at
from mdf_core.reviewing.git_evidence import changes
from mdf_core.reviewing.material_records import directory, original, step, store
from mdf_core.reviewing.materials import MATERIAL, blob_bytes, blocked_material, ordinary_text, tree_entry
from mdf_core.reviewing.report import require
from mdf_core.reviewing.worktree import git
from .closeout_render import update_manifest_release
from .delivery_state import digest
from .incremental_plan import rule_paths


def content(repo, ref, path):
    item = tree_entry(repo, ref, path)
    require(item and item['mode'] == '100644', f'{ref} {path} 缺少普通文件')
    return blob_bytes(repo, item['oid'])


def front(raw):
    text = raw.decode()
    start, end, _ = frontmatter_span(text)
    return parse_yaml(text[start:end])


def fixed_bugs(repo, data, base, head, paths):
    result = []
    bugs = sorted(p for p in paths if p.startswith('docs/bugs/'))
    if not bugs:
        return result
    folder, _ = delivery_at(repo, head, data)
    change = folder + '/CHANGE.md'
    report = folder + '/verification-report.json'
    meta = front(content(repo, head, change))
    evidence = json.loads(content(repo, head, report))
    require(meta['source_branch'] == data['branch'] and evidence.get('branch') == data['branch'] and evidence.get('scope') == 'branch'
            and evidence.get('all_passed') is True and evidence.get('results') and all(r.get('passed') is True for r in evidence['results']),
            '本次 fixed 缺少通过的交付报告')
    for path in bugs:
        before = content(repo, base, path)
        after = content(repo, head, path)
        old = front(before)
        require(old.get('type') == 'bug' and old.get('status') == 'open' and old.get('id') in meta.get('fixed', [])
                and set_frontmatter_field(before.decode(), 'status', 'fixed').encode() == after, f'{path} 不是本次唯一状态变化')
        result.append(dict(id=old['id'], path=path, before_oid=paths[path]['before'], after_oid=paths[path]['after'],
                           **{'from': 'open', 'to': 'fixed'}, change_oid=tree_entry(repo, head, change)['oid'],
                           verification_path=report, verification_oid=tree_entry(repo, head, report)['oid'],
                           verification_sha256=digest(evidence)))
    return result


def safe_paths(repo, base, head, paths):
    for ref in (base, head):
        config = source_modules(repo, ref)[0]
        rules = rule_paths(repo, ref)
        for path, row in paths.items():
            require(ordinary_text(row, row['new'] != '000000'), f'{head} {path} 材料类型不符')
            if path != '.mdf/manifest.yaml':
                require(not blocked_material(repo, ref, path, config, rules), f'{head} {path} 同时承担实现、规则或验证输入')


def release_fields(repo, data, base, head, version, result, page, args, paths):
    from .support_line import support_hotfix
    from mdf_core.workspace.workflow_policy import target_for, is_github_flow
    from mdf_core.workspace.gitutil import branch_details
    source, old = delivery_at(repo, base, data)
    dest, new = delivery_at(repo, head, data)
    require(dest == 'changes/' + version and old['roster'] == new['roster'], '归档目录或 roster 不符')
    require(old.get('version') in (None, version) and new.get('version') in (None, version), '归档版本漂移')
    before = json.loads(content(repo, base, source + '/delivery.json'))
    after = json.loads(content(repo, head, dest + '/delivery.json'))
    if before != after:
        require(not before.get('version') and dict(before, version=version) == after, '归档账本有其他变化')
    inputs = getattr(args, 'material_inputs', {})
    storage = directory(repo, data)
    refs = [store(storage, 'release_inputs', inputs)]
    moves = []
    if result:
        require(result['version'] == version and source == 'changes/unreleased/' + data['slug'], '首次归档来源不符')
        manifest = '.mdf/manifest.yaml'
        prior = content(repo, base, manifest).decode()
        require(len(re.findall(r'(?m)^\s*latest_release\s*:', prior)) == 1
                and update_manifest_release(prior, version).encode() == content(repo, head, manifest), 'manifest 只允许更新 latest_release')
        for pair in result['moves']:
            prefix, target = pair['from'], pair['to']
            names = git(repo, 'ls-tree', '-r', '--name-only', '-z', base, '--', prefix).stdout.split('\0')
            for name in filter(None, names):
                moved = target + name[len(prefix):]
                require(name in paths and moved in paths and paths[name]['new'] == '000000' and paths[moved]['old'] == '000000',
                        f'{name} → {moved} 移动端不完整')
                if name.startswith('changes/'):
                    require(Path(name).name in MATERIAL | {'delivery.json', 'design.md', 'design-policy.json', 'suites.json', 'bug-close.md',
                            'test-approval.json', 'commit-notes.json', 'release-notes.json', 'release-reconciliation.md'}, f'未归属的交付输入 {name}')
                moves.append(dict(source=name, path=moved, before_oid=paths[name]['before'], after_oid=paths[moved]['after'],
                                  old_mode=paths[name]['old'], new_mode=paths[moved]['new']))
        rewrites = {r['path']: r for r in inputs['rewrites']}
        for move in moves:
            name, moved = move['source'], move['path']
            if name.startswith('changes/') and moved not in rewrites and moved not in (dest + '/CHANGE.md', dest + '/objectives.md', dest + '/delivery.json'):
                require(move['before_oid'] == move['after_oid'], f'{name} 移动夹带其他修改')
        objects = {item['path']: item for item in inputs.get('objects', [])}
        destinations = {m['source']: m['path'] for m in moves}
        for name, obj in objects.items():
            from .closeout_objects import close_object_text
            require(content(repo, base, name) == obj['before'].encode()
                    and close_object_text(obj['before'], kind=obj['kind'], closure=obj['closure'], version=version) == obj['after'],
                    f'{name} 对象处置与固定父树不符')
            target = destinations.get(name, name)
            if target not in rewrites:
                require(content(repo, head, target) == obj['after'].encode(), f'{target} 对象正文变化')
        for rewrite in inputs['rewrites']:
            name, path = rewrite['source'], rewrite['path']
            text = objects[name]['after'] if name in objects else content(repo, base, name).decode()
            require(text == rewrite['before'], f'{name} 链接原文与父树不符')
            for change in reversed(rewrite['edits']):
                a, b = change['start'], change['end']
                require(text[a:b] == change['before'], f'{name} 链接原位置不符')
                text = text[:a] + change['after'] + text[b:]
            require(text == rewrite['after'], f'{name} 夹带非链接改写')
            if path not in (dest + '/CHANGE.md', dest + '/objectives.md'):
                require(content(repo, head, path) == rewrite['after'].encode(), f'{path} 改链夹带正文')
    if support_hotfix(repo, data['branch']):
        require(not any(p.startswith('docs/bugs/') for p in paths), '维护线不能修改 Bug 副本')
    notes = None
    if page:
        from mdf_core.documents import release_notes
        path, rendered = page
        require(content(repo, head, path) == rendered.encode(), '发布页与本轮生成不符')
        template = release_notes.tool_root() / 'assets/templates/release-notes.html'
        refs.extend([store(storage, 'template', template.read_bytes()), store(storage, 'renderer', Path(release_notes.__file__).read_bytes())])
        from .closeout_render import changelog_excerpt
        excerpt = changelog_excerpt(content(repo, head, 'CHANGELOG.md').decode(), version)
        info = front(content(repo, head, dest + '/CHANGE.md'))
        notes = dict(path=path, output=tree_entry(repo, head, path), input=tree_entry(repo, head, dest + '/release-notes.json'),
                     excerpt=excerpt, excerpt_sha256=digest(excerpt), previous=info.get('previous_version'),
                     date=info.get('release_date'),
                     template=refs[-2], renderer=refs[-1], audit=True)
    fields = dict(version=version, source=source, destination=dest, parent_delivery=old, delivery=new, moves=moves,
                  workflow='github-flow' if is_github_flow(repo, base) else 'gitflow',
                  kind=branch_details(data['branch'])['kind'], slug=data['slug'], source_branch=data['branch'],
                  target=target_for(repo, data['branch'], data=data, policy_ref=base),
                  previous_version=front(content(repo, head, dest + '/CHANGE.md')).get('previous_version'),
                  version_source='archive' if before != after else 'fixed',
                  delivery_before=tree_entry(repo, base, source + '/delivery.json'), delivery_after=tree_entry(repo, head, dest + '/delivery.json'),
                  objects=[{k: item[k] for k in ('id', 'path', 'kind', 'closure')} for item in inputs.get('objects', [])],
                  inputs=refs[0], children=inputs.get('children', []), closures=inputs.get('closures', []),
                  outcomes=(result or {}).get('outcomes', {}), archived=(result or {}).get('archived', []),
                  rewrites=[dict(source=r['source'], path=r['path'], edits=r['edits'], before=tree_entry(repo, base, r['source']),
                                 after=tree_entry(repo, head, r['path'])) for r in inputs.get('rewrites', [])],
                  notes=notes, manifest=tree_entry(repo, head, '.mdf/manifest.yaml'),
                  change=tree_entry(repo, head, dest + '/CHANGE.md'), changelog=tree_entry(repo, head, 'CHANGELOG.md'))
    if before != after and before.get('version') is None and data['slug'] != version:
        from mdf_core.reviewing.material_pending import version_inputs
        fields['resolution'] = version_inputs(repo, data, version, None)
    return fields, refs


def verify_output(repo, data, base, head, proof):
    from mdf_core.reviewing.attempt import identity
    require(proof.get('identity') == identity(repo, data) and proof.get('source_branch') == data['branch']
            and proof.get('head') == head and proof.get('start_head') == base and proof.get('strict_ok') is True
            and proof.get('strict', {}).get('head') == head and not any(f['severity'] == 'error' for f in proof['strict']['findings']),
            f'{head} 收敛证明或 strict 不符')
    paths = changes(repo, {head})[head]
    require(proof.get('steps') == [step(repo, base, head, dict.fromkeys(paths, proof['kind']))]
            and proof['steps'][0]['tree'] == proof['expected_tree'], f'{head} 收敛 tree 或实际变化不符')
    safe_paths(repo, base, head, paths)
    for ref in proof['originals']:
        original(directory(repo, data), ref)
    if proof.get('release'):
        release = proof['release']
        for ref, name, fixed in ((base, 'source', 'parent_delivery'), (head, 'destination', 'delivery')):
            require(delivery_at(repo, ref, data) == (release[name], release[fixed]), '版本归档账本漂移')
    else:
        require(proof['bugs'] == fixed_bugs(repo, data, base, head, paths), 'Bug 证明与原件不符')


def release_inputs(repo, data, start, head, version, result, page, strict, prior):
    """仅给本次 writer 实际消费、可以按 Git 字节追溯的输入签名。"""
    from mdf_core.reviewing.history import instance_pointer
    from mdf_core.reviewing.rechecks import last_parent, parent_checked
    from mdf_core.reviewing.material_records import publish, record
    from mdf_core.reviewing.materials import commits_between
    from mdf_core.workspace.merge_policy import ancestor
    refs = list(prior.get('input_proofs', []))
    pointer = instance_pointer(repo, data)
    left = prior.get('head')
    if not left and pointer:
        left = parent_checked(last_parent(repo, data, pointer), pointer)
    if not left:
        left = data['start_commit']
    if left == start or not ancestor(repo, left, start):
        return refs
    notes = f'changes/{version}/release-notes.json'
    candidates = {notes} if page and tree_entry(repo, start, notes) else set()
    incoming = f"changes/unreleased/{data['slug']}/release-notes.json"
    if result and tree_entry(repo, start, incoming):
        require(content(repo, start, incoming) == content(repo, head, notes), '首轮 release-notes 输入发生变化')
        candidates.add(incoming)
    for slug in (result or {}).get('release_set', []):
        candidates.add(f'changes/unreleased/{slug}/CHANGE.md')
    if not candidates:
        return refs
    ids = git(repo, 'rev-list', '--reverse', start, '^' + left, '--', *sorted(candidates)).stdout.splitlines()
    if not ids:
        return refs
    steps = []
    for tip, base in commits_between(repo, left, start):
        if tip not in ids:
            continue
        paths = changes(repo, {tip})[tip]
        names = candidates.intersection(paths)
        for path in names:
            require(tree_entry(repo, tip, path) == tree_entry(repo, start, path) and paths[path]['new'] == '100644',
                    f'{tip} {path} 中间输入未被本轮实际消费')
        if names:
            steps.append(step(repo, base, tip, dict.fromkeys(names, 'release_input')))
    if steps:
        validation = store(directory(repo, data), 'release_validation', strict)
        payload = dict(version=version, source_branch=data['branch'], consumer_start=start, consumer_head=head,
                       child_refs=(result or {}).get('release_set', []), validation_ref=validation,
                       notes_oid=tree_entry(repo, start, notes), reviewed_inputs=sorted(candidates))
        for ref in publish(repo, data, [record(repo, data, 'release_input', steps, [validation], payload)]):
            if ref not in refs:
                refs.append(ref)
    return refs
