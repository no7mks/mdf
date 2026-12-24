"""在原始 review 之外按固定 Git 对象证明路径来源。"""
from collections import defaultdict
from tempfile import TemporaryFile
import subprocess

from mdf_core.foundation.errors import MDFError
from mdf_core.workspace.merge_policy import ancestor
from .evidence import current_session
from .worktree import git

REGULAR = {'100644', '100755'}


def batch(repo, args, values, sep='\n'):
    data = (sep.join(sorted(values)) + sep).encode()
    proc = subprocess.run(['git', '--no-replace-objects', *args], cwd=repo, input=data, capture_output=True)
    if proc.returncode:
        raise MDFError(proc.stderr.decode(errors='replace') or '无法复核 Git 对象', code='invalid_review_context')
    return b'' if args[0] == 'check-attr' and proc.stderr else proc.stdout


def _changes_raw(repo, commits):
    raw = batch(repo, ['diff-tree', '--stdin', '-r', '--root', '--raw', '--numstat', '--no-renames', '-z',
                       '--no-abbrev', '--no-ext-diff', '--no-textconv'], commits)
    result = defaultdict(dict)
    fields = iter(raw.decode().split('\0'))
    for item in fields:
        if item.startswith(':'):
            old, new, before, after, status = item[1:].split()
            result[commit][next(fields)] = dict(old=old, new=new, before=before, after=after, status=status)
        elif '\t' in item:
            added, _, path = item.split('\t', 2)
            result[commit][path]['binary'] = added == '-'
        elif item:
            commit = item
    return result


def changes(repo, commits):
    if not commits:
        return {}
    session = current_session(repo)
    if session is not None:
        items = list(commits)
        if all(' ' in item for item in items):
            return session.diff_tree_explicit(items, lambda missing: _changes_raw(repo, missing), consumer='git_evidence.changes')
        if all(' ' not in item for item in items):
            return session.diff_tree_default(items, lambda missing: _changes_raw(repo, missing), consumer='git_evidence.changes')
    return _changes_raw(repo, commits)


def blob_contents(repo, oids, *, prefix=None):
    """按 OID 去重，一次读取本槽所需的 blob，避免所有大文件同时驻留内存。"""
    ordered = sorted(set(oids))
    if not ordered:
        return
    with TemporaryFile() as stream:
        request = ''.join(oid + '\n' for oid in ordered).encode('ascii')
        proc = subprocess.run(['git', '--no-replace-objects', 'cat-file', '--batch'], cwd=repo,
                              input=request, stdout=stream, stderr=subprocess.PIPE)
        if proc.returncode:
            raise MDFError(proc.stderr.decode(errors='replace') or '无法复核 Git 对象', code='invalid_review_context')
        stream.seek(0)
        for oid in ordered:
            fields = stream.readline(256).split()
            if len(fields) != 3 or fields[:2] != [oid.encode('ascii'), b'blob'] or not fields[2].isdigit():
                raise MDFError('审查所需 blob 缺失', code='invalid_review_context')
            size = int(fields[2])
            take = size if prefix is None else min(size, prefix)
            content = stream.read(take)
            stream.seek(size - take, 1)
            if len(content) != take or stream.read(1) != b'\n':
                raise MDFError('审查 blob 被截断', code='invalid_review_context')
            yield oid, content


def binary_objects(repo, oids):
    return {oid for oid, raw in blob_contents(repo, oids, prefix=8000) if b'\0' in raw}


def attributes(repo, ref, paths):
    raw = batch(repo, ['check-attr', '--source=' + ref, '-z', '--stdin', 'binary', 'text', 'diff'], paths, '\0')
    fields = iter(raw.decode().split('\0'))
    values = defaultdict(dict)
    for name, attr, value in zip(fields, fields, fields):
        values[name][attr] = value
    return values


def text_attributes(values):
    return (values.get('binary') in ('unspecified', 'unset') and values.get('text') in ('set', 'unspecified', 'auto')
            and values.get('diff') in ('set', 'unspecified'))


