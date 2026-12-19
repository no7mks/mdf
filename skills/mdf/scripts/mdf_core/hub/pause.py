"""停写确认、审批冻结与恢复前现场复核。"""
from pathlib import Path

from mdf_core.lifecycle.delivery_state import git, locate
from mdf_core.workspace.gitutil import worktree_map
from . import deadline
from .approval import interrupt_pending, load_record, mark_approval
from .deadline import expire, timed_out
from .envelope import binding, check_role, head, identity, snapshot
from .join import revalidate
from .store import current, require, transaction


def tree_view(path, branch, stamp, common):
    path = Path(path)
    return dict(path=str(path), branch=branch, git_common_dir=common, identity=stamp,
                head=head(path), snapshot=snapshot(path))


def capture_stop(task):
    owner, target = binding(task)
    common = task["local"]["git_common_dir"]
    snap = {"owner": tree_view(owner, task["local"]["owner_branch"], task["local"]["identity"], common)}
    if target != owner:
        snap["target"] = tree_view(target, task["local"]["branch"], task["local"]["target_identity"], common)
    if task["role"] in ("qa", "dev"):
        require(head(owner) == task["input_sha"], "owner tip 已变化")
        check_role(task)
    if task["role"] == "converge":
        root, _ = locate(owner)
        receipt = root / "gates/roster-join.json"
        joined = bool(task.get("joined")) or receipt.exists()
        snap.update(joined=joined, selected=task.get("selected"),
                    expected=dict(task.get("expected") or {}),
                    role_identities=dict(task.get("role_identities") or {}))
        snap["revalidated"] = revalidate(owner, task, joined)
        trees = worktree_map(owner)
        roles = {}
        for branch, path in task["local"]["roles"].items():
            tree = trees.get(branch)
            item = dict(path=path, exists=Path(path).exists(), worktree=None if tree is None else str(tree))
            ref = git(owner, "rev-parse", "--verify", "refs/heads/" + branch, check=False)
            item["ref"] = None if ref.returncode else ref.stdout.strip()
            if item["exists"]:
                item["identity"] = identity(path)
                item["snapshot"] = snapshot(Path(path))
            roles[branch] = item
        snap["roles"] = roles
        snap["join_receipt"] = receipt.read_text() if receipt.exists() else None
    return snap


def verify_stop(task):
    saved = task.get("stop_snapshot")
    require(isinstance(saved, dict) and saved, "缺少停写基准")
    require(capture_stop(task) == saved, "暂停后现场已变化", "stale_head")
    return saved


def pause(root, args):
    body = load_record(args.approval_file) if getattr(args, "approval_file", None) else None
    with transaction(root) as state:
        task = current(state, args.task, args.attempt)
        if timed_out(task):
            return task
        require(task["status"] == "active", "当前不可请求暂停")
        if body:
            require(task.get("write_set") and not task.get("yolo"), "只读或 yolo 任务不能使用审批标记")
        if expire(task):
            return task
        if body:
            mark_approval(task, body)
        else:
            interrupt_pending(task)
            task["status"] = "pausing"
        return task


def confirm_paused(root, task, args):
    approval = bool(task.get("approval"))
    snap = None
    if approval:
        snap = capture_stop(task)
    with transaction(root) as state:
        live = current(state, args.task, args.attempt, args.worker_id)
        if live["status"] == "paused":
            return "paused"
        if timed_out(live):
            return "timed_out"
        require(live["status"] == "pausing", "没有暂停请求")
        stamp = deadline.now()
        if expire(live, stamp):
            return "timed_out"
        require(live["status"] == "pausing" and live.get("approval") == task.get("approval")
                and live.get("request") == task.get("request"), "确认期间状态变化")
        if approval:
            require(snap is not None, "停写取证失败")
            live["stop_snapshot"] = snap
            live["paused_at"] = stamp
            due_at = live.get("deadline")
            if due_at is None:
                live["approval"]["remaining"] = None
            else:
                live["approval"]["remaining"] = due_at - stamp
                live["deadline"] = None
        live["status"] = "paused"
        live["heartbeat"] = stamp
        return "paused"
