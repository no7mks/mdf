"""本机 Transport 在同一事务中完成 claim_intent 和 grant。"""
import time
import uuid
from contextlib import ExitStack
from pathlib import Path

from mdf_core.foundation.errors import MDFError
from mdf_core.foundation.waiting import file_lock, duration, save_wait
from . import deadline
from .deadline import expire, settle_queued_writes, timed_out
from .envelope import assemble, identity, preflight
from .store import MAX_ID_LENGTH, canonical, compatible, current, digest, encode, identifier, publish, read, require, task_dir, transaction


def workers(root, delivery=None):
    online = []
    for path in canonical(root / "workers").glob("*.json"):
        try:
            with file_lock(canonical(path.with_suffix(".lock")), "在线", "online"):
                continue
        except MDFError as exc:
            if exc.code != "online":
                raise
        item = read(path)
        if not delivery or item["delivery"] in (None, delivery):
            online.append(item)
    return online


def same_round(a, b):
    related = a["kind"] == b["kind"] or a["role"] == b["role"] == "reviewer"
    return related and all(a[k] == b[k] for k in ("instance", "delivery_slug", "round")) and (
        a["local"]["identity"] == b["local"]["identity"])


def same_group(a, b):
    return same_round(a, b) or (a['role'] == b['role'] == 'reviewer'
                                and all(a[k] == b[k] for k in ('instance', 'delivery_slug', 'plan_sha256', 'snapshot'))
                                and a['local']['identity'] == b['local']['identity'])


def correction(root, state, source, run, task, external, yolo):
    from .operations import result
    from mdf_core.reviewing.local_context import destination
    from mdf_core.reviewing.verdicts import writable
    require(isinstance(source, str) and source in state['history'], '纠正须引用已释放的原任务')
    old = state['history'][source]
    require(old.get('outcome') == 'accepted' and old['role'] == task['role'] == 'reviewer'
            and old['plan_sha256'] == task['plan_sha256'] and old['snapshot'] == task['snapshot']
            and old['local'] == task['local'] and old['review_dir'] == task['review_dir'] and same_group(old, task), '纠正须沿用原计划和快照')
    result(root, old)
    repo = Path(task['local']['owner'])
    folder = destination(repo, run)
    writable(repo, folder)
    require(old['slot'] == task['slot'] or (old['kind'] == 'code-review' and task['kind'] == 'code-review-boundary'),
            '仅可纠正原槽及受影响的边界槽')
    token = digest(encode([task['plan_sha256'], source, old['attempt'], old['result_sha256']]))
    group = [t for t in records(state) if t['role'] == 'reviewer' and same_group(t, task)
             and all(t[k] == task[k] for k in ('review_dir', 'plan_sha256', 'snapshot'))]
    if old['kind'] == 'code-review' and task['kind'] == 'code-review-boundary':
        accepted = next((t for t in group if t['round'] == token and t['slot'] == old['slot']
                         and t.get('correction_task') == source and t.get('outcome') == 'accepted'), None)
        path = folder / 'reports' / f"r{old['index']}.json"
        require(accepted and path.is_file() and read(path) == result(root, accepted),
                '须先验收并落盘本轮 2A 纠正回执，再重建边界包')
    prior = [t for t in group if t['slot'] == task['slot'] and t.get('outcome') == 'accepted']
    prior = max(prior, key=lambda t: t['finished'], default=old)
    require(not prior['forced'] or external, '纠正不得放宽原外派要求')
    previous = [t for t in group if t['round'] == token and t['slot'] == task['slot'] and t.get('correction_task') == source]
    if previous:
        # 任务按 ID 落盘，顺序不代表时间。两项累计实耗都不能因作废后重派而回退。
        task.update(correction_task=source, failures=max(t['failures'] for t in previous),
                    rejections=max(t['rejections'] for t in previous))
        return token
    require(yolo or prior['rejections'] < 4, '验收打回已达四轮')
    task.update(correction_task=source, failures=prior['failures'], rejections=prior['rejections'] + 1)
    return token


def records(state):
    return [*state["active"].values(), *state["history"].values()]


def isolated_slots(worker, a, b):
    return (worker.get("isolated") and a.get("sharded") and b.get("sharded")
            and a["plan_sha256"] == b["plan_sha256"] and a["snapshot"] == b["snapshot"]
            and not set(a["review_paths"]).intersection(b["review_paths"]))


