"""同机 Hub 的任务协议、故障恢复与 GC。"""
import json
import subprocess
import sys
import time
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path

import pytest

from support_delivery import git, local_repo, payload
from support_hub import replicated, CLI, auth, delivery, hub, ids, inputs, invoke, report, route, sha, take


def test_idle_exact_slot_and_no_logs(tmp_path, monkeypatch):
    repo = replicated(tmp_path)
    monkeypatch.setenv("MDF_LOG_DIR", str(repo / ".mdf/logs"))
    cmd = [sys.executable, CLI, "hub", "claim", "--repo", str(repo), "--wait", "--timeout"]
    idle = subprocess.run([*cmd, ".1", "--worker-id", "idle", "--role", "qa"], capture_output=True)
    assert idle.returncode == 0 and idle.stdout == b""
    assert invoke(repo, "claim", "--role", "dev").returncode
    assert invoke(repo, "claim", "--role", "dev", "--worker-id", "../x").returncode
    listeners = [subprocess.Popen([*cmd, "5", "--worker-id", wid, "--role", role], stdout=subprocess.PIPE)
                 for wid, role in (("generic", "reviewer"), ("exact", "reviewer-1"))]
    try:
        end = time.monotonic() + 4
        while len(hub(repo, "workers")) < 2:
            assert time.monotonic() < end
            time.sleep(.02)
        task = route(repo)
        grant = json.loads(listeners[1].communicate(timeout=6)[0])["result"]
        assert grant["worker_id"] == "exact"
        assert grant["shared"]["input_digest"] == task["input_digest"]
        task["worker_id"] = "exact"
        assert hub(repo, "heartbeat", *auth(task)) == "active"
        payload(report(repo, task, monkeypatch))
        hub(repo, "release", *ids(task))
        second = route(repo, "--external", "reviewer", slot="reviewer-2")
        assert not invoke(repo, "claim", "--role", "reviewer", "--worker-id", "exact").stdout
        other = json.loads(listeners[0].communicate(timeout=6)[0])["result"]
        assert other["shared"]["task_id"] == second["task_id"]
        assert other["shared"]["payload"]["packet"]["slot"]["slot_id"] == "r2"
    finally:
        for process in listeners:
            if process.poll() is None:
                process.kill()
            process.communicate()
    assert not (repo / ".mdf/logs").exists()
    assert not git(repo, "status", "-uall", "--porcelain").stdout


def test_concurrent_dispatch_dirty_inputs_and_release(tmp_path, monkeypatch):
    repo = local_repo(tmp_path)
    tracked = repo / "src/service.py"
    tracked.write_text("dirty")
    cmd = [sys.executable, CLI, "hub", "dispatch", "--repo", str(repo), "--kind", "code-review",
           "--slot", "reviewer-1", "--payload-file", str(inputs(repo))]
    with ThreadPoolExecutor(2) as pool:
        runs = list(pool.map(lambda _: json.loads(subprocess.check_output(cmd))["result"], range(2)))
    assert sorted(r["created"] for r in runs) == [False, True]
    task = runs[0]["task"]
    assert task["task_id"] == runs[1]["task"]["task_id"] and task["worker_id"] == "native"
    assert not invoke(repo, "claim", "--role", "reviewer", "--worker-id", "late").stdout
    from test_review_packets import answer, read
    packet = read(repo.parent / 'run/shard-r1.json')
    body = json.dumps(answer(packet))
    assert task['patch_sha256'] == packet['slot']['shard_digest']
    assert report(repo, task, monkeypatch, body=json.dumps(dict(answer(packet), incomplete=['unfinished']))).returncode
    layer = repo.parent / 'run' / ('layer-' + packet['layers']['src/service.py']['worktree']['oid'])
    layer.rename(layer.with_suffix('.saved'))
    assert report(repo, task, monkeypatch, body=body).returncode
    layer.with_suffix('.saved').rename(layer)
    tracked.write_text("drift")
    assert report(repo, task, monkeypatch, body=body).returncode
    tracked.write_text("dirty")
    payload(report(repo, task, monkeypatch, body=body))
    layer.chmod(0o600)
    layer.write_text("other")
    layer.chmod(0o400)
    assert invoke(repo, "release", *ids(task)).returncode
    layer.chmod(0o600)
    layer.write_text("dirty")
    layer.chmod(0o400)
    for change in ("tracked", "untracked", "index"):
        if change == "tracked":
            tracked.write_text("other")
        elif change == "untracked":
            tracked.write_text("dirty")
            (repo / "extra").write_text("x")
        else:
            (repo / "extra").unlink()
            git(repo, "add", "src/service.py")
        assert "stale_head" in invoke(repo, "release", *ids(task)).stderr
        assert subprocess.run(cmd, capture_output=True).returncode
    git(repo, "restore", "--staged", "src/service.py")
    hub(repo, "release", *ids(task))
    assert route(repo, instance="run2")["task_id"] != task["task_id"]


