"""逐路径记录可复核的版本身份，不携带文件正文。"""
import hashlib
import os
import stat
import subprocess

from mdf_core.foundation.errors import MDFError
from .capacity import tree
from .worktree import git


def properties(data):
    return dict(size=len(data), binary=b'\0' in data[:8000], lines=data.count(b'\n') + int(bool(data) and not data.endswith(b'\n')))


def blob_properties(stream, size):
    remaining = size
    first = last = b''
    lines = 0
    while remaining:
        chunk = stream.read(min(remaining, 65536))
        if not chunk:
            raise MDFError('冻结的 blob 不完整', code='invalid_review_context')
        if remaining == size:
            first = chunk[:8000]
        remaining -= len(chunk)
        lines += chunk.count(b'\n')
        last = chunk[-1:]
    if stream.read(1) != b'\n':
        raise MDFError('冻结的 blob 不完整', code='invalid_review_context')
    return dict(size=size, binary=b'\0' in first, lines=lines + int(bool(size) and last != b'\n'))


def objects(repo, trees):
    needed = {v['oid'] for entries in trees for v in entries.values() if v['type'] == 'blob'}
    info = {}
    # 限制管道请求的大小，逐 blob 消费结果，无仓库写入或全文临时副本。
    names = sorted(needed)
    for start in range(0, len(names), 48):
        batch = names[start:start + 48]
        with subprocess.Popen(['git', '--no-replace-objects', 'cat-file', '--batch'], cwd=repo,
                              stdin=subprocess.PIPE, stdout=subprocess.PIPE) as proc:
            proc.stdin.write(('\n'.join(batch) + '\n').encode())
            proc.stdin.close()
            for oid in batch:
                fields = proc.stdout.readline().split()
                if len(fields) != 3 or fields[:2] != [oid.encode(), b'blob']:
                    raise MDFError('冻结的 blob 不可读', code='invalid_review_context')
                info[oid] = blob_properties(proc.stdout, int(fields[2]))
            if proc.wait():
                raise MDFError('无法核实版本', code='invalid_review_context')
    for entries in trees:
        for entry in entries.values():
            if entry['type'] == 'blob':
                entry.update(info[entry['oid']])


def stage_zero(repo):
    result = {}
    for entry in filter(None, git(repo, 'ls-files', '--stage', '-z').stdout.split('\0')):
        meta, path = entry.split('\t', 1)
        mode, oid, stage = meta.split()
        if stage != '0':
            raise MDFError('冲突 index', code='invalid_review_diff')
        result[path] = dict(mode=mode, oid=oid, type='commit' if mode == '160000' else 'blob', size=None)
    return result


def working(repo, path, entry, algorithm):
    file = repo / path
    if any(p.is_symlink() for p in file.parents if p != repo and p.is_relative_to(repo)):
        raise MDFError('工作树路径经过符号链接', code='invalid_review_diff')
    try:
        mode = file.lstat().st_mode
    except (FileNotFoundError, NotADirectoryError):
        return None
    if stat.S_ISLNK(mode):
        raw, kind = os.fsencode(os.readlink(file)), '120000'
    elif stat.S_ISREG(mode):
        raw, kind = file.read_bytes(), '100755' if mode & 0o111 else '100644'
    elif stat.S_ISDIR(mode) and entry and entry['type'] == 'commit':
        return entry
    else:
        return None
    oid = hashlib.new(algorithm, f'blob {len(raw)}\0'.encode() + raw).hexdigest()
    return dict(type='blob', mode=kind, oid=oid, **properties(raw))


def readable(entry):
    return bool(entry and entry['mode'] in ('100644', '100755') and not entry['binary'] and entry['size'])


def comparison(layer, old, new, index):
    if old == new:
        mode = 'required_zero'
    elif not new:
        mode = 'deleted_from_left'
    elif (not old or old['oid'] != new['oid'] or readable(old) != readable(new)) and (readable(old) or readable(new)):
        mode = 'content'
    else:
        mode = 'metadata_only'
    return dict(comparison=index, layer=layer, before=old, after=new, review_mode=mode)


def freeze_versions(repo, left, head, dirty, rows):
    before, after = tree(repo, left), tree(repo, head)
    versions = {}
    index = stage_zero(repo) if dirty else {}
    objects(repo, [before, after, index])
    extra = set(filter(None, git(repo, 'ls-files', '--others', '--exclude-standard', '-z').stdout.split('\0'))) if dirty else set()
    for path in sorted(before.keys() | after.keys() | index.keys() | extra):
        old, new = before.get(path), after.get(path)
        layers = []
        if dirty:
            staged = index.get(path)
            if old != staged:
                layers.append(comparison('staged', old, staged, 1))
            if staged or path in extra:
                work = working(repo, path, staged, 'sha1' if len(head) == 40 else 'sha256')
                if work != staged:
                    layers.append(comparison('unstaged' if staged else 'untracked', staged, work, len(layers) + 1))
            if not layers:
                layers.append(comparison('staged', old, staged, 1))
        layers = layers or [comparison('clean', old, new, 1)]
        if path in rows and rows[path]['is_binary']:
            # Git -diff 等属性可将无 NUL 的文件标为 binary。不能让某层的 NUL 抹掉另一层的文本义务。
            sides = [c[key] for c in layers for key in ('before', 'after') if c[key] and c[key]['type'] == 'blob']
            if not any(side['binary'] for side in sides):
                for side in sides:
                    side['binary'] = True
                layers = [comparison(c['layer'], c['before'], c['after'], c['comparison']) for c in layers]
        versions[path] = layers
    return versions
