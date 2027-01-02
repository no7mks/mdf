"""release/hotfix 的收敛材料：归档提交只核对身份与版本，材料按路径范围接受。"""
import json
import posixpath
import re
from pathlib import PurePosixPath

from mdf_core.execution.modules import source_modules
from mdf_core.foundation.constants import OBJECT_FILE_RE
from mdf_core.foundation.errors import MDFError
from mdf_core.foundation.textutil import stable_semver
from mdf_core.foundation.yamlutil import frontmatter_span, parse_yaml
from mdf_core.lifecycle.incremental_plan import classify, config_paths, rule_paths
from mdf_core.workspace.gitutil import branch_details
from .attempt import delivery_at
from .evidence import current_session
from .git_evidence import blob_contents, changes
from .testing_inputs import tool_input

MANIFEST = '.mdf/manifest.yaml'
UNRELEASED = 'changes/unreleased/'
OBJECTS = ('docs/proposals/', 'docs/bugs/')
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
    """合法归档提交中按路径接受的集合；不是本交付的归档时返回 None。"""
    if not _kind(data['branch']):
        return None
    session = current_session(repo)
    if session is None:
        return _archive_paths(repo, base, tip, data)
    key = ('release_archive', base, tip, data['branch'], data['slug'], data['start_commit'])
    return (session.verified_node(key) or session.remember_node(key, (_archive_paths(repo, base, tip, data),)))[0]


def _relinked(path, old, new, target):
    """归档之外的文档只把链接目标改到本次归档位置。"""
    from mdf_core.inspection.validate_links import document_link_spans, document_link_target
    doc = PurePosixPath(path)

    def split(text):
        spans = document_link_spans(doc, text)
        starts, ends = [0, *(end for _, end, _ in spans)], [*(start for start, _, _ in spans), len(text)]
        return [text[a:b] for a, b in zip(starts, ends)], [raw for *_, raw in spans]

    (before, links), (after, relinks) = split(old), split(new)
    places = (target + '/', *(root + 'archive/' for root in OBJECTS))
    return before == after and all(
        a == b or (posixpath.normpath(posixpath.join(doc.parent, document_link_target(doc, b))) + '/').startswith(places)
        for a, b in zip(links, relinks))


def _archive_paths(repo, base, tip, data):
    from .materials import MATERIAL
    kind = _kind(data['branch'])
    try:
        source, before = delivery_at(repo, base, data)
        target, after = delivery_at(repo, tip, data)
        version = target.removeprefix('changes/')
        if source != UNRELEASED + data['slug'] or stable_semver(version) is None:
            return None
        if after != ({**before, 'version': version} if kind == 'hotfix' else before) or before.get('version', version) != version:
            return None
        items = changes(repo, {f'{tip} {base}'}).get(tip, {})
        change = f'{target}/CHANGE.md'
        if any(path not in items or items[path]['status'] != status or not _plain(items[path])
               for path, status in ((MANIFEST, 'M'), (change, 'A'))):
            return None
        old, new, raw = map(_text, _blobs(repo, items[MANIFEST]['before'], items[MANIFEST]['after'], items[change]['after']))
        manifest = parse_yaml(old)
        previous = manifest['versioning']['latest_release']
        manifest['versioning']['latest_release'] = version
        meta = _meta(raw)
        expected = dict(version=version, previous_version=previous or 'none', change_kind=kind, source_branch=data['branch'])
        if manifest != parse_yaml(new) or any(meta.get(k) != v for k, v in expected.items()):
            return None
        config, rules = source_modules(repo, base)[0], rule_paths(repo, base)
        named = {f'{target}/{name}' for name in MATERIAL} | _named(kind, target, _support(repo, base, before))
    except INVALID:
        return None

    if kind == 'release':
        named.add(f'{target}/commit-notes.json')
    found, docs = {MANIFEST}, {}
    for path, row in items.items():
        if (not {row['old'], row['new']} <= {'000000', '100644'} or path in rules or config_paths([path])
                or config.fact_owns(path) or tool_input(config, path)):
            continue
        parent, _, name = path.rpartition('/')
        if parent in (source, target):
            # 本交付目录：已知材料可增改，其余文件只随搬迁接受。
            if f'{target}/{name}' in named or f'{source}/{name}' in items and f'{target}/{name}' in items:
                found.add(path)
        elif kind == 'release' and path.startswith((UNRELEASED, target + '/')) or path.startswith(OBJECTS) and path.endswith('.md'):
            found.add(path)
        elif row['status'] == 'M' and path.endswith(('.md', '.html', '.yaml', '.yml')) and path != 'CHANGELOG.md' and classify(path) == 'material' and _plain(row):
            docs[path] = row
    blobs = dict(blob_contents(repo, [row[k] for row in docs.values() for k in ('before', 'after')]))
    for path, row in docs.items():
        try:
            if _relinked(path, _text(blobs[row['before']]), _text(blobs[row['after']]), target):
                found.add(path)
        except ValueError:
            pass
    return frozenset(found)
