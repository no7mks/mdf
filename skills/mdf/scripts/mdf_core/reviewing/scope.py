"""固定 source 的 module 范围与按路径提取的审查 diff。"""
import re
import subprocess
from collections import defaultdict

from mdf_core.foundation.errors import MDFError
from pathlib import PurePosixPath

from mdf_core.reviewing.worktree import git
from .evidence import current_session

_GIT_ESCAPES = {'"': b'"', '\\': b'\\', 'a': b'\a', 'b': b'\b', 'f': b'\f',
                'n': b'\n', 'r': b'\r', 't': b'\t', 'v': b'\v'}


def _unquote_git_path(text):
    # Git 按字节转义，须先还原八进制字节，再解码 UTF-8。
    data = bytearray()
    i = 0
    try:
        while i < len(text):
            char = text[i]
            i += 1
            if char == '"':
                return None
            if char != '\\':
                data.extend(char.encode('utf-8'))
            elif i < len(text) and text[i] in _GIT_ESCAPES:
                data.extend(_GIT_ESCAPES[text[i]])
                i += 1
            else:
                octal = text[i:i + 3]
                if not re.fullmatch('[0-3][0-7]{2}', octal):
                    return None
                data.append(int(octal, 8))
                i += 3
        return data.decode('utf-8')
    except UnicodeError:
        return None


def _diff_path(header):
    # --no-renames 两侧等长，按中点定位分隔符，文件名本身也可以包含 " b/"。
    prefix = 'diff --git '
    if not header.startswith(prefix):
        return None
    middle = (len(header) + len(prefix)) // 2
    if header[middle:middle + 1] != ' ':
        return None
    left, right = header[len(prefix):middle], header[middle + 1:]
    if left.startswith('a/') and len(left) > 2 and right == 'b/' + left[2:]:
        return left[2:]
    if left.startswith('"a/') and left.endswith('"') and len(left) > 4 and right == '"b/' + left[3:]:
        return _unquote_git_path(left[3:-1])
    return None


def blocks(diff_text):
    for block in re.split(r'(?m)(?=^diff )', diff_text):
        if block:
            path = _diff_path(block.partition('\n')[0])
            if path is None:
                raise MDFError("无法确定 patch 的精确路径", code="invalid_review_diff")
            yield path, block


def filter_diff(diff_text, selected):
    selected = set(selected)
    return ''.join(block for path, block in blocks(diff_text) if path in selected)


def review_document(path):
    suffix = PurePosixPath(path).suffix
    return (suffix in {'.md', '.html'} and ('/' not in path or path.startswith(('docs/', 'changes/')))
            or suffix == '.json' and path.startswith('changes/'))


GIT_OPTIONS = ('--no-optional-locks', '-c', 'diff.noprefix=false', '-c', 'diff.mnemonicPrefix=false',
               '-c', 'core.quotepath=true', '-c', 'diff.context=3', '-c', 'diff.algorithm=myers',
               '-c', 'diff.interHunkContext=0', '-c', 'diff.submodule=short')
DIFF = ('diff', '--no-color', '--no-ext-diff', '--no-textconv', '--no-renames', '--full-index',
        '--src-prefix=a/', '--dst-prefix=b/', '--ignore-submodules=none')


def diff(repo, *args, paths=None, untracked=False):
    cmd = ['git', '--no-replace-objects', *GIT_OPTIONS, *DIFF, *args]
    specs = [':(literal)' + p for p in sorted(paths or ())]
    if sum(len(p.encode()) + 9 for p in specs) > 32768:
        # diff 在部分 Git 上只接受 argv。用整层 diff + NUL 清单精确过滤，避免 argv 超限。
        data = ('\0'.join(specs) + '\0').encode()
        proc = subprocess.run([*cmd, '--pathspec-from-file=-', '--pathspec-file-nul'], cwd=repo, input=data, capture_output=True)
        if proc.returncode == 129:
            proc = subprocess.run([*cmd, '--'], cwd=repo, capture_output=True)
    else:
        proc = subprocess.run(cmd if untracked else [*cmd, '--', *specs], cwd=repo, capture_output=True)
    if proc.returncode != (1 if untracked else 0):
        raise MDFError(proc.stderr.decode(errors='replace') or '无法读取 diff', code='invalid_review_diff')
    return proc.stdout.decode('utf-8', errors='replace')


