"""Hub 等待预算：到期结算、剩余时间和 paused 显示。"""
import time

PENDING = {"queued", "active", "pausing"}
FREEZE_KEYS = ("approval", "stop_snapshot", "request", "request_ids", "request_receipts", "paused_at")


def now():
    return time.time()


def due(task, stamp=None):
    stamp = now() if stamp is None else stamp
    return task["status"] in PENDING and task.get("deadline") is not None and stamp >= task["deadline"]


def expire(task, stamp=None):
    if due(task, stamp):
        task.update(prior=task["status"], status="timed_out")
        return True
    return False


def timed_out(task):
    return task["status"] == "timed_out"


def remaining(task, stamp=None):
    stamp = now() if stamp is None else stamp
    if task["status"] == "timed_out":
        return 0
    if task["status"] == "paused" and task.get("approval") is not None:
        return task["approval"].get("remaining")
    if task.get("deadline") is None:
        return None
    return max(0, task["deadline"] - stamp)


def settle_queued_writes(state, stamp=None):
    stamp = now() if stamp is None else stamp
    changed = []
    for task in state["active"].values():
        if task.get("write_set") and task["status"] == "queued" and expire(task, stamp):
            changed.append(task["task_id"])
    return changed


def write_handoff(task):
    return bool(task.get("write_set")) and task["status"] in PENDING


def next_deadline(old, stamp):
    approval = old.get("approval")
    if old["status"] == "paused" and approval is not None:
        left = approval.get("remaining")
        return None if left is None else stamp + left
    if write_handoff(old) and old.get("deadline") is not None and stamp < old["deadline"]:
        return old["deadline"]
    return None
