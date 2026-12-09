"""查看 Hub 占用、恢复已停写的原生命令，清理过期材料。"""
import re
import shutil
import time

from mdf_core.foundation.errors import MDFError
from mdf_core.foundation.waiting import file_lock
from .store import canonical, require, task_dir, transaction


def locked(path):
    """调用方持 state.lock，和监听进程、原生命令取得文件锁的步骤互斥。"""
    try:
        with file_lock(canonical(path), "进程仍在运行", "hub_busy"):
            return False
    except MDFError as exc:
        if exc.code != "hub_busy":
            raise
        return True


def status(root):
    with transaction(root) as state:
        native = {key: dict(record, running=locked(root / f"{key}.lock")) for key, record in state["native"].items()}
        return dict(active=state["active"], native=native, pins=state["pins"])


def recover_native(root, key):
    with transaction(root) as state:
        require(re.fullmatch(r"[0-9a-f]{64}", key) and key in state["native"], "没有匹配的原生占用")
        require(not locked(root / f"{key}.lock"), "原生命令仍持锁", "hub_busy")
        state["generation"] += 1
        return state["native"].pop(key)


def clean_locks(root, native, cutoff):
    workers = canonical(root / "workers")
    names = {p.stem for pattern in ("*.json", "*.lock") for p in workers.glob(pattern)}
    for name in names:
        declaration = canonical(workers / f"{name}.json")
        lock = canonical(workers / f"{name}.lock")
        if any(p.exists() and p.stat().st_mtime >= cutoff for p in (declaration, lock)):
            continue
        if lock.exists() and (locked(lock) or lock.stat().st_mtime >= cutoff):
            continue
        declaration.unlink(missing_ok=True)
        lock.unlink(missing_ok=True)
    for lock in root.glob("*.lock"):
        if re.fullmatch(r"[0-9a-f]{64}", lock.stem) and lock.stem not in native:
            if not locked(lock) and canonical(lock).stat().st_mtime < cutoff:
                lock.unlink()


def collect(root):
    removed = []
    cutoff = time.time() - 7 * 86400
    with transaction(root) as state:
        clean_locks(root, state["native"], cutoff)
        pinned = {pin["task_id"] for pin in state["pins"].values()}
        for key, task in list(state["history"].items()):
            if key not in pinned and task["finished"] < cutoff:
                removed.append(key)
                del state["history"][key]
    for key in removed:
        try:
            shutil.rmtree(task_dir(root, key))
        except FileNotFoundError:
            pass
    return removed
