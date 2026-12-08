"""固定 source 的 module 范围与按路径提取的审查 diff。"""
from pathlib import PurePosixPath
from mdf_core.reviewing.worktree import git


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
