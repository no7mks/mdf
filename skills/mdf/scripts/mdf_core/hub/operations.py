"""交卷、等待、停写确认、续办与终态。"""
import json
import sys
import time
from contextlib import ExitStack, contextmanager
from pathlib import Path

from mdf_core.foundation.errors import MDFError
from mdf_core.foundation.waiting import duration, file_lock
from .approval import await_decision, report
from . import deadline
from .deadline import FREEZE_KEYS, PENDING, expire, next_deadline, remaining, timed_out
from .envelope import binding, check_role, handoff, head, preflight, snapshot
from .pause import confirm_paused, pause, verify_stop
from .routing import envelope, grant, write_envelope
from .store import canonical, current, digest, encode, finish, publish, receipt, require, task_dir, transaction

DONE = {"done", "done_pending_accept"}


def result(root, task):
    path = task_dir(root, task["task_id"]) / "results" / (task["result_sha256"] + ".json")
    raw = canonical(path).read_bytes()
    require(digest(raw) == task["result_sha256"], "交卷文件损坏", "hub_corrupt")
    return json.loads(raw)


def check_dirty_review(root, task, row):
    from mdf_core.lifecycle.delivery_state import read_json
    from mdf_core.reviewing.local_context import checked_receipt, prepare_run
    from mdf_core.reviewing.report import validate_slot
    packet = envelope(root, task)["shared"]["payload"]["packet"]
    if "layers" not in packet:
        return
    directory = canonical(packet["run_dir"])
    saved = read_json(directory / "plan.json")
    repo = Path(task["local"]["owner"])
    ctx, _ = prepare_run(repo, directory, saved["request"], saved=saved)
    slot = packet["slot"]
    require(ctx["packets"].get(slot["slot_id"]) == packet and snapshot(repo) == task["snapshot"], "审查输入已变化", "stale_head")
    validate_slot(ctx, slot, checked_receipt(row, packet))


def submit(root, args, raw=None):
    directory = task_dir(root, args.task)
    if raw is None:
        if args.result_file == "-":
            raw = sys.stdin.read().encode()
        else:
            path = canonical(args.result_file)
            require(path.parent == directory / "staging", "交卷文件须放在本任务 staging 目录")
            raw = path.read_bytes()
    require(isinstance(json.loads(raw), dict), "交卷须为 JSON 对象")
    sha = digest(raw)
    dest = directory / "results" / (sha + ".json")
    fields = dict(result_status=args.status, result_sha256=sha, output_sha=args.output_sha, result_ref=str(dest.relative_to(root)))
    with transaction(root) as state:
        task = state["history"].get(args.task) or current(state, args.task)
        require(task["worker_id"] == args.worker_id and task["attempt"] == args.attempt, "Worker 或 attempt 已失效")
        if "result_ref" in task:
            require(all(task[k] == v for k, v in fields.items()), "交卷冲突")
            result(root, task)
            return task
        if timed_out(task) or expire(task):
            return task
        require(task["status"] in ("active", "pausing"), "当前状态不能交卷")
    binding(task)
    if args.status == "done" and task["kind"] in ("code-review", "code-review-boundary"):
        from .review_gate import check_submit_review
        check_submit_review(root, task, json.loads(raw))
    if args.status == "done" and task["write_set"]:
        require(args.output_sha and head(Path(task["local"]["target"])) == args.output_sha, "须交接实际 HEAD")
        require(task["role"] not in ("qa", "dev") or task.get("prepared"), "尚未核验共同设计")
    publish(dest, raw)
    with transaction(root) as state:
        live = state["history"].get(args.task) or current(state, args.task)
        require(live["worker_id"] == args.worker_id and live["attempt"] == args.attempt, "授权已变化")
        if "result_ref" in live:
            require(all(live[k] == v for k, v in fields.items()), "交卷冲突")
        elif timed_out(live) or expire(live):
            return live
        else:
            require(live["status"] in ("active", "pausing"), "已停用")
            status = "done_pending_accept" if args.status == "done" and task["write_set"] else args.status
            live.update(status=status, **fields)
        return live