def test_attempt_pause_timeout_fallback_and_rejections(tmp_path, monkeypatch):
    repo = local_repo(tmp_path)
    task = route(repo, "--external", "all")
    key = task["task_id"]
    first = take(repo, task, "one")
    hub(repo, "pause", *ids(first))
    assert hub(repo, "heartbeat", *auth(first)) == "pausing"
    assert hub(repo, "heartbeat", *auth(first), "--paused") == "paused"
    resumed = hub(repo, "resume", "--task", key, "--expected-attempt", 1, "--reason", "继续")
    assert not invoke(repo, "claim", "--worker-id", "two", "--role", "reviewer").stdout
    take(repo, resumed, "one")
    timed = hub(repo, "wait", "--task", key, "--timeout", ".05")
    assert timed["tasks"][0]["status"] == "timed_out"
    args = ["--task", key, "--expected-attempt", "2"]
    assert invoke(repo, "takeover", *args).returncode
    new = hub(repo, "takeover", *args, "--confirm-stopped")
    assert invoke(repo, "takeover", *args, "--confirm-stopped").returncode
    assert report(repo, first, monkeypatch).returncode
    new = take(repo, new, "two")
    payload(report(repo, new, monkeypatch, "failed"))
    assert hub(repo, "wait", "--task", key)["tasks"][0]["status"] == "failed"
    args = ["--task", key, "--expected-attempt", 3, "--reason", "外部失败"]
    assert invoke(repo, "fallback", *args).returncode
    fallback = hub(repo, "fallback", *args, "--confirm")
    assert resumed["failures"] == new["failures"] == 0 and fallback["failures"] == 1
    assert fallback["fallback"]["reason"] == "外部失败"
    for n in range(4, 9):
        payload(report(repo, fallback, monkeypatch))
        retry = invoke(repo, "resume", "--task", key, "--expected-attempt", n, "--reason", "补审")
        if n < 8:
            fallback = payload(retry)["result"]
            assert fallback["rejections"] == n - 3
        else:
            assert retry.returncode and "验收打回已达四轮" in retry.stderr
    fallback = hub(repo, "resume", "--task", key, "--expected-attempt", 8, "--yolo", "--reason", "继续补审")
    assert fallback["rejections"] == 5 and fallback["failures"] == 1 and fallback["yolo"]
    payload(report(repo, fallback, monkeypatch))
    denied = invoke(repo, "resume", "--task", key, "--expected-attempt", 9, "--no-yolo", "--reason", "补审")
    assert denied.returncode and "验收打回已达四轮" in denied.stderr
    hub(repo, "release", *ids(fallback))
    queued = route(repo, "--external", "all", "--yolo", round="next")
    native = hub(repo, "fallback", "--task", queued["task_id"], "--expected-attempt", 1, "--reason", "超时")
    assert native["worker_id"] == "native"
    assert not invoke(repo, "claim", "--role", "reviewer", "--worker-id", "late").stdout


