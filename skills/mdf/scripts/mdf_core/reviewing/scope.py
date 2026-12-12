"""固定 source 的 module 范围与按路径提取的审查 diff。"""
import re
from pathlib import PurePosixPath

from mdf_core.reviewing.worktree import git

_GIT_ESCAPES = {'"': b'"', '\\': b'\\', 'a': b'\a', 'b': b'\b', 'f': b'\f',
                'n': b'\n', 'r': b'\r', 't': b'\t', 'v': b'\v'}


def assigned_paths(paths, roster):
    count = roster['reviewers']
    if roster['review_strategy'] == 'partition' and count > 1:
        return [paths[index::count] for index in range(count)]
    return [list(paths) for _ in range(count)]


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


def filter_diff(diff_text, selected):
    if not diff_text or not selected:
        return ''
    selected = set(selected)
    kept = []
    for block in re.split(r'(?m)(?=^diff --git )', diff_text):
        if not block:
            continue
        path = _diff_path(block.partition('\n')[0])
        if path is None or path in selected:  # 未识别的块保留，避免静默漏审。
            kept.append(block)
    return ''.join(kept)


def review_document(path):
    suffix = PurePosixPath(path).suffix
    return (suffix in {'.md', '.html'} and ('/' not in path or path.startswith(('docs/', 'changes/')))
            or suffix == '.json' and path.startswith('changes/'))


def selected_diff(repo, base, head, selected, *, changed=None):
    if not selected:
        return ''
    paths = [':(literal)' + p for p in selected]
    if changed is not None and len(selected) * 2 > len(changed):
        # 文件与目录互换时，排除旧文件也会排除同名新目录的内容。
        excluded = changed.difference(selected)
        if not any(parent.as_posix() in changed for path in changed for parent in PurePosixPath(path).parents):
            paths = [':(exclude,literal)' + p for p in sorted(excluded)]
    return git(repo, 'diff', '--no-ext-diff', '--no-textconv', '--no-renames', base, *([head] if head else []),
               '--', *paths).stdout


def review_changes(repo, base, head, config):
    changed = git(repo, 'diff', '--no-renames', '--name-only', '-z', base, head, '--').stdout.split('\0')
    selected = [p for p in changed if p and config.owns(p)
                and not review_document(p) and not config.is_ignored(p)]
    return selected, selected_diff(repo, base, head, selected)