def wait(root, args):
    seconds = duration(args.timeout)
    first = True
    while True:
        with transaction(root) as state:
            stamp = deadline.now()
            tasks = [current(state, key) for key in args.task]
            renew = args.renew and first
            if renew:
                require(any(t["status"] == "timed_out" for t in tasks), "只能续等已超时的任务", "invalid_arguments")
            unstarted = False
            for t in tasks:
                if t["status"] == "paused":
                    continue
                if renew and t["status"] == "timed_out":
                    t["status"] = t.pop("prior")
                    t["deadline"] = stamp + seconds
                elif not renew and t["status"] in PENDING and t["deadline"] is None:
                    t["deadline"] = stamp + seconds
                elif renew and t["status"] in PENDING and t["deadline"] is None:
                    unstarted = True
                expire(t, stamp)
            first = False
            pending = [t["task_id"] for t in tasks if t["status"] in PENDING]
            budget = {t["task_id"]: remaining(t, stamp) for t in tasks}
            woke = any(t["status"] == "active" and (t.get("request") or {}).get("state") == "pending" for t in tasks)
            paused = any(t["status"] == "paused" for t in tasks)
        completed_shard = any(t.get("sharded") and t["status"] in DONE for t in tasks)
        blocked = any(t["status"] not in PENDING | DONE for t in tasks)
        if renew and unstarted or woke or paused or completed_shard or not pending or blocked:
            return dict(tasks=tasks, pending=pending, remaining=budget,
                        results={t["task_id"]: result(root, t) for t in tasks if "result_ref" in t})
        waits = [budget[k] for k in pending if isinstance(budget[k], (int, float))]
        time.sleep(min(.2, *(waits or [.2])))


@contextmanager
def converge_guard(root, key):
    """在更换或释放合流授权前，核对在途 Git 操作已经退出。"""
    with ExitStack() as locks:
        with transaction(root) as state:
            task = state["active"].get(key)
            if task and task["role"] == "converge":
                path = canonical(task_dir(root, key) / "join.lock")
                locks.enter_context(file_lock(path, "合流正在执行", "hub_busy"))
        yield


def release(root, args):
    with converge_guard(root, args.task):
        return _release(root, args)


def _release(root, args):
    with transaction(root) as state:
        if args.task in state["history"]:
            old = state["history"][args.task]
            require(old["attempt"] == args.attempt, "旧轮次")
            return old
        task = current(state, args.task, args.attempt)
        require(task["status"] in DONE | {"blocked", "failed", "queued", "timed_out", "paused"}, "任务仍在执行")
        if args.discard:
            require(not task["write_set"] and task["status"] in {"failed", "done", "blocked", "timed_out", "paused"} and args.confirm_stopped,
                    "作废只读报告须确认停止")
        if task["worker_id"] and (task["status"] == "timed_out" or (task["status"] == "failed" and task["write_set"])):
            require(args.confirm_stopped, "须确认已停写")
    if "result_ref" in task:
        result(root, task)
    if not task["write_set"] and task["worker_id"]:
        if args.discard:
            binding(task)
        else:
            preflight(task)
            if task["kind"] == "code-review" and task["status"] == "done":
                check_dirty_review(root, task, result(root, task))
            if task["kind"] == "code-review-boundary" and task["status"] == "done":
                payload = envelope(root, task)["shared"]["payload"]
                if "boundary_dir" in payload:
                    from mdf_core.lifecycle.delivery_state import read_json
                    from mdf_core.reviewing.local_context import prepare_run, boundary_input
                    from mdf_core.reviewing.packet_files import aggregate_pages, check_inputs
                    directory = Path(payload["boundary_dir"])
                    repo = Path(task["local"]["owner"])
                    saved = read_json(directory / "plan.json")
                    ctx, _ = prepare_run(repo, directory, saved["request"], saved=saved)
                    _, batch = boundary_input(repo, directory, ctx)
                    check_inputs(directory, batch)
                    require(batch and payload["packet"] == batch[0], "边界任务已失效")
                    rows = result(root, task).get("pages")
                    require(isinstance(rows, list), "多页边界须提交有序 pages")
                    aggregate_pages(ctx, batch[1], rows)
                    for i, row in enumerate(rows, 1):
                        require(read_json(directory / f"reports/boundary-{i}.json") == row, "须先按页落盘验收")
    elif task["status"] in DONE:
        handoff(task, task["output_sha"])
    with transaction(root) as state:
        live = current(state, args.task, args.attempt)
        require(live == task, "验收期间状态变化")
        final = dict(task, finished=time.time(), outcome="accepted" if task["status"] in DONE and not args.discard else "cancelled")
        publish(receipt(root, args.task, args.attempt), encode(final))
        finish(state, task, final)
        return final