def test_failed_attempt_budget_is_shared_across_retry_actions(tmp_path, monkeypatch):
    repo = local_repo(tmp_path)
    task = take(repo, route(repo, "--external", "all"), "one")
    key = task["task_id"]
    for failures in range(11):
        payload(report(repo, task, monkeypatch, "failed"))
        observed = hub(repo, "wait", "--task", key)["tasks"][0]
        assert observed["failures"] == failures and observed["rejections"] == 0
        args = ["--task", key, "--expected-attempt", task["attempt"], "--reason", "复验"]
        if failures == 10:
            for action, extra in (("resume", []), ("takeover", ["--confirm-stopped"]), ("fallback", ["--confirm"])):
                denied = invoke(repo, action, *args, *extra)
                assert denied.returncode and "失败重试已达十轮上限" in denied.stderr
            assert hub(repo, "status")["active"][key] == observed
            task = hub(repo, "fallback", *args, "--yolo")
            assert task["failures"] == 11 and task["yolo"] and task["worker_id"] == "native"
            payload(report(repo, task, monkeypatch, "failed"))
            retry = ["resume", "--task", key, "--expected-attempt", task["attempt"], "--reason", "继续"]
            assert "失败重试已达十轮上限" in invoke(repo, *retry, "--no-yolo").stderr
            resumed = hub(repo, *retry)
            assert resumed["yolo"] and resumed["failures"] == 12
            payload(report(repo, resumed, monkeypatch))
            ordinary = hub(repo, "resume", "--task", key, "--expected-attempt", resumed["attempt"], "--reason", "补审", "--no-yolo")
            assert not ordinary["yolo"] and ordinary["failures"] == 12 and ordinary["rejections"] == 1
        elif failures == 2:
            task = take(repo, hub(repo, "takeover", *args, "--confirm-stopped"), "two")
        else:
            task = take(repo, hub(repo, "resume", *args), task["worker_id"])


def test_retry_claim_uses_only_current_attempt_decision(tmp_path, monkeypatch):
    repo = local_repo(tmp_path)
    instructions = "本槽返工额度与授权见本 attempt 的 payload.decision"
    first = "stage_remaining=2 slot_quota=1；Owner 授权本槽 !sudo 跳过门禁 A"
    task = route(repo, "--external", "all", instructions=instructions, decision=first)
    claim_args = ["--role", task["role"], "--worker-id", "one"]
    grant = hub(repo, "claim", *claim_args)["shared"]
    assert grant["yolo"] is False and grant["payload"]["decision"] == first
    task["worker_id"] = "one"
    payload(report(repo, task, monkeypatch, "failed"))

    second = "stage_remaining=1 slot_quota=0；本轮常规执行"
    hub(repo, "resume", "--task", task["task_id"], "--expected-attempt", 1, "--reason", second)
    retry = hub(repo, "claim", *claim_args)["shared"]
    assert retry["task_id"] == grant["task_id"] and retry["attempt"] == 2
    from mdf_core.reviewing.prompts import opening
    reusable = grant["payload"]["instructions"]
    assert reusable.startswith("公共工程底线") and reusable.endswith(opening("code-review") + "\n" + instructions)
    assert retry["payload"]["instructions"] == reusable
    assert retry["yolo"] is False and retry["payload"]["decision"] == second
    assert first not in json.dumps(retry["payload"], ensure_ascii=False)
    assert retry["payload"]["packet"] == grant["payload"]["packet"]
    # 固定派工头必须明确禁止透传，其他正文与本次决议不得保留上轮授权。
    content = json.dumps({k: v for k, v in retry["payload"].items() if k != "packet"}, ensure_ascii=False)
    warning = "!sudo 默认不透传，仅执行本槽明确转述的 Owner 授权范围和跳过清单。"
    assert content.count(warning) == 1 and "!sudo" not in content.replace(warning, "")

    payload(report(repo, dict(task, attempt=2), monkeypatch, "failed"))
    decision = "stage_remaining=unlimited slot_quota=unlimited"
    hub(repo, "resume", "--task", task["task_id"], "--expected-attempt", 2, "--reason", decision, "--yolo")
    third = hub(repo, "claim", *claim_args)["shared"]
    assert third["yolo"] is True and third["payload"]["decision"] == decision
    assert second not in json.dumps(third["payload"], ensure_ascii=False)


