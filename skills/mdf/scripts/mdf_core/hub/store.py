"""短锁下原子更新全部占用。独立结果文件只有经状态引用才生效。"""
import hashlib
import json
import os
import re
import tempfile
import time
from contextlib import contextmanager, ExitStack
from pathlib import Path

from mdf_core.foundation.errors import MDFError
from mdf_core.foundation.waiting import file_lock, save_wait
from mdf_core.workspace.gitutil import primary_worktree, require_git_root


def require(condition, message, code="hub_conflict"):
    if not condition:
        raise MDFError(message, code=code)


MAX_ID_LENGTH = 96


def identifier(value):
    require(isinstance(value, str) and re.fullmatch(rf"[a-zA-Z0-9][a-zA-Z0-9_.-]{{0,{MAX_ID_LENGTH - 1}}}", value),
            "Hub ID 无效", "invalid_arguments")
    return value


def canonical(path):
    path = Path(path).absolute()
    require(path.resolve() == path, f"拒绝路径别名或 symlink：{path}", "hub_path")
    return path


def hub_root(repo):
    require_git_root(canonical(repo))
    return canonical(primary_worktree(repo) / ".mdf/tmp/hub")


def encode(data):
    return json.dumps(data, sort_keys=True, ensure_ascii=False, allow_nan=False).encode()


def digest(raw):
    return hashlib.sha256(raw).hexdigest()


def read(path):
    value = json.loads(canonical(path).read_bytes())
    require(isinstance(value, dict), f"无效 Hub 记录：{path}", "hub_corrupt")
    return value


def publish(path, raw):
    canonical(path).parent.mkdir(parents=True, exist_ok=True)
    with tempfile.NamedTemporaryFile(dir=path.parent, delete=False) as f:
        tmp = Path(f.name)
        f.write(raw)
        f.flush()
        os.fsync(f.fileno())
    try:
        try:
            os.link(tmp, path)
        except FileExistsError:
            require(canonical(path).read_bytes() == raw, f"不可变文件冲突：{path}")
    finally:
        tmp.unlink(missing_ok=True)


def task_dir(root, key):
    return canonical(root / "tasks" / identifier(key))


def receipt(root, key, attempt):
    return canonical(task_dir(root, key) / "receipts" / f"attempt-{attempt}.json")


def current(state, key, attempt=None, worker=None):
    task = state["active"].get(identifier(key))
    require(task and (attempt is None or task["attempt"] == attempt)
            and (worker is None or task["worker_id"] == worker), "任务、轮次或 Worker 不匹配")
    return task


def compatible(state, reads, writes):
    for other in (*state["active"].values(), *state["native"].values()):
        require(not (set(writes) & set(other["read_set"] + other["write_set"])
                     or set(reads) & set(other["write_set"])), "worktree 已占用", "hub_busy")


@contextmanager
def transaction(root, *, readonly=False):
    lock = canonical(root / "state.lock")
    path = canonical(root / "state.json")
    with ExitStack() as stack:
        end = time.monotonic() + 10
        while True:
            try:
                stack.enter_context(file_lock(lock, "Hub 状态锁忙", "hub_busy"))
                break
            except MDFError:
                if time.monotonic() >= end:
                    raise
                time.sleep(.01)
        if path.exists():
            record = read(path)
            state = record.get("state")
            require(isinstance(state, dict) and record.get("checksum") == digest(encode(state))
                    and all(isinstance(state.get(k), dict) for k in ("active", "native", "history", "pins")),
                    "Hub 状态损坏", "hub_corrupt")
        else:
            require(not (root / "tasks").exists(), "Hub 权威状态丢失", "hub_corrupt")
            state = {"active": {}, "native": {}, "history": {}, "pins": {}, "generation": 0}
        if readonly:
            yield state
            return
        original = encode(state)
        # release 在写完回执后崩溃时，仅完成同一 attempt 的释放。
        for key, task in list(state["active"].items()):
            final = receipt(root, key, task["attempt"])
            if final.exists():
                finish(state, task, read(final))
        yield state
        if original != encode(state) or not path.exists():
            canonical(path.with_suffix(".tmp"))
            save_wait(path, {"state": state, "checksum": digest(encode(state))})


def finish(state, task, final):
    require(all(final.get(k) == v for k, v in task.items()) and "finished" in final,
            "终态回执与占用不匹配", "hub_corrupt")
    key = task["task_id"]
    if task["write_set"]:
        # 快照期间结束的写入者已不在 active 中，派发方必须重取输入。
        state["generation"] += 1
    if task["status"] == "done_pending_accept" and task["role"] in ("qa", "dev"):
        state["pins"][task["local"]["target"]] = {
            "task_id": key, "sha": task["output_sha"], "owner": task["local"]["owner"],
            "instance": task["instance"], "identity": task["local"]["identity"], "branch": task["local"]["branch"],
            "target_identity": task["local"]["target_identity"],
        }
    if task["role"] == "converge" and task["status"] == "done_pending_accept":
        for path in task["write_set"]:
            state["pins"].pop(path, None)
    state["history"][key] = final
    del state["active"][key]
