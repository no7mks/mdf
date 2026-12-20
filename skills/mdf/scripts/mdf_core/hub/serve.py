"""在目标 worktree 启动 Worker，子进程从 stdin 读取信封并自行交卷。"""
import shlex
import subprocess
import uuid
from types import SimpleNamespace

from .operations import submit
from .routing import claim
from .store import encode, require, transaction


def serve(root, args):
    argv = shlex.split(args.executor)
    require(argv, "缺少 Worker 命令")
    args.worker_id = args.worker_id or uuid.uuid4().hex
    while grant := claim(root, args):
        shared = grant["shared"]
        try:
            child = subprocess.run(argv, cwd=grant["local"]["target"], input=encode(grant))
            detail = f"子进程退出 {child.returncode}，尚未交卷"
        except OSError as exc:
            detail = str(exc)
        with transaction(root) as state:
            task = state["active"].get(shared["task_id"])
            unfinished = (task and task["attempt"] == shared["attempt"] and task["worker_id"] == args.worker_id
                          and task["status"] in ("active", "pausing"))
            paused = task and task["attempt"] == shared["attempt"] and task["status"] == "paused"
        if paused:
            unfinished = False
        if unfinished:
            report = SimpleNamespace(task=shared["task_id"], attempt=shared["attempt"], worker_id=args.worker_id,
                                     status="failed", output_sha=None)
            submit(root, report, raw=encode({"error": detail}))
        if args.once:
            break
