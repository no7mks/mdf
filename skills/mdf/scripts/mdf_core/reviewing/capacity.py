"""按 Git 对象与分层 patch 度量审查体积。传输预算另计。"""
import hashlib
import json
import os
import re
import stat

from mdf_core.foundation.errors import MDFError
from mdf_core.reviewing.scope import collect
from mdf_core.reviewing.worktree import git, sha
from .evidence import current_session

MAX_SHARD_DIFF_LINES = 1000
MAX_SHARD_FILES = 25
MAX_SHARD_DIFF_BYTES = 65536
MAX_BOUNDARY_BYTES = 128 * 1024
MAX_PACKET_BYTES = 256 * 1024
MAX_OWNER_BYTES = 128 * 1024


def serialized(value):
    return len(json.dumps(value, ensure_ascii=False).encode())


def enforce(value, limit=MAX_PACKET_BYTES):
    size = serialized(value)
    if size > limit:
        raise MDFError(f"审查载荷超限，需要 {size} B，可用 {limit} B", code="review_capacity")


def metrics(rows):
    lines = files = size = 0
    for row in rows:
        lines += row['added'] + row['deleted']
        files += not row['is_binary']
        size += row['diff_bytes']
    over = lines > MAX_SHARD_DIFF_LINES or files > MAX_SHARD_FILES or size > MAX_SHARD_DIFF_BYTES
    return dict(diff_lines=lines, text_files=files, diff_bytes=size, over_capacity=over)


def hunks(patch):
    parts = re.split(r'(?m)(?=^@@ -)', patch)
    result = []
    offset = 0
    for part in parts:
        size = len(part.encode())
        if part.startswith('@@ '):
            header = re.match(r'@@ -[0-9,]+ \+[0-9,]+ @@', part)
            result.append(dict(range=header[0], offset=offset, diff_bytes=size,
                               long_lines=[dict(line=i, bytes=n, window_bytes=8192)
                                           for i, line in enumerate(part.split('\n'), 1)
                                           if (n := len(line.encode())) > 8192]))
        offset += size
    return result


def tree(repo, ref):
    session = current_session(repo)
    if session is not None:
        return session.tree_rlz(ref, lambda: _tree(repo, ref), consumer='capacity.tree')
    return _tree(repo, ref)


def _tree(repo, ref):
    result = {}
    for entry in git(repo, 'ls-tree', '-rlz', ref).stdout.split('\0'):
        if entry:
            header, name = entry.split('\t', 1)
            mode, kind, oid, size = header.split()
            result[name] = dict(mode=mode, type=kind, oid=oid, size=int(size) if size != '-' else None)
    return result


def working_blob(repo, path, algorithm, save=None):
    file = repo / path
    if any(parent.is_symlink() for parent in file.parents if parent != repo and parent.is_relative_to(repo)):
        raise MDFError("工作区文件的父目录为符号链接", code="invalid_review_diff")
    try:
        mode = file.lstat().st_mode
    except (FileNotFoundError, NotADirectoryError):
        return None
    if stat.S_ISLNK(mode):
        data, kind = os.fsencode(os.readlink(file)), '120000'
    elif stat.S_ISREG(mode):
        data, kind = file.read_bytes(), '100755' if mode & 0o111 else '100644'
    else:
        return None
    oid = hashlib.new(algorithm, f'blob {len(data)}\0'.encode() + data).hexdigest()
    if save:
        save(oid, data)
    return dict(mode=kind, type='blob', oid=oid, size=len(data))


def measure_changes(repo, left, head, paths, dirty=False):
    if dirty:
        head = sha(repo, head)
    rows, patches = collect(repo, left, head, paths, dirty)
    before, after = tree(repo, left), tree(repo, head)
    for path, row in rows.items():
        patch = patches[path]
        new = after.get(path)
        if dirty and (not new or new['type'] != 'commit'):
            new = working_blob(repo, path, 'sha1' if len(head) == 40 else 'sha256')
        row.update(diff_bytes=len(patch.encode()), diff_sha256=hashlib.sha256(patch.encode()).hexdigest(),
                   before=before.get(path), after=new)
    return rows, patches, sorted(set(before) | set(after) | set(paths))


def exact_moves(rows):
    deleted, added = {}, {}
    for path, row in sorted(rows.items()):
        old, new = row['before'], row['after']
        if old and not new and old['type'] == 'blob':
            deleted.setdefault(old['oid'], []).append(path)
        if new and not old and new['type'] == 'blob':
            added.setdefault(new['oid'], []).append(path)
    return {old: new for oid, names in deleted.items() for old, new in zip(names, added.get(oid, []))}
