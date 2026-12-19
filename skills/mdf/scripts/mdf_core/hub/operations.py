"""交卷、等待、停写确认、续办与终态。"""
import json
import sys
import time
from contextlib import ExitStack, contextmanager
from pathlib import Path

from mdf_core.foundation.waiting import duration, file_lock
from .envelope import binding, check_role, handoff, head, preflight, snapshot
from .routing import envelope, grant, write_envelope
from .store import canonical, current, digest, encode, finish, publish, receipt, require, task_dir, transaction

PENDING = {"queued", "active", "pausing"}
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
            now = time.time()
            tasks = [current(state, key) for key in args.task]
            renew = args.renew and first
            if renew:
                require(any(t["status"] == "timed_out" for t in tasks), "只能续等已超时的任务", "invalid_arguments")
            for t in tasks:
                if renew and t["status"] == "timed_out":
                    t["status"] = t.pop("prior")
                    t["deadline"] = now + seconds
                elif t["deadline"] is None:
                    t["deadline"] = now + seconds
                if t["status"] in PENDING and t["deadline"] <= now:
                    t.update(prior=t["status"], status="timed_out")
            first = False
            pending = [t["task_id"] for t in tasks if t["status"] in PENDING]
            budget = {t["task_id"]: max(0, t["deadline"] - now) for t in tasks}
        completed_shard = any(t.get("sharded") and t["status"] in DONE for t in tasks)
        if completed_shard or not pending or any(t["status"] not in PENDING | DONE for t in tasks):
            return dict(tasks=tasks, pending=pending, remaining=budget,
                        results={t["task_id"]: result(root, t) for t in tasks if "result_ref" in t})
        time.sleep(min(.2, *(budget[k] for k in pending)))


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


def change_attempt(root, args):
    with converge_guard(root, args.task):
        return _change_attempt(root, args)



def _change_attempt(root, args):
    with transaction(root) as state:
        old = current(state, args.task, args.expected_attempt)
        status = old["status"]
        if args.action == "resume":
            if status == "failed" and old["write_set"]:
                require(args.confirm_stopped, "须确认已停写")
            require(old["worker_id"] and status in DONE | {"blocked", "failed", "paused"}, "不可续办")
        elif args.action == "fallback":
            require(old["worker_id"] != "native", "不可降级")
            require(args.confirm or (old["yolo"] and old["role"] == "reviewer"), "降级需确认")
            require(not old["write_set"] or not old["worker_id"] or args.confirm_stopped, "须确认已停写")
        else:
            require(args.confirm_stopped and old["worker_id"]
                    and status not in DONE, "接管须确认已停写，已交卷任务请验收或打回")
    owner, target = binding(old)
    task = dict(old, workers=old["workers"].copy())
    if status == "failed":
        failures = old.get("failures", 0)
        require(failures < 5, "失败重试已达五轮上限")
        task["failures"] = failures + 1

    if args.action == "resume" and status in DONE:
        require(old["rejections"] < 2, "验收打回已达两轮")
        task["rejections"] += 1
    for key in ("result_ref", "result_status", "result_sha256", "output_sha", "heartbeat", "prior", "reserved", "excluded",
                "preflight_error", "merge_authorized"):
        task.pop(key, None)
    payload = envelope(root, old)["shared"]["payload"]
    payload["decision"] = args.reason
    tip = head(owner)
    task.update(attempt=old["attempt"] + 1, worker_id=None, status="queued", deadline=None,
                input_sha=tip, head=tip, snapshot=snapshot(owner))
    if not task["write_set"]:
        require(task["snapshot"] == old["snapshot"], "审查现场已变化，须重新准备输入")
    if target != owner:
        require(tip == old["input_sha"], "owner 已变化，不能复用原交付输入")
        task["target_snapshot"] = snapshot(target)
    task["input_digest"] = digest(encode([old["input_digest"], payload, task["snapshot"], task.get("target_snapshot")]))
    if args.action == "fallback":
        task["fallback"] = dict(slot=task["slot"], reason=args.reason)
    if args.action == "fallback" or (args.action == "resume" and old["worker_id"] == "native"):
        grant(task, task["attempt"], "native", task["input_sha"], task["input_digest"])
    elif args.action == "resume":
        task["reserved"] = old["worker_id"]
    else:
        task["excluded"] = old["worker_id"]
    with transaction(root) as state:
        live = current(state, args.task, args.expected_attempt)
        require(live == old, "接管期间状态已变化")
        directory = task_dir(root, args.task)
        archive = encode(old)
        publish(directory / f"attempt-{old['attempt']}-{digest(archive)}.json", archive)
        write_envelope(root, task, payload)
        state["active"][args.task] = task
        return task


def signal(root, args):
    with transaction(root) as state:
        task = current(state, args.task, args.attempt, getattr(args, "worker_id", None))
        if args.action == "pause":
            require(task["status"] == "active", "当前不可请求暂停")
            task["status"] = "pausing"
            return task
        require(task["status"] in ("active", "pausing"), "授权已失效")
    owner, target = binding(task)
    if args.action == "heartbeat":
        with transaction(root) as state:
            live = current(state, args.task, args.attempt, args.worker_id)
            require(live["status"] in ("active", "pausing"), "授权已失效")
            if args.paused:
                require(live["status"] == "pausing", "没有暂停请求")
                live["status"] = "paused"
            live["heartbeat"] = time.time()
            return live["status"]
    require(task["role"] in ("qa", "dev") and head(owner) == task["input_sha"], "owner tip 已变化")
    require(task["status"] == "active", "暂停中")
    if args.action == "prepare":
        preflight(task)
        with transaction(root) as state:
            live = current(state, args.task, args.attempt, args.worker_id)
            require(live["status"] == "active", "授权已变化")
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
        live["prepared"] = True
    return {"prepared": True}