def candidates(state, task, pool):
    choices = []
    matched_roles = {task["slot"], task["role"]}
    previous = set()
    if task["role"] == "baseline":
        matched_roles.update(("designer", "designer-1"))
        previous = {t["worker_id"] for t in records(state) if t["role"] == "designer" and t["instance"] == task["instance"]
                    and t["round"] == task["round"] and t.get("outcome") == "accepted"}
    for w in pool:
        wid = w["worker_id"]
        if w["role"] not in matched_roles or w["delivery"] not in (None, task["delivery_slug"]):
            continue
        if task.get("excluded") == wid or (task.get("reserved") and task["reserved"] != wid):
            continue
        if any(t["worker_id"] == wid and t["status"] in ("active", "pausing", "paused", "timed_out")
               for t in state["active"].values()):
            continue
        if any(state['history'][key]['attempt'] == attempt and wid in state['history'][key]['workers']
               for key, attempt in task.get('reused_reviewers', [])):
            continue
        if any(same_group(t, task) and t["slot"] != task["slot"] and wid in t["workers"]
               and not isolated_slots(w, task, t) for t in records(state)):
            continue
        choices.append(w)
    return sorted(choices, key=lambda w: (w["role"] != task["slot"], w["role"] != task["role"], w["worker_id"] not in previous, w["worker_id"]))


def select(state, task, pool, strict=False):
    eligible = candidates(state, task, pool)
    matching = [w for w in eligible if not task["model"] or task["model"] == w["model"]]
    require(not strict or not eligible or matching, "在线 Worker 模型不匹配", "invalid_roster")
    return matching[0]["worker_id"] if matching else None


def grant(task, attempt, worker_id, input_sha, input_digest):
    require(task["status"] == "queued" and task["attempt"] == attempt and task["input_sha"] == input_sha
            and task["input_digest"] == input_digest, "授权已变化")
    task.update(worker_id=worker_id, status="active", heartbeat=deadline.now())
    if worker_id not in task["workers"]:
        task["workers"].append(worker_id)


def render_envelope(task, payload):
    key = task["task_id"]
    shared = {k: task[k] for k in (
        "task_id", "attempt", "source", "delivery_slug", "instance", "round", "input_sha", "head", "left",
        "design_commit", "kind", "role", "index", "slot", "model", "snapshot", "rules_fingerprint",
        "patch_sha256", "input_digest", "yolo",
    )}
    local = task["local"]
    submit = ["python3", local["MDF_ROOT"] + "/scripts/mdf.py", "hub", "submit", "--repo", local["target"],
              "--task", key, "--attempt", str(task["attempt"]), "--worker-id", "<worker_id>",
              "--status", "<done|blocked|failed>", "--result-file", "-"]
    if task["write_set"]:
        submit.extend(["--output-sha", "<HEAD>"])
    return dict(shared={**shared, "payload": payload}, local={**local, "submit": submit})


def largest_claim(envelope):
    return dict(worker_id="w" * MAX_ID_LENGTH, **envelope)


def write_envelope(root, task, payload):
    directory = task_dir(root, task["task_id"])
    envelope = render_envelope(task, payload)
    if task["role"] == "reviewer":
        from mdf_core.reviewing.capacity import MAX_BOUNDARY_BYTES, MAX_PACKET_BYTES, enforce
        limit = MAX_BOUNDARY_BYTES if task["kind"] == "code-review-boundary" else MAX_PACKET_BYTES
        enforce(largest_claim(envelope), limit)
        if "boundary_dir" in payload:
            for i in range(payload["packet"]["total_pages"]):
                page = read(canonical(Path(payload["boundary_dir"]) / f"boundary-{i+1}.json"))
                # claim 只投递索引封装，执行者随后逐一读取封好的页文件。
                enforce(page, limit)
    path = canonical(directory / "task.json")
    raw = encode(envelope)
    publish(directory / f"input-{task['attempt']}-{digest(raw)}.json", raw)
    canonical(path.with_suffix(".tmp"))
    save_wait(path, envelope)
    task["envelope_hash"] = digest(raw)


def envelope(root, task):
    directory = task_dir(root, task["task_id"])
    path = directory / f"input-{task['attempt']}-{task['envelope_hash']}.json"
    value = read(path)
    require(digest(encode(value)) == task["envelope_hash"], "任务输入损坏", "hub_corrupt")
    return value