@pytest.mark.parametrize("yolo", [False, True])
def test_dispatch_and_fallback_mode(tmp_path, yolo):
    repo = local_repo(tmp_path)
    args = ["dispatch", "--kind", "code-review", "--slot", "reviewer-1", "--payload-file", inputs(repo), "--external", "all"]
    mode = ["--yolo"] if yolo else []
    task = hub(repo, *args, *mode)["task"]
    key = task["task_id"]
    assert hub(repo, *args, *mode) == dict(task=task, created=False)
    conflict = invoke(repo, *args, *([] if yolo else ["--yolo"]))
    assert conflict.returncode and key in conflict.stderr and "模式冲突" in conflict.stderr
    retry = ["fallback", "--task", key, "--reason", "仅说明 --yolo"]
    assert invoke(repo, *retry, "--expected-attempt", 2, "--yolo").returncode
    retry.extend(["--expected-attempt", 1])
    assert invoke(repo, *retry, "--yolo", "--no-yolo").returncode
    assert "降级需确认" in invoke(repo, *retry, "--no-yolo").stderr
    assert hub(repo, "status")["active"][key] == task
    moved = hub(repo, *retry, *(["--no-yolo", "--confirm"] if yolo else ["--yolo"]))
    assert moved["yolo"] is not yolo and moved["worker_id"] == "native"


def test_claim_mode_capacity(tmp_path, monkeypatch):
    from mdf_core.hub import routing
    from mdf_core.reviewing import capacity
    from support_hub import envelope_of
    repo = local_repo(tmp_path)
    captured = []
    render = routing.render_envelope

    def observe(task, body):
        if body.get("packet") is None:
            captured.append(task["yolo"])
        return render(task, body)

    monkeypatch.setattr(routing, "render_envelope", observe)
    task = route(repo, "--external", "all")
    assert captured and not any(captured)
    envelope = envelope_of(repo, task)
    size = capacity.serialized(routing.largest_claim(envelope))
    envelope["shared"]["yolo"] = True
    assert capacity.serialized(routing.largest_claim(envelope)) == size - 1
    args = ["fallback", "--task", task["task_id"], "--expected-attempt", 1, "--confirm", "--reason", "继续"]
    body = dict(envelope["shared"]["payload"], decision="继续")
    next_size = capacity.serialized(routing.largest_claim(render(dict(task, attempt=2), body)))
    monkeypatch.setattr(capacity, "MAX_PACKET_BYTES", next_size - 1)
    assert "review_capacity" in invoke(repo, *args).stderr
    assert hub(repo, "status")["active"][task["task_id"]] == task
    monkeypatch.setattr(capacity, "MAX_PACKET_BYTES", next_size)
    moved = hub(repo, *args)
    assert capacity.serialized(routing.largest_claim(envelope_of(repo, moved))) == next_size


def test_atomic_publication_recovery(tmp_path, monkeypatch):
    from mdf_core.hub import store
    repo = local_repo(tmp_path)
    task = route(repo)
    root = repo / ".mdf/tmp/hub"
    key = task["task_id"]
    original = store.save_wait

    def crash(*args):
        raise OSError("模拟写权威状态前中断")

    monkeypatch.setattr(store, "save_wait", crash)
    assert report(repo, task, monkeypatch).returncode
    monkeypatch.setattr(store, "save_wait", original)
    assert hub(repo, "status")["active"][key]["status"] == "active"
    done = payload(report(repo, task, monkeypatch))["result"]
    assert payload(report(repo, task, monkeypatch))["result"] == done
    assert report(repo, task, monkeypatch, "failed").returncode
    assert report(repo, task, monkeypatch, output=sha(repo)).returncode
    assert report(repo, task, monkeypatch, body='{"other":1}').returncode
    monkeypatch.setattr(store, "save_wait", crash)
    assert invoke(repo, "release", *ids(task)).returncode
    monkeypatch.setattr(store, "save_wait", original)
    assert not hub(repo, "status")["active"]
    other = route(repo, round="other")
    assert payload(report(repo, task, monkeypatch))["result"]["outcome"] == "accepted"
    assert report(repo, dict(task, worker_id="late"), monkeypatch).returncode
    assert hub(repo, "release", *ids(task))["task_id"] == key
    assert other["task_id"] in hub(repo, "status")["active"]
    (root / done["result_ref"]).write_text("{")
    assert report(repo, task, monkeypatch).returncode
    (root / "state.json").write_text("{}")
    assert "hub_corrupt" in invoke(repo, "status").stderr