def selected_diff(repo, base, head, selected, *, changed=None):
    if not selected:
        return ''
    session = current_session(repo)
    if session is not None and head:
        return session.selected_diff(
            base,
            head,
            selected,
            lambda: filter_diff(diff(repo, base, head, paths=selected), selected),
            consumer='scope.selected_diff',
        )
    raw = diff(repo, base, *([head] if head else []), paths=selected)
    return filter_diff(raw, selected)


def layers(repo, left, head, dirty):
    if not dirty:
        return [(left, head)], []
    if git(repo, 'ls-files', '-u', '-z').stdout:
        raise MDFError("冲突 index 须先完成冲突解决", code="invalid_review_diff")
    names = git(repo, 'ls-files', '--others', '--exclude-standard', '-z').stdout.split('\0')
    return [('--cached', left), ()], sorted(filter(None, names))


def changed_paths(repo, left, head, dirty=False):
    session = current_session(repo)
    if session is not None and not dirty:
        return session.changed_paths(
            left,
            head,
            lambda: set(filter(None, diff(repo, '--name-only', '-z', left, head).split('\0'))),
            consumer='scope.changed_paths',
        )
    ranges, others = layers(repo, left, head, dirty)
    changed = set(others)
    for args in ranges:
        changed.update(filter(None, diff(repo, '--name-only', '-z', *args).split('\0')))
    return changed


def collect(repo, left, head, paths, dirty=False):
    """按 Git 层分别累加。无净 patch 的合流义务保留零值行。"""
    paths = set(paths)
    if not paths:
        return {}, defaultdict(str)
    session = current_session(repo)
    if session is not None and not dirty:
        return session.collect_diff(
            left,
            head,
            paths,
            lambda: _collect(repo, left, head, paths, False),
            consumer='scope.collect',
        )
    return _collect(repo, left, head, paths, dirty)


def _collect(repo, left, head, paths, dirty):
    rows = {p: dict(path=p, added=0, deleted=0, is_binary=False) for p in sorted(paths)}
    patches = defaultdict(str)
    ranges, others = layers(repo, left, head, dirty)
    for args in ranges:
        # --no-renames 使每条 numstat 只有一个路径。Git 以额外 NUL 分隔 patch。
        combined = diff(repo, '--numstat', '-z', '--patch', *args, paths=paths)
        if not combined:
            continue
        raw, separator, patch = combined.partition('\0\0')
        if not separator:
            raise MDFError("无法分隔 numstat 与 patch", code="invalid_review_diff")
        for line in filter(None, raw.split('\0')):
            added, deleted, name = line.split('\t', 2)
            if name in paths:
                row = rows[name]
                if added == '-':
                    row['is_binary'] = True
                else:
                    row['added'] += int(added)
                    row['deleted'] += int(deleted)
        for name, block in blocks(patch):
            if name in paths:
                patches[name] += block
    for name in sorted(paths.intersection(others)):
        args = ('--no-index', '--', '/dev/null', name)
        added = diff(repo, '--numstat', *args, untracked=True).split('\t', 1)[0]
        if added == '-':
            rows[name]['is_binary'] = True
        else:
            rows[name]['added'] += int(added)
        block = diff(repo, *args, untracked=True)
        if not block or any(p != name for p, _ in blocks(block)):
            raise MDFError("untracked patch 路径不符", code="invalid_review_diff")
        patches[name] += block
    return rows, patches


def dirty_selected_diff(repo, left, paths):
    _, patches = collect(repo, left, None, paths, True)
    return ''.join(patches[p] for p in sorted(set(paths)))


def review_paths(changed, config):
    return sorted(p for p in changed if config.owns(p) and not review_document(p) and not config.is_ignored(p))


def review_changes(repo, base, head, config):
    selected = review_paths(changed_paths(repo, base, head), config)
    return selected, selected_diff(repo, base, head, selected)