def require_baseline_head(root, state, task, payload):
    accepted = []
    for old in records(state):
        if old.get("role") != "baseline" or old.get("outcome") == "cancelled":
            continue
        if old["instance"] != task["instance"] or old["delivery_slug"] != task["delivery_slug"]:
            continue
        if old.get("outcome") == "accepted":
            accepted.append(old)
        elif old["task_id"] in state["active"]:
            require(False, "Baseline 仍在进行，不能开始 design-review", "invalid_roster")
    require(accepted, "design-review 需要已验收的 Baseline 提交", "invalid_roster")
    latest = max(accepted, key=lambda item: item.get("finished") or 0)
    require(task["input_sha"] == latest.get("output_sha"),
            "design-review 只审 Baseline 刚刚提交的那一次", "stale_head")
    body = envelope(root, latest)["shared"]["payload"]
    require(payload.get('project_rule') == body.get('project_rule'), '设计规则已变化，回 Clarify 重新确认')
    require(payload.get("confirmed_design") == body.get("confirmed_design"),
            "design-review 的方案必须与已验收 Baseline 收到的原文一致", "invalid_roster")


def design_review_open(old, sha):
    return (old.get("role") == "design-review" and old.get("input_sha") == sha
            and old.get("outcome") != "cancelled" and old.get("status") != "failed")


def dispatch(root, repo, args, payload):
    with transaction(root) as state:
        epoch = state["generation"]
    run = payload.get("run_dir") if args.kind in ("code-review", "code-review-boundary") else None
    source = payload.pop('correction_task', None)
    if source is not None:
        payload['round'] = payload.get('plan_sha256')
    task = assemble(repo, args.kind, args.slot, payload)
    external = args.external.split(",") if args.external else []
    require(not external or set(external) <= ({"all", task["role"], task["slot"], args.kind} | ({"designer"} if args.kind == "baseline" else set())),
            "外部角色与本次派发不符", "invalid_roster")
    if not external and not args.no_external and not args.auto:
        from mdf_core.lifecycle.delivery_state import git
        branch = task["local"]["owner_branch"]
        default = git(repo, "config", "--local", "--get", f"branch.{branch}.mdf-external", check=False).stdout.strip()
        requested = set(default.split(","))
        args.no_external = default == "none"
        if requested & {"all", task["role"]} or (task["kind"] == "baseline" and "designer" in requested):
            external = [task["role"]]
    with transaction(root) as state:
        if run:
            from mdf_core.reviewing.local_context import destination
            from mdf_core.lifecycle.delivery_state import read_json
            path = destination(repo, run) / "plan.json"
            require(path.is_file(), "派发期间旧包已隔离或切换中，核对当前派发目录后重试", "stale_head")
            saved = read_json(path)
            require(task["plan_sha256"] == saved.get("plan_sha256"), "派发期间旧包已隔离", "stale_head")
            if 'segment' in saved['plan']:
                from mdf_core.reviewing.rechecks import protect_write
                protect_write(path.parent)
                require(task['snapshot'] == saved['snapshot_digest'], '段所属现场已变化', 'stale_head')
                if task['kind'] == 'code-review-boundary':
                    # 现场和 round 可能已变，复用分片仍须隔离原 task 的所有参与者。
                    shard = read_json(path.parent / 'shard-r1.json')
                    reused = sorted([t['task_id'], t['attempt']] for t in state['history'].values()
                                    if t['kind'] == 'code-review' and t.get('outcome') == 'accepted'
                                    and t.get('review_dir') == str(path.parent) and t.get('plan_sha256') == task['plan_sha256']
                                    and t['snapshot'] != task['snapshot'] and t['review_input_sha256'] == shard['packet_sha256'])
                    if reused:
                        task['reused_reviewers'] = reused
                        task['input_digest'] = digest(encode([task['input_digest'], reused]))
                if source is None and task['kind'] == 'code-review-boundary':
                    old = [t for t in state['history'].values() if t.get('outcome') == 'accepted'
                           and t.get('review_dir') == str(path.parent) and t.get('plan_sha256') == task['plan_sha256']
                           and t['kind'] == task['kind'] and t['snapshot'] != task['snapshot']]
                    if old:
                        last = max(old, key=lambda t: t['finished'])
                        token = digest(encode([task['plan_sha256'], last['task_id'], last['attempt'], task['review_input_sha256']]))
                        payload['round'] = task['round'] = token
                        task['input_digest'] = digest(encode([task['input_digest'], token]))
        if source is not None:
            require(run, '纠正仅用于 Code Review')
            payload['round'] = task['round'] = correction(root, state, source, run, task, bool(external), args.yolo)
            task['input_digest'] = digest(encode([task['input_digest'], source, task['round']]))
        for old in records(state):
            if old.get("outcome") == "cancelled":
                continue
            if same_round(old, task) and old["slot"] == task["slot"]:
                require(args.yolo == old["yolo"],
                        f"任务 {old['task_id']} attempt {old['attempt']} 模式冲突，原 yolo={old['yolo']}，请核对状态后合法换轮")
                require(task["input_digest"] == old["input_digest"] and task["local"] == old["local"],
                        "本轮输入已变化，请核对在途任务或使用新轮次")
                return dict(task=old, created=False)
        if task["role"] == "design-review":
            require_baseline_head(root, state, task, payload)
            require(not any(design_review_open(old, task["input_sha"]) for old in records(state)),
                    "该 Baseline 提交已有 design-review", "invalid_roster")
        require(epoch == state["generation"], "派发期间占用变化，请重试")
        compatible(state, task["read_set"], task["write_set"])
        if task["role"] == "converge":
            task["expected"] = {}
            task["role_identities"] = {}
            for branch, path in task["local"]["roles"].items():
                pin = state["pins"].get(path)
                if pin:
                    require(pin["identity"] == task["local"]["identity"] and pin["branch"] == branch
                            and pin["instance"] == task["instance"] and pin["target_identity"] == identity(path),
                            "交接身份不符")
                    task["expected"][branch] = pin["sha"]
                    task["role_identities"][branch] = pin["target_identity"]
                else:
                    require(False, f"尚未验收 {branch}")
        task.update(task_id=uuid.uuid4().hex, attempt=1, status="queued", worker_id=None, workers=[],
                    failures=task.get('failures', 0), rejections=task.get('rejections', 0), yolo=args.yolo, forced=bool(external), deadline=None)
        if task.get("sharded"):
            task["deadline"] = next((old["deadline"] for old in records(state) if same_group(old, task)
                                     and old.get("plan_sha256") == task["plan_sha256"] and old["deadline"]), None)
        online = None
        if not args.no_external:
            online = select(state, task, workers(root), strict=bool(external))
        if not online and not external:
            grant(task, 1, "native", task["input_sha"], task["input_digest"])
        write_envelope(root, task, payload)
        state["active"][task["task_id"]] = task
        return dict(task=task, created=True)