def settle_attempt_timeout(root, key, attempt):
    with transaction(root) as state:
        task = state["active"].get(key)
        if not task or task["attempt"] != attempt:
            return None
        if timed_out(task):
            return task
        if task.get("write_set") and expire(task):
            return task
        return None


def change_attempt(root, args):
    entered = {"timed_out": False}
    try:
        with converge_guard(root, args.task):
            return _change_attempt(root, args, entered)
    except MDFError as exc:
        timed = settle_attempt_timeout(root, args.task, args.expected_attempt)
        if timed and not entered["timed_out"]:
            return timed
        raise exc


def _clone(old):
    return json.loads(encode(old))


def _change_attempt(root, args, entered=None):
    with transaction(root) as state:
        old = current(state, args.task, args.expected_attempt)
        if entered is not None:
            entered["timed_out"] = old["status"] == "timed_out"
        if old["status"] != "timed_out" and old.get("write_set") and expire(old):
            return old
        status = old["status"]
        yolo = old["yolo"] if args.yolo is None else args.yolo
        if args.action == "resume":
            if status == "failed" and old["write_set"]:
                require(args.confirm_stopped, "须确认已停写")
            require(old["worker_id"] and status in DONE | {"blocked", "failed", "paused"}, "不可续办")
        elif args.action == "fallback":
            require(old["worker_id"] != "native", "不可降级")
            require(args.confirm or (yolo and old["role"] == "reviewer"), "降级需确认")
            require(not old["write_set"] or not old["worker_id"] or args.confirm_stopped, "须确认已停写")
        else:
            require(args.confirm_stopped and old["worker_id"]
                    and status not in DONE, "接管须确认已停写，已交卷任务请验收或打回")
        frozen = encode(old)
        snapshot_old = _clone(old)
    try:
        owner, target = binding(snapshot_old)
        approval_paused = snapshot_old["status"] == "paused" and snapshot_old.get("approval") is not None
        saved = verify_stop(snapshot_old) if approval_paused else None
        task = _clone(snapshot_old)
        task["workers"] = list(snapshot_old["workers"])
        task["yolo"] = yolo
        if status == "failed":
            failures = snapshot_old.get("failures", 0)
            require(yolo or failures < 10, "失败重试已达十轮上限")
            task["failures"] = failures + 1
        if args.action == "resume" and status in DONE:
            require(yolo or snapshot_old["rejections"] < 4, "验收打回已达四轮")
            task["rejections"] = snapshot_old.get("rejections", 0) + 1
        for key in ("result_ref", "result_status", "result_sha256", "output_sha", "heartbeat", "prior", "reserved", "excluded",
                    "preflight_error", "merge_authorized", *FREEZE_KEYS):
            task.pop(key, None)
        payload = json.loads(encode(envelope(root, snapshot_old)["shared"]["payload"]))
        payload["decision"] = args.reason
        if approval_paused:
            owner_view = saved["owner"]
            task.update(attempt=snapshot_old["attempt"] + 1, worker_id=None, status="queued",
                        input_sha=owner_view["head"], head=owner_view["head"], snapshot=owner_view["snapshot"])
            if target != owner:
                task["target_snapshot"] = saved["target"]["snapshot"]
        else:
            tip = head(owner)
            task.update(attempt=snapshot_old["attempt"] + 1, worker_id=None, status="queued",
                        input_sha=tip, head=tip, snapshot=snapshot(owner))
            if not task["write_set"]:
                require(task["snapshot"] == snapshot_old["snapshot"], "审查现场已变化，须重新准备输入")
            if target != owner:
                require(tip == snapshot_old["input_sha"], "owner 已变化，不能复用原交付输入")
                task["target_snapshot"] = snapshot(target)
        task["input_digest"] = digest(encode([snapshot_old["input_digest"], payload, task["snapshot"], task.get("target_snapshot")]))
        if args.action == "fallback":
            task["fallback"] = dict(slot=task["slot"], reason=args.reason)
        if args.action == "fallback" or (args.action == "resume" and snapshot_old["worker_id"] == "native"):
            grant(task, task["attempt"], "native", task["input_sha"], task["input_digest"])
        elif args.action == "resume":
            task["reserved"] = snapshot_old["worker_id"]
        else:
            task["excluded"] = snapshot_old["worker_id"]
    except Exception:
        timed = settle_attempt_timeout(root, args.task, args.expected_attempt)
        if timed and snapshot_old["status"] != "timed_out":
            return timed
        raise
    with transaction(root) as state:
        live = current(state, args.task, args.expected_attempt)
        if live["status"] == "timed_out" and snapshot_old["status"] != "timed_out":
            return live
        require(live == snapshot_old, "接管期间状态已变化")
        stamp = deadline.now()
        if live.get("write_set") and expire(live, stamp):
            return live
        task["deadline"] = next_deadline(live, stamp)
        directory = task_dir(root, args.task)
        publish(directory / f"attempt-{snapshot_old['attempt']}-{digest(frozen)}.json", frozen)
        write_envelope(root, task, payload)
        state["active"][args.task] = task
        return task