def reachable(repo, *args):
    session = current_session(repo)
    if session is not None:
        return session.reachable(args, lambda: set(git(repo, 'rev-list', *args).stdout.split()), consumer='git_evidence.reachable')
    return set(git(repo, 'rev-list', *args).stdout.split())


def topology(repo, snapshot, review):
    merge = snapshot['merge']
    if not merge:
        return False
    before, other, commit = (merge[k] for k in ('before', 'other', 'commit'))
    left, head = snapshot['base'], snapshot['head']
    return (git(repo, 'show', '-s', '--format=%P', commit).stdout.split() == [before, other]
            and any(m['kind'] == 'upstream' and m['commit'] == commit for m in review['merges'])
            and reachable(repo, '--first-parent', '--merges', head, '^' + left) == {commit}
            and left in reachable(repo, '--first-parent', before)
            and not ancestor(repo, left, other) and not ancestor(repo, other, left))


def sources(repo, snapshot, review, zeros, rows, rules, local_commits=()):
    from mdf_core.lifecycle.incremental_plan import graph
    left, head = snapshot['base'], snapshot['head']
    result = defaultdict(list)
    window = reachable(repo, '--no-merges', head, '^' + left)
    incoming = set(review['incoming_commits'])
    deltas = changes(repo, window | incoming)
    touched = defaultdict(set)
    for commit, items in deltas.items():
        for path in items:
            touched[path].add(commit)
    resolved = {p for m in review['merges'] for p in m['resolution_paths']}
    global_reasons = []
    if any(not m['resolution_known'] for m in review['merges']):
        global_reasons.append('unknown_merge')
    if any(p in rules or p.rsplit('/', 1)[-1] == '.gitattributes'
           for p in resolved | {p for p in touched if touched[p] & window}):
        global_reasons.append('rules')
    if not topology(repo, snapshot, review):
        global_reasons.append('topology_unverified')
    if global_reasons:
        return {p: global_reasons for p in zeros}
    merge = snapshot['merge']
    upstream = window & reachable(repo, merge['other'], '^' + merge['before'])
    earlier, own, _ = graph(repo, snapshot['start'], snapshot['target_ref_oids'].values(), merge['before'])
    local = {p for items in changes(repo, set(own).union(local_commits)).values() for p in items}
    local.update(p for m in earlier for p in m['resolution_paths'])
    first, last = (attributes(repo, ref, zeros) for ref in (left, head))
    blobs = defaultdict(set)
    for path in zeros:
        reasons = result[path]
        if path in resolved:
            reasons.append('resolution')
        steps = touched[path] & window
        if path in local or steps - upstream:
            reasons.append('local_touch')
        # incoming 均可达 H，排除 W 后必可达 L。
        if not touched[path]:
            reasons.append('insufficient_evidence')
        entry = rows[path]['before']
        if not entry or entry['mode'] not in REGULAR or entry['type'] != 'blob' or entry != rows[path]['after']:
            reasons.append('non_text_or_structural')
            continue
        blobs[path].add(entry['oid'])
        if first[path] != last[path] or not text_attributes(first[path]):
            reasons.append('non_text_or_structural')
        for commit in steps:
            diff = deltas[commit][path]
            if diff['status'] != 'M' or diff['old'] != entry['mode'] or diff['new'] != entry['mode'] or diff.get('binary', True):
                reasons.append('non_text_or_structural')
                break
            blobs[path].update((diff['before'], diff['after']))
    binary = binary_objects(repo, {oid for group in blobs.values() for oid in group})
    for path in zeros:
        entry = rows[path]['before']
        if entry and (entry['oid'] in binary or first[path].get('binary') == last[path].get('binary') == 'set'):
            rows[path]['is_binary'] = True
        if binary & blobs[path]:
            result[path].append('non_text_or_structural')
        if not result[path]:
            result[path].append('upstream_restore' if touched[path] & window else 'pre_left')
    return result