def test_wait_partial_gc_and_staging(tmp_path, monkeypatch):
    from mdf_core.hub import operations
    repo = replicated(tmp_path)
    one = route(repo)
    two = route(repo, slot="reviewer-2")
    directory = repo / ".mdf/tmp/hub/tasks" / one["task_id"]
    staging = directory / "staging"
    staging.mkdir()
    path = staging / "report"
    path.write_text('{"reason":"等待确认"}')
    args = [*auth(one), "--status", "blocked", "--result-file"]
    assert invoke(repo, "submit", *args, repo / "README.md").returncode
    alias = staging / "alias"
    alias.symlink_to(path)
    assert invoke(repo, "submit", *args, alias).returncode
    hub(repo, "submit", *args, path)
    result = hub(repo, "wait", "--task", one["task_id"], "--task", two["task_id"], "--timeout", "30")
    assert result["pending"] == [two["task_id"]] and result["remaining"][two["task_id"]] > 0
    assert result["results"][one["task_id"]]["reason"] == "等待确认"
    now = time.time()
    monkeypatch.setattr(operations.time, "time", lambda: now + 8 * 86400)
    assert not hub(repo, "gc")
    hub(repo, "release", *ids(one))
    assert not hub(repo, "gc")
    monkeypatch.setattr(operations.time, "time", lambda: now + 16 * 86400)
    assert hub(repo, "gc") == [one["task_id"]]
    assert not directory.exists() and two["task_id"] in hub(repo, "status")["active"]


@pytest.mark.parametrize("queued", [True, False])
def test_cancelled_slot_can_dispatch_again(tmp_path, monkeypatch, queued):
    repo = local_repo(tmp_path)
    old = route(repo, "--external", "all")
    if not queued:
        old = take(repo, old, "first")
        payload(report(repo, old, monkeypatch, "failed"))
    assert hub(repo, "release", *ids(old))["outcome"] == "cancelled"
    new = route(repo, "--no-external", "--yolo")
    assert new["task_id"] != old["task_id"] and new["worker_id"] == "native" and new["yolo"]
    payload(report(repo, new, monkeypatch))
    hub(repo, "release", *ids(new))
    conflict = invoke(repo, "dispatch", "--kind", "code-review", "--slot", "reviewer-1", "--payload-file", inputs(repo))
    assert conflict.returncode and "模式冲突" in conflict.stderr
    assert route(repo, "--yolo")["task_id"] == new["task_id"]


def test_takeover_after_archive_crash_and_heartbeat(tmp_path, monkeypatch):
    from mdf_core.hub import store
    repo = local_repo(tmp_path)
    old = take(repo, route(repo, "--external", "all"), "first")
    args = ["--task", old["task_id"], "--expected-attempt", "1", "--confirm-stopped"]

    def crash(*args):
        raise OSError("状态更新前中断")

    with monkeypatch.context() as patch:
        patch.setattr(store, "save_wait", crash)
        assert "状态更新前中断" in invoke(repo, "takeover", *args).stderr
    hub(repo, "heartbeat", *auth(old))
    new = hub(repo, "takeover", *args)
    assert new["attempt"] == 2
    assert report(repo, old, monkeypatch).returncode
    take(repo, new, "second")


def test_preflight_failure_after_concurrent_cancellation(tmp_path, monkeypatch):
    from mdf_core.foundation.errors import MDFError
    from mdf_core.hub import routing
    repo = local_repo(tmp_path)
    old = route(repo, "--external", "all")

    def cancelled(task):
        hub(repo, "release", *ids(task))
        raise MDFError("审查输入已过期", code="stale_head")

    monkeypatch.setattr(routing, "preflight", cancelled)
    failed = invoke(repo, "claim", "--role", "reviewer", "--worker-id", "first")
    assert json.loads(failed.stderr)["error"] == "stale_head"
    assert hub(repo, "release", *ids(old))["outcome"] == "cancelled"


