"""有界批量查询路径 history，未定案的路径回退 git log。"""
import os
import re
import subprocess
from pathlib import Path, PurePosixPath


def recent_path_commits(repo: Path) -> dict[str, str]:
    """最多读取 64 个 commit，遇 merge 即停，不推断 path-specific merge simplification。"""
    result = subprocess.run(
        ["git", "--no-replace-objects", "log", "--first-parent", "--max-count=64", "--format=%x00%H%x00%P",
         "--name-only", "-z", "--no-renames", "--ignore-submodules=none", "--diff-merges=off", "--no-ext-diff",
         "--no-textconv", "--no-show-signature", "--no-decorate", "--no-color", "--"],
        cwd=repo, stdout=subprocess.PIPE, stderr=subprocess.PIPE, check=False,
    )
    if result.returncode:
        return {}
    fields = result.stdout.split(b"\0")
    commits: dict[str, str] = {}
    position = 0
    while position + 2 < len(fields):
        marker, commit, parents = fields[position:position + 3]
        if marker or not re.fullmatch(rb"[0-9a-f]{40,64}", commit):
            return {}
        if len(parents.split()) > 1:
            break
        sha = commit.decode("ascii")
        position += 3
        first = True
        while position < len(fields) and fields[position]:
            raw = fields[position]
            if first:
                raw = raw.removeprefix(b"\n")
                first = False
            name = os.fsdecode(raw)
            if name:
                commits.setdefault(name, sha)
                for parent in PurePosixPath(name).parents:
                    commits.setdefault(parent.as_posix(), sha)
            position += 1
    return commits


def plain_history_path(path: str) -> bool:
    """Git pathspec 元字符保持原查询语义，不把 literal 文件名当作 pattern 结果。"""
    return not path.startswith(":") and not any(char in path for char in "*?[\\")


def _changed(process, commit, parent):
    # 非 hash 行由 diff-tree 原样回传；NUL 分隔路径允许文件名含换行。
    request = commit + (" " + parent if parent else "")
    marker = b"done-" + os.urandom(16).hex().encode() + b"\n"
    process.stdin.write(request.encode() + b"\n" + marker)
    process.stdin.flush()
    data = bytearray()
    while True:
        block = process.stdout.read1(65536)
        if not block:
            raise EOFError
        data.extend(block)
        if data == marker or data.endswith(b"\0" + marker):
            break
        if len(data) > 16 * 1024 * 1024:
            raise OverflowError
    names = set()
    for raw in bytes(data[:-len(marker)]).split(b"\0"):
        if raw:
            name = os.fsdecode(raw)
            names.add(name)
            names.add(".")
            while "/" in name:
                name = name.rsplit("/", 1)[0]
                names.add(name)
    return names


def _stop(process):
    if process.poll() is None:
        process.kill()
    process.wait()


def path_commits(repo, paths, *, limit=None, graph=None):
    """各路径独立跟随首个 TREESAME parent；未定案的路径留给 git log。"""
    pending = {p for p in paths if plain_history_path(p)}
    if not pending:
        return {}
    total = len(pending)
    resolved = {}
    waiting = {}

    def exhausted(count):
        nonlocal limit
        # 任一预算耗完首段时，按未决路径数一次性定两项上限，避免少数旧引用拖长扫描。
        if limit is None and count >= 128:
            limit = min(4096, max(128, total - len(resolved)))
        return limit is not None and count >= limit

    options = dict(cwd=repo, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL)
    try:
        shallow = subprocess.check_output(["git", "rev-parse", "--is-shallow-repository"], cwd=repo)
        if shallow.strip() != b"false":
            return {}
        with subprocess.Popen(["git", "--no-replace-objects", "rev-list", "--topo-order", "--parents", "HEAD"], **options) as history, \
             subprocess.Popen(["git", "--no-replace-objects", "diff-tree", "--stdin", "--root", "--no-commit-id", "-r", "-z",
                               "--name-only", "--no-renames", "--ignore-submodules=none", "--no-ext-diff",
                               "--no-textconv"], stdin=subprocess.PIPE, **options) as diff:
            try:
                requests = 0
                for step, row in enumerate(history.stdout):
                    if exhausted(step):
                        break
                    commit, *parents = row.decode("ascii").split()
                    if graph is not None:
                        graph[commit] = parents
                    active = pending if step == 0 else waiting.pop(commit, set())
                    if not active:
                        continue
                    for parent in parents or [None]:
                        if exhausted(requests):
                            return resolved
                        requests += 1
                        changed = _changed(diff, commit, parent)
                        same = active - changed
                        if same:
                            if parent:
                                waiting.setdefault(parent, set()).update(same)
                            else:
                                resolved.update(dict.fromkeys(same))
                        active &= changed
                        if not active:
                            break
                    resolved.update(dict.fromkeys(active, commit))
                    if not waiting:
                        break
            finally:
                _stop(diff)
                _stop(history)
    except (OSError, EOFError, ValueError, OverflowError, subprocess.SubprocessError):
        return {}
    return resolved


def known_ancestor(graph, older, newer):
    """只在有界 DAG 已证明可达或搜索闭合时回答。"""
    pending, seen = [newer], set()
    complete = True
    while pending:
        current = pending.pop()
        if current == older:
            return True
        if current not in graph:
            complete = False
        elif current not in seen:
            seen.add(current)
            pending.extend(graph[current])
    return False if complete else None