def signal(root, args):
    if args.action == "pause":
        return pause(root, args)
    flags = [bool(getattr(args, "paused", False)), bool(getattr(args, "request_file", None)),
             bool(getattr(args, "await_decision", None))]
    if args.action == "heartbeat":
        require(sum(flags) <= 1, "上报、等待裁定与确认停写互斥", "invalid_arguments")
    if args.action == "heartbeat" and getattr(args, "request_file", None):
        return report(root, args)
    if args.action == "heartbeat" and getattr(args, "await_decision", None):
        require(getattr(args, "timeout", None), "等待裁定须给出 timeout", "invalid_arguments")
        return await_decision(root, args)
    with transaction(root) as state:
        task = current(state, args.task, args.attempt, getattr(args, "worker_id", None))
        if args.action == "heartbeat":
            if task["status"] == "paused" and not args.paused:
                return "paused"
            if args.paused:
                if task["status"] == "paused":
                    return "paused"
                if timed_out(task):
                    return "timed_out"
                require(task["status"] == "pausing", "没有暂停请求")
                if expire(task):
                    return "timed_out"
            elif timed_out(task) or expire(task):
                return "timed_out"
            else:
                require(task["status"] in ("active", "pausing", "paused"), "授权已失效")
        else:
            require(task["status"] in ("active", "pausing"), "授权已失效")
            if expire(task):
                return task
    owner, target = binding(task)
    if args.action == "heartbeat" and not args.paused:
        with transaction(root) as state:
            live = current(state, args.task, args.attempt, args.worker_id)
            if live["status"] == "paused":
                return "paused"
            if timed_out(live) or expire(live):
                return "timed_out"
            require(live["status"] in ("active", "pausing"), "授权已失效")
            live["heartbeat"] = deadline.now()
            return live["status"]
    if args.action == "heartbeat":
        owner_task = task
        try:
            if owner_task["role"] == "converge":
                with converge_guard(root, args.task):
                    return confirm_paused(root, owner_task, args)
            return confirm_paused(root, owner_task, args)
        except MDFError as exc:
            timed = settle_attempt_timeout(root, args.task, args.attempt)
            if timed:
                return "timed_out"
            raise exc
    require(task["role"] in ("qa", "dev") and head(owner) == task["input_sha"], "owner tip 已变化")
    require(task["status"] == "active", "暂停中")
    if args.action == "prepare":
        preflight(task)
        with transaction(root) as state:
            live = current(state, args.task, args.attempt, args.worker_id)
            require(live["status"] == "active", "授权已变化")
            if expire(live):
                return live
            live["merge_authorized"] = True
        return {"merge": task["input_sha"], "target": str(target)}
    require(task.get("merge_authorized"), "须先核对合入前的 owner tip")
    check_role(task, design=True)
    from mdf_core.lifecycle.delivery_state import git
    require(not git(target, "merge-base", "--is-ancestor", task["input_sha"], "HEAD", check=False).returncode,
            "未合入固定 owner tip")
    with transaction(root) as state:
        live = current(state, args.task, args.attempt, args.worker_id)
        require(live["status"] == "active", "授权已变化")
        if expire(live):
            return live
        live["prepared"] = True
    return {"prepared": True}