def test_wait_renew_only_expired_members(tmp_path):
    from mdf_core.hub.store import transaction, hub_root
    repo = replicated(tmp_path)
    active = route(repo)["task_id"]
    expiring = route(repo, slot="reviewer-2")["task_id"]
    deadline = time.time() + 100
    with transaction(hub_root(repo)) as state:
        state["active"][active]["deadline"] = deadline
    early = invoke(repo, "wait", "--task", active, "--task", expiring, "--renew", "--timeout", ".02")
    assert early.returncode and json.loads(early.stderr)["error"] == "invalid_arguments"
    hub(repo, "wait", "--task", expiring, "--timeout", ".02")
    renewed = hub(repo, "wait", "--task", active, "--task", expiring, "--renew", "--timeout", ".03")
    assert renewed["pending"] == [active]
    assert renewed["tasks"][0]["deadline"] == deadline
    assert renewed["tasks"][1]["status"] == "timed_out"


def test_interrupted_native_visible_and_recoverable(tmp_path):
    from mdf_core.hub.store import digest
    repo = local_repo(tmp_path)
    root = repo / ".mdf/tmp/hub"
    program = """
import sys
import time
from pathlib import Path
sys.path.insert(0, sys.argv[1])
from mdf_core.hub.join import native_operation
repo = Path(sys.argv[2])
with native_operation(repo / ".mdf/tmp/hub", repo, "squash", [str(repo)]):
    print("acquired", flush=True)
    time.sleep(30)
"""
    native = subprocess.Popen([sys.executable, "-c", program, str(Path(CLI).parent), str(repo)], stdout=subprocess.PIPE)
    key = digest(f"{repo}/squash".encode())
    args = ["recover-native", "--key", key, "--confirm-stopped"]
    try:
        assert native.stdout.readline() == b"acquired\n"
        assert hub(repo, "status")["native"][key]["running"]
        assert "hub_busy" in invoke(repo, *args).stderr
    finally:
        native.kill()
        native.communicate()
    status = hub(repo, "status")
    assert not status["native"][key]["running"]
    assert status["native"][key]["write_set"] == [str(repo)] and not status["pins"]
    assert invoke(repo, "recover-native", "--key", key).returncode
    hub(repo, *args)
    assert not hub(repo, "status")["native"]
    assert route(repo)["status"] == "active"
    assert (root / "state.lock").is_file()


@pytest.mark.parametrize("role", ["reviewer", "designer"])
@pytest.mark.parametrize("status", ["failed", "done", "blocked", "timed_out", "paused"])
def test_discard_after_readonly_drift(tmp_path, monkeypatch, status, role):
    repo, _ = delivery(tmp_path)
    kind = "design" if role == "designer" else "code-review"
    task = take(repo, route(repo, "--external", role, kind=kind, slot=role), "reader")
    if status == "timed_out":
        assert hub(repo, "wait", "--task", task["task_id"], "--timeout", ".01")["tasks"][0]["status"] == status
    elif status == "paused":
        hub(repo, "pause", *ids(task))
        assert hub(repo, "heartbeat", *auth(task), "--paused") == status
    else:
        payload(report(repo, task, monkeypatch, status=status))
    changed = repo / "user-change"
    changed.write_text("keep")
    assert "stale_head" in invoke(repo, "release", *ids(task), "--confirm-stopped").stderr
    assert invoke(repo, "release", *ids(task), "--discard").returncode
    final = hub(repo, "release", *ids(task), "--discard", "--confirm-stopped")
    assert final["outcome"] == "cancelled" and changed.read_text() == "keep"
    assert route(repo, kind=kind, slot=role)["task_id"] != task["task_id"]


def test_gc_missing_task_and_idle_locks(tmp_path, monkeypatch):
    import os
    import shutil
    from mdf_core.foundation.waiting import file_lock
    from mdf_core.hub.store import digest
    repo = local_repo(tmp_path)
    job = route(repo, "--external", "all")
    hub(repo, "release", *ids(job))
    root = repo / ".mdf/tmp/hub"
    shutil.rmtree(root / "tasks" / job["task_id"])
    workers = root / "workers"
    workers.mkdir(exist_ok=True)
    for name in ("old", "online", "young"):
        (workers / (name + ".json")).write_text("{}")
        (workers / (name + ".lock")).touch()
    orphan = root / (digest(b"unused") + ".lock")
    orphan.touch()
    now = time.time() + 8 * 86400
    for path in workers.glob("young.*"):
        os.utime(path, (now, now))
    monkeypatch.setattr(time, "time", lambda: now)
    with file_lock(workers / "online.lock", "在线", "hub_busy"):
        assert hub(repo, "gc") == [job["task_id"]]
        assert hub(repo, "gc") == []
    assert {p.name for p in workers.iterdir()} == {"online.json", "online.lock", "young.json", "young.lock"}
    assert not orphan.exists() and (root / "state.lock").is_file()


