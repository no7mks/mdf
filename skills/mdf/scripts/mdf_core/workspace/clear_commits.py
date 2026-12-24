"""同一 Git clone 的通过节点，各自按两端内容比较。"""
from contextlib import contextmanager
from contextvars import ContextVar
import fcntl
import json
import os
import re
from pathlib import Path
from tempfile import NamedTemporaryFile

from mdf_core.foundation.errors import MDFError
from mdf_core.workspace.gitutil import git_common_dir, git_is_clean
from mdf_core.reviewing.worktree import git, sha

KEYS = ("verify_smoke", "verify_release", "code_review", "fact_audit")
_COMMIT_HOOKS = ContextVar("clear_commit_hooks", default=None)


class ClearLockWaited(MDFError):
    """等待 clear 锁使 Record 的 Git 取证失效，须在释放锁后重选输入。"""

    def __init__(self, expected_clear):
        super().__init__("等待 clear 锁后须重新核验审查输入，请重试", code="finish_busy")
        self.expected_clear = expected_clear


@contextmanager
def commit_hooks(*, before_write=None, after_write=None, journal_op_id=None):
    token = _COMMIT_HOOKS.set((before_write, after_write, journal_op_id))
    try:
        yield
    finally:
        _COMMIT_HOOKS.reset(token)


def state_file(repo):
    return git_common_dir(repo) / "mdf" / "clear-commits.json"


def _read(path):
    try:
        state = json.loads(path.read_text(encoding="utf-8"))
    except (FileNotFoundError, ValueError):
        return {}
    return state if isinstance(state, dict) else {}


def _load_unlocked(repo, key):
    value = _read(state_file(repo)).get(key)
    if not isinstance(value, str) or not re.fullmatch(r"[0-9a-f]{40}|[0-9a-f]{64}", value):
        return None
    found = git(repo, "rev-parse", "--verify", "--quiet", f"{value}^{{commit}}", check=False)
    return value if not found.returncode and found.stdout.strip() == value else None


def load(repo, key):
    if key == "code_review":
        from mdf_core.reviewing.record_publish import read_consistent, recovery_clear_override
        overridden, value = recovery_clear_override(repo)
        if overridden:
            return value
        return read_consistent(repo, lambda: _load_unlocked(repo, key))
    return _load_unlocked(repo, key)


def changed_paths(repo, left, right=None, *, dirty=False):
    args = ("--no-renames", "--name-only", "--ignore-submodules=none", "-z")
    if not dirty:
        return set(git(repo, "diff", *args, left, right or "HEAD", "--").stdout.split("\0")) - {""}
    staged = git(repo, "diff", "--cached", *args, left, "--").stdout
    unstaged = git(repo, "diff", *args, "--").stdout
    untracked = git(repo, "ls-files", "--others", "--exclude-standard", "-z").stdout
    return set((staged + unstaged + untracked).split("\0")) - {""}


def snapshot(repo, key, base):
    data = _read(state_file(repo).with_name(f"{key}.json"))
    return data.get("items") if data.get("commit") == base else None


def record(repo, key, head, *, expected, items=None):
    return _update(repo, key, head, head, expected, items)


def invalidate(repo, key, head, *, expected):
    return _update(repo, key, head, None, expected)


def _update(repo, key, head, value, expected, items=None):
    """只更新同一个 clean HEAD 的记录，保留并行写入的同类结果。"""
    hooks = _COMMIT_HOOKS.get()
    owner_op_id = hooks[2] if hooks and key == "code_review" else None
    path = state_file(repo)
    path.parent.mkdir(parents=True, exist_ok=True)
    for _ in range(4):
        if key == "code_review" and owner_op_id is None:
            from mdf_core.reviewing.record_publish import reconcile_pending
            reconcile_pending(repo)
        if not git_is_clean(repo):
            return False
        retry_reconcile = False
        lock = os.open(path.parent, os.O_RDONLY)
        try:
            waited = False
            if owner_op_id is None:
                fcntl.flock(lock, fcntl.LOCK_EX)
            else:
                try:
                    fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
                except BlockingIOError:
                    fcntl.flock(lock, fcntl.LOCK_EX)
                    waited = True
            if key == "code_review":
                from mdf_core.reviewing.record_publish import verify_clear_lock_journal
                status = verify_clear_lock_journal(repo, owner_op_id)
                if status == "reconcile":
                    retry_reconcile = True
                elif status != "ok":
                    return False
            if not retry_reconcile:
                if sha(repo, "HEAD") != head or not git_is_clean(repo) or _load_unlocked(repo, key) != expected:
                    return False
                if waited:
                    raise ClearLockWaited(expected)
                state = _read(path)
                state = {name: state[name] for name in KEYS if name in state}
                if value is None:
                    state.pop(key, None)
                else:
                    state[key] = value
                if items is not None:
                    _write(path.with_name(f"{key}.json"), {"commit": head, "items": items})
                if hooks and hooks[0] is not None:
                    hooks[0]()
                _write(path, state)
                if hooks and hooks[1] is not None:
                    hooks[1]()
                return True
        finally:
            os.close(lock)
        if retry_reconcile:
            continue
    return False


def _write(path, state):
    with NamedTemporaryFile(mode="w", encoding="utf-8", dir=path.parent, delete=False) as temp:
        temporary = Path(temp.name)
        try:
            temp.write(json.dumps(state, indent=2) + "\n")
            temp.close()
            temporary.replace(path)
        finally:
            temporary.unlink(missing_ok=True)