def claim_intent(root, state, worker):
    online = workers(root)
    for task in state["active"].values():
        if task["status"] == "queued" and select(state, task, online) == worker:
            return task
    for task in state["active"].values():
        if task["status"] == "queued" and task["forced"]:
            select(state, task, [w for w in online if w["worker_id"] == worker], strict=True)
    return None


def settle_claim_timeouts(root):
    with transaction(root) as state:
        settle_queued_writes(state, deadline.now())


def claim(root, args):
    wid = identifier(args.worker_id)
    require(wid != "native", "native 是保留标识")
    path = canonical(root / "workers" / (wid + ".json"))
    end = time.monotonic() + duration(args.timeout)
    with ExitStack() as session:
        with transaction(root):
            lock = canonical(path.with_suffix(".lock"))
            session.enter_context(file_lock(lock, "Worker 已在线", "hub_busy"))
            session.callback(lock.touch)
            canonical(path.with_suffix(".tmp"))
            save_wait(path, dict(worker_id=wid, role=args.role, delivery=args.delivery, model=args.model, isolated=args.isolated))
        while True:
            settle_claim_timeouts(root)
            with transaction(root) as state:
                task = claim_intent(root, state, wid)
            if task:
                try:
                    preflight(task)
                    value = envelope(root, task)
                    if task["role"] == "reviewer":
                        from mdf_core.reviewing.capacity import MAX_BOUNDARY_BYTES, MAX_PACKET_BYTES, enforce
                        limit = MAX_BOUNDARY_BYTES if task["kind"] == "code-review-boundary" else MAX_PACKET_BYTES
                        from .review_gate import verify_input
                        verify_input(task, value['shared']['payload']['packet'])
                        enforce(dict(worker_id=wid, **value), limit)
                except (MDFError, OSError, ValueError) as exc:
                    expired = False
                    failed = False
                    with transaction(root) as state:
                        live = state["active"].get(task["task_id"])
                        if live and live["attempt"] == task["attempt"]:
                            if timed_out(live) or expire(live):
                                expired = True
                            elif live["status"] == "queued":
                                live.update(status="failed", preflight_error=str(exc))
                                failed = True
                    if expired:
                        task = None
                        continue
                    if failed:
                        raise
                    raise
                with transaction(root) as state:
                    live = current(state, task["task_id"], task["attempt"])
                    if timed_out(live) or expire(live):
                        task = None
                    elif live["status"] == "queued" and select(state, live, workers(root)) == wid:
                        grant(live, task["attempt"], wid, task["input_sha"], task["input_digest"])
                        return dict(worker_id=wid, **value)
                if task is None:
                    continue
            if not args.wait or time.monotonic() >= end:
                return None
            time.sleep(min(.2, max(0, end - time.monotonic())))
