"""待决上报、裁定、审批暂停与有界等待。"""
import json
import time
from pathlib import Path

from mdf_core.foundation.waiting import duration
from .deadline import expire, timed_out
from .store import current, require, transaction

FIELDS = ("id", "scope", "return_to", "evidence")


def load_record(path):
    value = json.loads(Path(path).read_text())
    require(isinstance(value, dict) and all(isinstance(value.get(k), str) and value[k].strip() for k in FIELDS),
            "审批材料须含 id、scope、return_to、evidence", "invalid_arguments")
    return {k: value[k] for k in FIELDS}


def used_ids(task):
    return list(task.get("request_ids") or [])


def remember(task, key):
    ids = used_ids(task)
    if key not in ids:
        ids.append(key)
    task["request_ids"] = ids


def same_body(left, right):
    return all(left.get(k) == right.get(k) for k in FIELDS)


def report(root, args):
    body = load_record(args.request_file)
    with transaction(root) as state:
        task = current(state, args.task, args.attempt, args.worker_id)
        require(task.get("write_set") and task["status"] == "active", "仅当前 active 写入者可上报")
        if timed_out(task) or expire(task):
            return dict(id=body["id"], state="timed_out", status="timed_out")
        current_req = task.get("request")
        if current_req and current_req["id"] == body["id"]:
            require(same_body(current_req, body), "同 id 请求内容冲突")
            return dict(id=body["id"], state=current_req["state"], status=task["status"])
        require(body["id"] not in used_ids(task), "已处理请求不能重开")
        require(not current_req or current_req.get("state") != "pending", "每个 attempt 同时最多一条 pending")
        task["request"] = dict(body, state="pending")
        remember(task, body["id"])
        return dict(id=body["id"], state="pending", status="active")


def resolve(root, args):
    require(args.outcome in ("continue", "stop"), "outcome 须为 continue 或 stop", "invalid_arguments")
    with transaction(root) as state:
        task = current(state, args.task, args.attempt)
        req = task.get("request")
        if req and req["id"] == args.request_id and req.get("state") == "resolved":
            require(req.get("outcome") == args.outcome and req.get("reason") == args.reason, "裁定冲突")
            return dict(req)
        if timed_out(task) or expire(task):
            return dict(id=args.request_id, state="timed_out", status="timed_out")
        require(task["status"] == "active" and req and req["id"] == args.request_id and req.get("state") == "pending",
                "仅匹配的 active pending 请求可处理")
        req.update(state="resolved", outcome=args.outcome, reason=args.reason)
        return dict(req)


def mark_approval(task, body):
    require(task.get("write_set") and not task.get("yolo"), "只读或 yolo 任务不能使用审批标记")
    req = task.get("request")
    if req and req.get("state") == "pending":
        require(same_body(req, body), "审批材料须与 pending 请求一致")
        req["state"] = "pausing"
    else:
        require(body["id"] not in used_ids(task), "不能复用已处理或已中断的请求 id")
        remember(task, body["id"])
        task["request"] = dict(body, state="pausing")
    task["approval"] = dict(body)
    task["status"] = "pausing"


def interrupt_pending(task):
    req = task.get("request")
    if req and req.get("state") == "pending":
        req["state"] = "interrupted"


def decision_view(task, key):
    req = task.get("request") or {}
    if task["status"] == "timed_out":
        return dict(id=key, state="timed_out", status="timed_out")
    if req.get("id") == key and req.get("state") in ("resolved", "pausing", "interrupted"):
        return dict(id=key, state=req["state"], outcome=req.get("outcome"), reason=req.get("reason"), status=task["status"])
    if task["status"] != "active":
        return dict(id=key, state=task["status"], status=task["status"])
    return dict(id=key, state="pending", status="active")


def await_decision(root, args):
    seconds = duration(args.timeout)
    end = time.monotonic() + seconds
    while True:
        with transaction(root) as state:
            task = current(state, args.task, args.attempt, args.worker_id)
            if not timed_out(task):
                expire(task)
            req = task.get("request")
            require(req and req["id"] == args.await_decision, "没有匹配的待决请求")
            view = decision_view(task, args.await_decision)
            if view["state"] != "pending" or time.monotonic() >= end:
                return view
        time.sleep(min(.05, max(0, end - time.monotonic())))
