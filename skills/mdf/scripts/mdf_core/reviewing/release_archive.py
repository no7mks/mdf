"""release/hotfix 的收敛材料：在固定 Git 树上重放自动归档，只认 Core 自身会写出的变化。"""
import json
import re
from pathlib import Path, PurePosixPath
from tempfile import TemporaryDirectory

from mdf_core.execution.modules import source_modules
from mdf_core.foundation.constants import CHANGELOG_CATEGORIES, OBJECT_FILE_RE
from mdf_core.foundation.errors import MDFError
from mdf_core.foundation.textutil import stable_semver
from mdf_core.foundation.yamlutil import frontmatter_span, parse_yaml
from mdf_core.lifecycle.incremental_plan import classify, config_paths, rule_paths
from mdf_core.workspace.gitutil import branch_details
from .attempt import delivery_at
from .evidence import current_session
from .git_evidence import REGULAR, blob_contents, changes
from .testing_inputs import testing_page, tool_input
from .worktree import git

MANIFEST = '.mdf/manifest.yaml'
CHANGELOG = 'CHANGELOG.md'
UNRELEASED = 'changes/unreleased/'
LINKED = {'.md', '.html', '.yaml', '.yml'}
INVALID = (MDFError, ValueError, KeyError, TypeError, AttributeError, OSError)


def _kind(branch):
    return branch.split('/', 1)[0] if branch.startswith(('release/', 'hotfix/')) else None


def _support(repo, ref, data):
    from mdf_core.lifecycle.support_line import is_support_branch
    from mdf_core.workspace.workflow_policy import target_for
    return _kind(data['branch']) == 'hotfix' and is_support_branch(target_for(repo, data['branch'], data=data, policy_ref=ref))


def _text(raw):
    # 与 Path.read_text 的换行语义一致。
    return raw.decode('utf-8').replace('\r\n', '\n').replace('\r', '\n')


def _meta(text):
    start, end, _ = frontmatter_span(text)
    return parse_yaml(text[start:end])


def _blobs(repo, *oids):
    found = dict(blob_contents(repo, oids))
    return [found[oid] for oid in oids]


def _plain(row):
    return not row.get('binary', True) and {row['old'], row['new']} <= {'000000', '100644'}


def _named(kind, folder, support):
    names = {'release-notes.json'}
    if kind == 'release':
        names.add('release-reconciliation.md')
    if not support:
        names.add('bug-close.md')
    if not folder.startswith(UNRELEASED):
        names.add(f"release-notes-{folder.split('/')[1]}.html")
    return {f'{folder}/{name}' for name in names}


def release_material(repo, ref, path, row, data, folder):
    """consolidate 流程要求在发布交付上另行提交的具名材料与确定性转换。"""
    kind = _kind(data['branch'])
    if not kind or row['status'] not in {'A', 'M'} or not _plain(row):
        return False
    if not path.startswith(('changes/', 'docs/bugs/')):
        return False
    try:
        support = _support(repo, ref, data)
        if path in _named(kind, folder, support):
            return True
        parent = folder.rsplit('/', 1)[0]
        child = re.fullmatch(re.escape(parent) + r'/([^/]+)/CHANGE\.md', path)
        if kind == 'release' and child:
            return stable_semver(child[1]) is None
        if row['status'] != 'M':
            return False
        version = branch_details(data['branch'])['version'] or data.get('version')
        if path == f'{folder}/delivery.json' and kind == 'hotfix' and version is None:
            before, after = map(json.loads, _blobs(repo, row['before'], row['after']))
            return stable_semver(after.get('version')) is not None and after == {**before, 'version': after['version']}
        parts = PurePosixPath(path).parts
        if not support and version and len(parts) == 3 and parts[:2] == ('docs', 'bugs') and OBJECT_FILE_RE.fullmatch(parts[2]):
            from mdf_core.lifecycle.closeout_objects import _set_field
            before, after = _blobs(repo, row['before'], row['after'])
            text = _text(before)
            start, end, _ = frontmatter_span(text)
            if parse_yaml(text[start:end]).get('status') != 'fixed':
                return False
            front = _set_field(_set_field(text[start:end], 'fixed_in', version), 'status', 'closed')
            return after == (text[:start] + front + text[end:]).encode('utf-8')
    except INVALID:
        return False
    return False