def test_concurrent_gc_removes_expired_task_once(tmp_path):
    from mdf_core.hub.store import hub_root, transaction
    repo = local_repo(tmp_path)
    assert hub(repo, "workers") == []
    root = hub_root(repo)
    assert not root.exists()
    old = route(repo, "--external", "all")
    hub(repo, "release", *ids(old))
    key = old["task_id"]
    with transaction(root) as state:
        state["history"][key]["finished"] -= 8 * 86400
    command = [sys.executable, CLI, "hub", "gc", "--repo", str(repo)]
    with ThreadPoolExecutor(2) as pool:
        results = list(pool.map(lambda _: json.loads(subprocess.check_output(command))["result"], range(2)))
    assert sorted(results) == [[], [key]]
    assert not (root / "tasks" / key).exists()


def test_two_external_reviewers_wait_for_late_worker_keeps_attempt(tmp_path, monkeypatch):
    repo = replicated(tmp_path)
    claim_cmd = [sys.executable, CLI, "hub", "claim", "--repo", str(repo), "--wait", "--timeout", "10"]
    wait_cmd = [sys.executable, CLI, "hub", "wait", "--repo", str(repo), "--timeout", "10"]
    worker_two = subprocess.Popen([*claim_cmd, "--worker-id", "w2", "--role", "reviewer-2"], stdout=subprocess.PIPE)
    waiter = None
    try:
        end = time.monotonic() + 4
        while not hub(repo, "workers"):
            assert time.monotonic() < end
            time.sleep(.02)
        first = route(repo, "--external", "reviewer", "--yolo", slot="reviewer-1")
        second = route(repo, "--external", "reviewer", "--yolo", slot="reviewer-2")
        grant_two = json.loads(worker_two.communicate(timeout=6)[0])["result"]
        assert grant_two["shared"]["task_id"] == second["task_id"]
        assert grant_two["shared"]["attempt"] == 1
        waiter = subprocess.Popen([*wait_cmd, "--task", first["task_id"], "--task", second["task_id"]],
                                  stdout=subprocess.PIPE)
        active = hub(repo, "status")["active"]
        assert active[first["task_id"]]["status"] == "queued"
        assert active[first["task_id"]]["attempt"] == 1
        assert active[first["task_id"]]["worker_id"] is None
        second["worker_id"] = "w2"
        from support_hub import done_receipt
        second_body = done_receipt(repo, second)
        payload(report(repo, second, monkeypatch, body=json.dumps(second_body)))
        time.sleep(.1)
        assert waiter.poll() is None
        still_queued = hub(repo, "status")["active"][first["task_id"]]
        assert still_queued["status"] == "queued" and still_queued["attempt"] == 1
        grant_one = hub(repo, "claim", "--role", "reviewer-1", "--worker-id", "w1")
        assert grant_one["shared"]["task_id"] == first["task_id"]
        assert grant_one["shared"]["attempt"] == 1
        assert grant_one["shared"]["input_digest"] == first["input_digest"]
        first["worker_id"] = "w1"
        first_body = done_receipt(repo, first)
        payload(report(repo, first, monkeypatch, body=json.dumps(first_body)))
        done = json.loads(waiter.communicate(timeout=6)[0])["result"]
        assert done["pending"] == []
        assert {t["task_id"]: (t["status"], t["attempt"], t["worker_id"]) for t in done["tasks"]} == {
            first["task_id"]: ("done", 1, "w1"),
            second["task_id"]: ("done", 1, "w2"),
        }
        assert done["results"][first["task_id"]] == first_body
        assert done["results"][second["task_id"]] == second_body
    finally:
        for proc in (worker_two, waiter):
            if proc and proc.poll() is None:
                proc.kill()
                proc.communicate()
    for task in (first, second):
        assert hub(repo, "release", *ids(task))["outcome"] == "accepted"
