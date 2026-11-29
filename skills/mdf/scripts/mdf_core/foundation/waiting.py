"""有界等待的截止时间、进程锁和原子恢复记录。"""
import json
import math
import os
import subprocess
import time
from contextlib import contextmanager
from contextvars import ContextVar

from mdf_core.foundation.errors import MDFError


_deadline = ContextVar("mdf_wait_deadline", default=None)
DEFAULT_TIMEOUT = 3600


class WaitExpired(Exception):
    """本次等待已用尽预算。"""


def duration(seconds):
    if not math.isfinite(seconds) or seconds <= 0:
        raise MDFError("等待时间必须是有限正数", code="invalid_arguments")
    return seconds


def remaining():
    deadline = _deadline.get()
    if deadline is None:
        return None
    seconds = deadline - time.time()
    if seconds <= 0:
        raise WaitExpired("等待已到总截止时间")
    return seconds


@contextmanager
def until(deadline):
    token = _deadline.set(deadline)
    try:
        yield
    finally:
        _deadline.reset(token)


def run_probe(*args, **kwargs):
    seconds = remaining()
    if seconds is not None:
        kwargs["timeout"] = seconds
    try:
        return subprocess.run(*args, **kwargs)
    except subprocess.TimeoutExpired as exc:
        raise WaitExpired("外部查询已到总截止时间") from exc


@contextmanager
def file_lock(path, message, code):
    path.parent.mkdir(parents=True, exist_ok=True)
    with path.open("a+b") as handle:
        try:
            if os.name == "nt":
                import msvcrt
                if path.stat().st_size == 0:
                    handle.write(b"\0")
                    handle.flush()
                handle.seek(0)
                msvcrt.locking(handle.fileno(), msvcrt.LK_NBLCK, 1)
            else:
                import fcntl
                fcntl.flock(handle.fileno(), fcntl.LOCK_EX | fcntl.LOCK_NB)
        except OSError as exc:
            raise MDFError(message, code=code) from exc
        yield


def load_wait(path):
    if path is None or not path.exists():
        return {}
    try:
        state = json.loads(path.read_text(encoding="utf-8"))
        if not isinstance(state, dict) or not math.isfinite(state["deadline"]):
            raise ValueError
    except (ValueError, KeyError, TypeError) as exc:
        raise MDFError(f"等待恢复记录无效：{path}", code="invalid_wait_state") from exc
    return state


def save_wait(path, state):
    if path is None:
        return
    temporary = path.with_suffix(".tmp")
    temporary.write_text(json.dumps(state, ensure_ascii=False), encoding="utf-8")
    temporary.replace(path)