def archive_paths(repo, base, tip, data):
    """返回合法自动归档提交中已证明的路径；不是合法归档时返回 None。"""
    if not _kind(data['branch']):
        return None
    session = current_session(repo)
    if session is None:
        return _archive_paths(repo, base, tip, data)
    key = ('release_archive', base, tip, data['branch'], data['slug'], data['start_commit'])
    cached = session.verified_node(key)
    return (cached or session.remember_node(key, (_archive_paths(repo, base, tip, data),)))[0]


def _archive_paths(repo, base, tip, data):
    slug = data['slug']
    try:
        source, before = delivery_at(repo, base, data)
        target, after = delivery_at(repo, tip, data)
        version = target.removeprefix('changes/')
        if source != UNRELEASED + slug or stable_semver(version) is None:
            return None
        items = changes(repo, {f'{tip} {base}'}).get(tip, {})
        with TemporaryDirectory(prefix='mdf-archive-') as temp:
            return _replay(repo, Path(temp).resolve(), base, items, source, target, version, before, after)
    except INVALID:
        return None


def _tree(repo, ref):
    files, dirs = {}, set()
    for entry in filter(None, git(repo, 'ls-tree', '-rtz', ref).stdout.split('\0')):
        header, name = entry.split('\t', 1)
        mode, kind, oid = header.split()
        if kind == 'tree':
            dirs.add(name)
        else:
            files[name] = (mode, oid)
    return files, dirs


def _write(root, name, raw):
    path = root / name
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_bytes(raw)


def _link_targets(root, names, files, dirs):
    """只为链接目标补占位，供 replacement_plan 判断目标存在。"""
    from mdf_core.inspection.validate_links import document_link_spans, document_link_target, is_external_link, resolve_local_link
    for name in names:
        path = root / name
        if path.suffix.lower() not in LINKED:
            continue
        try:
            text = path.read_text(encoding='utf-8')
        except UnicodeDecodeError:
            continue
        for _, _, raw in document_link_spans(path, text):
            link = document_link_target(path, raw)
            if not link or is_external_link(link):
                continue
            absolute = resolve_local_link(path, link)
            if absolute.exists() or not absolute.is_relative_to(root):
                continue
            rel = absolute.relative_to(root).as_posix()
            if rel in dirs:
                absolute.mkdir(parents=True, exist_ok=True)
            elif rel in files:
                _write(root, rel, b'')


def _close(root, meta, version, support):
    from mdf_core.lifecycle.closeout_objects import active_objects, close_object_text
    objects = active_objects(root)
    closures = [('proposal', i, dict(resolution='released', released_in=version)) for i in meta['proposals']]
    if support:
        if meta['closed'] or meta['deferred']:
            raise ValueError('维护线不处置 Bug')
    else:
        closures += [('bug', i, dict(resolution='fixed', fixed_in=version)) for i in meta['fixed']]
        closures += [('bug', i, dict(resolution=objects[i][2].get('reject-reason'))) for i in meta['closed']]
        closures += [('bug', i, dict(resolution='deferred')) for i in meta['deferred']]
    for expected, identifier, closure in closures:
        kind, path, _ = objects[identifier]
        if kind != expected:
            raise ValueError(identifier)
        path.write_text(close_object_text(path.read_text(encoding='utf-8'), kind=kind,
                                          closure=dict(closure, id=identifier), version=version), encoding='utf-8')


def _replay(repo, root, base, items, source, target, version, before, after):
    from mdf_core.documents.archive import archive_plan
    from mdf_core.documents.moves import apply_moves_and_rewrites, moved_destination
    from mdf_core.lifecycle.closeout_commit import closeout_rewrites
    from mdf_core.lifecycle.closeout_render import update_changelog_text, update_manifest_release
    from mdf_core.lifecycle.closeout_shape import unreleased_change_slugs
    from mdf_core.lifecycle.delivery_state import read_json, write_json
    from mdf_core.lifecycle.objectives import mark, parse_items, read_text, unique, write_change

    kind = _kind(before['branch'])
    change = f'{target}/CHANGE.md'
    for path, status in ((MANIFEST, 'M'), (CHANGELOG, 'M'), (change, 'A')):
        if path not in items or items[path]['status'] != status or not _plain(items[path]):
            return None
    files, dirs = _tree(repo, base)
    if target in dirs or target in files:
        return None
    old_manifest, new_manifest, new_log, raw_change = _blobs(
        repo, items[MANIFEST]['before'], items[MANIFEST]['after'], items[CHANGELOG]['after'], items[change]['after'])
    manifest = _text(old_manifest)
    previous = parse_yaml(manifest)['versioning']['latest_release']
    if stable_semver(version) <= (stable_semver(previous) if previous is not None else (0, 0, 0)):
        return None
    if new_manifest != update_manifest_release(manifest, version).encode('utf-8'):
        return None
    if after != ({**before, 'version': version} if kind == 'hotfix' else before) or before.get('version', version) != version:
        return None
    meta = _meta(_text(raw_change))

    config = source_modules(repo, base)[0]
    rules = rule_paths(repo, base)

    def allowed(path):
        return (classify(path) != 'code' and path not in rules and (testing_page(path) or not config_paths([path]))
                and not config.fact_owns(path) and not tool_input(config, path))

    selected = {p for p, (mode, _) in files.items() if mode in REGULAR and (
        p == CHANGELOG or p.startswith((UNRELEASED, 'docs/proposals/', 'docs/bugs/'))
        or p in items and items[p]['status'] == 'M' and PurePosixPath(p).suffix.lower() in LINKED and allowed(p))}
    contents = dict(blob_contents(repo, [files[p][1] for p in selected]))
    for path in selected:
        _write(root, path, contents[files[path][1]])

    slugs = [s for s in unreleased_change_slugs(root, version) if s != before['slug']]
    expected = dict(version=version, previous_version=previous or 'none', change_kind=kind, source_branch=before['branch'],
                    included_changes=slugs, audit='passed')
    if (kind == 'hotfix' and slugs) or any(meta.get(k) != v for k, v in expected.items()):
        return None
    support = _support(repo, base, before)
    _close(root, meta, version, support)

    release_dir = root / target
    moves = {root / UNRELEASED / s: release_dir / s for s in slugs}
    moves.update({p: release_dir / p.name for p in sorted((root / source).iterdir()) if p.is_file()})
    moves.update(archive_plan(root, '.'.join(version.split('.')[:2]), exclude_bugs=support)[0])
    moved = {}
    for path in selected:
        dest = moved_destination(root / path, moves).relative_to(root).as_posix()
        if dest != path:
            moved[path] = dest
    _link_targets(root, selected, files, dirs)
    apply_moves_and_rewrites(moves, closeout_rewrites(root, moves))

    notes_path = f'{target}/commit-notes.json'
    if kind == 'release' and notes_path in items and notes_path not in moved.values():
        from mdf_core.lifecycle.release_commits import archive, validate_notes
        from mdf_core.workspace.merge_policy import ancestor
        notes = json.loads(_blobs(repo, items[notes_path]['after'])[0])
        if not ancestor(repo, notes['head'], base):
            return None
        archive(release_dir, validate_notes(repo, notes, notes['base'], notes['head']))
    if kind == 'hotfix':
        write_json(release_dir / 'delivery.json', {**read_json(release_dir / 'delivery.json'), 'version': version})
    raw_notes = meta['release_notes'] if isinstance(meta['release_notes'], dict) else {}
    log = update_changelog_text((root / CHANGELOG).read_text(encoding='utf-8'), version=version, release_date=meta['date'],
                                notes={c: raw_notes.get(c, []) for c in CHANGELOG_CATEGORIES})
    if new_log != log.encode('utf-8'):
        return None

    objectives = release_dir / 'objectives.md'
    steps = read_text(objectives)
    marked = mark(steps, unique(parse_items(steps), 'consolidate'))
    if f'{target}/objectives.md' in items and _blobs(repo, items[f'{target}/objectives.md']['after'])[0] == marked.encode('utf-8'):
        write_change(objectives, steps, marked)

    actual = dict(blob_contents(repo, [row['after'] for row in items.values() if row['new'] in REGULAR]))

    def same(path):
        return (root / path).is_file() and actual.get(items[path]['after']) == (root / path).read_bytes()

    proven = {MANIFEST, change}
    if allowed(CHANGELOG):
        proven.add(CHANGELOG)
    for old, new in moved.items():
        gone, came = items.get(old), items.get(new)
        if not gone or not came or gone['status'] != 'D' or came['status'] != 'A' or gone['old'] != came['new']:
            return None
        if allowed(old) and allowed(new) and (gone['before'] == came['after'] or _plain(gone) and _plain(came) and same(new)):
            proven.update((old, new))
    page = f'{target}/release-notes-{version}.html'
    for path, row in items.items():
        if path in proven or not _plain(row) or not allowed(path):
            continue
        if row['status'] == 'M' and path in selected and same(path):
            proven.add(path)
        elif row['status'] == 'A' and (path == page or path in (notes_path, f'{target}/release-reconciliation.md')
                                       and path not in moved.values() and same(path)):
            proven.add(path)
    return frozenset(proven)
