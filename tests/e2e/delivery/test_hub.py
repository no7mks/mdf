"""同机 Hub 的 CLI、故障恢复和真实角色交接。"""
import io
import json
import subprocess
import sys
import time
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path

import pytest

from conftest import skill_dir
from support_delivery import commit, git, git_primary, local_repo, mdf, payload, record

CLI = str(skill_dir("mdf") / "scripts/mdf.py")


def invoke(repo, action, *args):
    return mdf(sys.executable, "hub", action, "--repo", str(repo), *map(str, args))


def hub(repo, action, *args):
    return payload(invoke(repo, action, *args))["result"]


def sha(repo):
    return git(repo, "rev-parse", "HEAD").stdout.strip()


def inputs(repo, **changes):
    data = dict(instance="run1", round="first", instructions="检查本槽实现", delivery_slug="service-health",
                left=sha(repo), rules={"mdf": "原文"}, scope="full", patch="diff", reviewers=2)
    data.update(changes)
    path = repo.parent / "input.json"
    path.write_text(json.dumps(data))
    return path


def route(repo, *options, kind="code-review", slot="reviewer-1", **changes):
    return hub(repo, "dispatch", "--kind", kind, "--slot", slot, "--payload-file", inputs(repo, **changes), *options)["task"]


def ids(task):
    return ["--task", task["task_id"], "--attempt", str(task["attempt"])]


def auth(task):
    return [*ids(task), "--worker-id", task["worker_id"]]


def report(repo, task, monkeypatch, status="done", body="{}", output=None):
    monkeypatch.setattr(sys, "stdin", io.StringIO(body))
    extra = ["--output-sha", output] if output else []
    return invoke(repo, "submit", *auth(task), "--status", status, "--result-file", "-", *extra)


def take(repo, task, wid):
    grant = hub(repo, "claim", "--role", task["role"], "--worker-id", wid)
    assert grant["shared"]["task_id"] == task["task_id"]
    return dict(task, worker_id=wid)


def test_idle_exact_slot_and_no_logs(tmp_path, monkeypatch):
    repo = local_repo(tmp_path)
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
        second = route(repo, "--external", "reviewer", slot="reviewer-2", patch="different")
        assert not invoke(repo, "claim", "--role", "reviewer", "--worker-id", "exact").stdout
        other = json.loads(listeners[0].communicate(timeout=6)[0])["result"]
        assert other["shared"]["task_id"] == second["task_id"]
        assert other["shared"]["payload"]["patch"] == "different"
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
    payload(report(repo, task, monkeypatch))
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
    for n in range(4, 7):
        payload(report(repo, fallback, monkeypatch))
        retry = invoke(repo, "resume", "--task", key, "--expected-attempt", n, "--reason", "补审")
        if n < 6:
            fallback = payload(retry)["result"]
        else:
            assert retry.returncode
    hub(repo, "release", *ids(fallback))
    queued = route(repo, "--external", "all", "--yolo", round="next")
    native = hub(repo, "fallback", "--task", queued["task_id"], "--expected-attempt", 1, "--reason", "超时")
    assert native["worker_id"] == "native"
    assert not invoke(repo, "claim", "--role", "reviewer", "--worker-id", "late").stdout


def test_failed_attempt_budget_is_shared_across_retry_actions(tmp_path, monkeypatch):
    repo = local_repo(tmp_path)
    task = take(repo, route(repo, "--external", "all"), "one")
    key = task["task_id"]
    for failures in range(6):
        payload(report(repo, task, monkeypatch, "failed"))
        observed = hub(repo, "wait", "--task", key)["tasks"][0]
        assert observed["failures"] == failures and observed["rejections"] == 0
        args = ["--task", key, "--expected-attempt", task["attempt"], "--reason", "复验"]
        if failures == 5:
            for action, extra in (("resume", []), ("takeover", ["--confirm-stopped"]), ("fallback", ["--confirm"])):
                denied = invoke(repo, action, *args, *extra)
                assert denied.returncode and "失败重试已达五轮上限" in denied.stderr
            assert hub(repo, "status")["active"][key] == observed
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
    assert grant["payload"]["decision"] == first
    task["worker_id"] = "one"
    payload(report(repo, task, monkeypatch, "failed"))

    second = "stage_remaining=1 slot_quota=0；本轮常规执行"
    hub(repo, "resume", "--task", task["task_id"], "--expected-attempt", 1, "--reason", second)
    retry = hub(repo, "claim", *claim_args)["shared"]
    assert retry["task_id"] == grant["task_id"] and retry["attempt"] == 2
    assert retry["payload"]["instructions"] == instructions
    assert retry["payload"]["decision"] == second and "!sudo" not in json.dumps(retry["payload"])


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


def delivery(tmp_path, *, devs=1, pr=False, flags=()):
    repo = local_repo(tmp_path)
    obj = tmp_path / "obj.md"
    obj.write_text("# 目标\n\n- needs_design: yes\n\n## 步骤\n\n- [x] design\n- [ ] write-tests\n\n- [ ] implement\n- [ ] converge\n")
    started = payload(mdf(sys.executable, "start", "--repo", str(repo), "--kind", "feature",
                          "--proposal", "prp-0001", "--objectives-file", str(obj), "--dev", str(devs), *flags))
    owner = Path(started["worktree"])
    root = owner / "changes/unreleased/service-health"
    if pr:
        manifest = owner / ".mdf/manifest.yaml"
        manifest.write_text(manifest.read_text() + "closeout:\n  mode: pr\n  provider: github\n")
    (root / "design.md").write_text("# 设计\n\n[objectives.md](./objectives.md)\n")
    policy = tmp_path / "policy.json"
    policy.write_text(json.dumps({"protected_paths": ["tests/"], "suites": ["billing"]}))
    payload(record(sys.executable, owner, "design", "--policy-file", str(policy)))
    commit(owner)
    return owner, root


def writer(owner, task, monkeypatch, *, split=False):
    work = Path(task["local"]["target"])
    merge = hub(work, "prepare", *auth(task))
    git(work, "merge", "--no-ff", "-m", "chore: 合入设计", merge["merge"])
    hub(work, "prepared", *auth(task))
    obj = work / "changes/unreleased/service-health/objectives.md"
    label = task["kind"]
    obj.write_text(obj.read_text().replace("[ ] " + label, "[x] " + label))
    if task["role"] == "dev":
        if split:
            commit(work)
        (work / "src/feature.py").write_text("value = 42\n")
    else:
        (work / "tests").mkdir(exist_ok=True)
        (work / "tests/test_example.py").write_text("def test_value(): assert True\n")
    commit(work)
    assert report(work, task, monkeypatch, output=sha(owner)).returncode
    payload(report(work, task, monkeypatch, output=sha(work)))
    assert hub(owner, "wait", "--task", task["task_id"])["tasks"][0]["status"] == "done_pending_accept"
    assert "hub_busy" in invoke(owner, "dispatch", "--kind", label, "--slot", task["slot"],
                                "--payload-file", inputs(owner, round="again"), "--no-external").stderr
    hub(owner, "release", *ids(task))
    return work


def test_mixed_handoff_drift_and_join_recovery(tmp_path, monkeypatch):
    from mdf_core.lifecycle import delivery_git
    owner, root = delivery(tmp_path)
    qa = route(owner, "--external", "qa", kind="write-tests", slot="qa")
    qa = take(owner, qa, "tester")
    dev = route(owner, "--no-external", kind="implement", slot="dev")
    assert dev["worker_id"] == "native"
    assert "hub_busy" in mdf(sys.executable, "delivery", "roster-join", "--repo", str(owner)).stderr
    qa_path = writer(owner, qa, monkeypatch)
    dev_path = writer(owner, dev, monkeypatch)
    assert not git(git_primary(owner), "status", "--porcelain").stdout
    join = route(owner, kind="converge", slot="converge")
    assert set(join["write_set"]) == set(map(str, (owner, qa_path, dev_path)))
    args = ["delivery", "roster-join", "--repo", str(owner), "--hub-task", join["task_id"], "--hub-attempt", "1"]
    before = sha(dev_path)
    git(dev_path, "commit", "--allow-empty", "-m", "test: 模拟漂移")
    assert "stale_roster_join" in mdf(sys.executable, *args).stderr
    assert qa_path.exists() and dev_path.exists() and not (owner / "src/feature.py").exists()
    git(dev_path, "reset", "--soft", before)
    original = delivery_git.git

    def crash(repo, *params, **kwargs):
        if params[:3] == ("worktree", "remove", str(dev_path)):
            raise OSError("模拟第二路清理中断")
        return original(repo, *params, **kwargs)

    with monkeypatch.context() as patch:
        patch.setattr(delivery_git, "git", crash)
        assert "模拟第二路清理中断" in mdf(sys.executable, *args).stderr
    assert not qa_path.exists() and dev_path.exists()
    assert len(hub(owner, "status")["active"][join["task_id"]]["write_set"]) == 3
    payload(mdf(sys.executable, *args))
    assert not dev_path.exists() and (owner / "src/feature.py").read_text() == "value = 42\n"
    assert (owner / "tests/test_example.py").is_file()
    assert all("[x] " + label in (root / "objectives.md").read_text() for label in ("write-tests", "implement"))
    payload(report(owner, join, monkeypatch, output=sha(owner)))
    hub(owner, "release", *ids(join))
    review = take(owner, route(owner, "--external", "reviewer"), "auditor")
    peer = route(owner, "--no-external", slot="reviewer-2")
    assert review["snapshot"] == peer["snapshot"]
    payload(report(owner, review, monkeypatch))
    payload(report(owner, peer, monkeypatch))
    for task in (review, peer):
        hub(owner, "release", *ids(task))
    assert not hub(owner, "status")["active"]


def test_pr_squash_and_unselected_tip(tmp_path, monkeypatch):
    from mdf_core.foundation.errors import MDFError
    from mdf_core.workspace import squash
    from squash_execute import execute
    owner, root = delivery(tmp_path, devs=2, pr=True)
    writer(owner, route(owner, kind="write-tests", slot="qa"), monkeypatch)
    loser = writer(owner, route(owner, kind="implement", slot="dev-1"), monkeypatch)
    winner = writer(owner, route(owner, kind="implement", slot="dev-2"), monkeypatch, split=True)
    plan = squash.check(winner)
    plan.update(start_commit=plan["floor"], segments=[{"tip": sha(winner), "message": "feat: 合并实现"}])
    with pytest.raises(MDFError, match="converge"):
        execute(winner, plan, False, [])
    join = route(owner, kind="converge", slot="converge")
    plan.update(hub_task=join["task_id"], hub_attempt=1)
    rebuilt = execute(winner, plan, False, [])
    assert rebuilt["head"] != plan["old_tip"]
    assert hub(owner, "status")["active"][join["task_id"]]["expected"][plan["branch"]] == rebuilt["head"]
    args = ["delivery", "roster-join", "--repo", str(owner), "--dev-branch", plan["branch"],
            "--hub-task", join["task_id"], "--hub-attempt", "1"]
    old = sha(loser)
    git(loser, "commit", "--allow-empty", "-m", "test: 未选角色继续提交")
    assert "stale_roster_join" in mdf(sys.executable, *args).stderr
    assert winner.exists() and loser.exists() and not (root / "gates/roster-join.json").exists()
    git(loser, "reset", "--soft", old)
    payload(mdf(sys.executable, *args))
    assert not winner.exists() and not loser.exists()
    assert json.loads((root / "gates/roster-join.json").read_text())["branches"][plan["branch"]] == rebuilt["head"]


def test_wait_partial_gc_and_staging(tmp_path, monkeypatch):
    from mdf_core.hub import operations
    repo = local_repo(tmp_path)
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


def test_roster_limits_and_replaced_worktree(tmp_path, monkeypatch):
    owner, _ = delivery(tmp_path)
    for extra in (["--external", "dev"], ["--external", "all", "--no-external"]):
        assert invoke(owner, "dispatch", "--kind", "code-review", "--slot", "reviewer-1",
                      "--payload-file", inputs(owner), *extra).returncode
    for slot, changes in (("reviewer-3", {}), ("reviewer-2", {"single_incremental": True})):
        assert "invalid_roster" in invoke(owner, "dispatch", "--kind", "code-review", "--slot", slot,
                                          "--payload-file", inputs(owner, **changes)).stderr
    job = route(owner, "--external", "qa", kind="write-tests", slot="qa")
    worker = take(owner, job, "qa-session")
    target = Path(job["local"]["target"])
    replaced = target.with_name("moved")
    target.rename(replaced)
    target.symlink_to(replaced)
    assert "hub_path" in invoke(owner, "heartbeat", *auth(worker)).stderr
    assert report(owner, worker, monkeypatch, "failed").returncode
    assert invoke(owner, "status", "--repo", str(target)).returncode
    target.unlink()
    replaced.rename(target)
    assert hub(owner, "heartbeat", *auth(worker)) == "active"


def test_two_readers_block_native_and_external_writers(tmp_path, monkeypatch):
    from mdf_core.hub.join import native_operation
    from mdf_core.hub.store import hub_root
    from mdf_core.foundation.errors import MDFError
    owner, _ = delivery(tmp_path)
    first = route(owner, "--no-external")
    second = take(owner, route(owner, "--external", "all", slot="reviewer-2"), "peer")
    root = hub_root(owner)
    for job in (first, second):
        payload(report(owner, job, monkeypatch))
        with pytest.raises(MDFError, match="占用"):
            with native_operation(root, owner, "squash", [str(owner)]):
                pytest.fail("读占用期间不能写入")
        assert "hub_busy" in invoke(owner, "dispatch", "--kind", "converge", "--slot", "converge",
                                    "--payload-file", inputs(owner)).stderr
        hub(owner, "release", *ids(job))
    with native_operation(root, owner, "squash", [str(owner)]):
        for args in (("--no-external",), ("--external", "all")):
            assert "hub_busy" in invoke(owner, "dispatch", "--kind", "code-review", "--slot", "reviewer-1",
                                        "--payload-file", inputs(owner, round="another"), *args).stderr


def test_post_commit_crash_and_model_validation(tmp_path, monkeypatch):
    from mdf_core.hub import store
    repo = local_repo(tmp_path)
    task = route(repo, "--external", "all", model="high")
    key = task["task_id"]
    claim = ["--role", "reviewer", "--worker-id", "session"]
    assert "invalid_roster" in invoke(repo, "claim", *claim, "--model", "low").stderr
    original = store.save_wait

    def crash(*args):
        original(*args)
        raise OSError("模拟授权或交卷已落盘，尚未返回")

    with monkeypatch.context() as patch:
        patch.setattr(store, "save_wait", crash)
        assert invoke(repo, "claim", *claim, "--model", "high").returncode
    assert not invoke(repo, "claim", "--role", "reviewer", "--worker-id", "other", "--model", "high").stdout
    live = hub(repo, "status")["active"][key]
    assert live["worker_id"] == "session"
    with monkeypatch.context() as patch:
        patch.setattr(store, "save_wait", crash)
        assert report(repo, live, patch).returncode
    assert payload(report(repo, live, monkeypatch))["result"]["status"] == "done"
    assert "hub_conflict" in invoke(repo, "dispatch", "--kind", "code-review", "--slot", "reviewer-1",
                                    "--payload-file", inputs(repo, model="high", rules={"mdf": "改变原文"})).stderr
    with monkeypatch.context() as patch:
        patch.setattr(store, "save_wait", crash)
        assert invoke(repo, "resume", "--task", key, "--expected-attempt", 1, "--reason", "补一项").returncode
    assert hub(repo, "status")["active"][key]["attempt"] == 2
    assert invoke(repo, "release", *ids(live)).returncode
    assert report(repo, live, monkeypatch).returncode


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
    assert route(repo)["task_id"] == new["task_id"]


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
    repo = local_repo(tmp_path)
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


def test_reopened_start_issues_new_identity(tmp_path):
    repo = local_repo(tmp_path)
    objective = tmp_path / "objectives.md"
    start = ["start", "--repo", str(repo), "--kind", "feature", "--proposal", "prp-0001",
             "--objectives-file", str(objective), "--roster", "solo", "--external", "designer"]
    objective.write_text("# 目标\n\n- needs_design: no\n\n## 步骤\n\n- [ ] implement\n")
    assert "invalid_roster" in mdf(sys.executable, *start).stderr
    assert "feature/service-health" not in git(repo, "branch", "--list").stdout
    objective.write_text("# 目标\n\n- needs_design: yes\n\n## 步骤\n\n- [ ] design\n- [ ] implement\n")
    started = payload(mdf(sys.executable, *start))
    owner = Path(started["worktree"])
    original = route(owner, kind="design", slot="designer")
    assert original["status"] == "queued"
    hub(owner, "release", *ids(original))
    git(repo, "worktree", "remove", str(owner))
    git(repo, "branch", "-D", started["branch"])
    reopened = payload(mdf(sys.executable, *start))
    assert Path(reopened["worktree"]) == owner
    retry = route(owner, kind="design", slot="designer")
    assert retry["instance"] != original["instance"] and retry["task_id"] != original["task_id"]


def test_design_start_policy_and_baseline(tmp_path, monkeypatch):
    owner, _ = delivery(tmp_path, flags=("--external", "designer", "--design-model", "选择 Astra 或 Sol"))
    draft = route(owner, kind="design", slot="designer")
    assert draft["status"] == "queued" and not draft["write_set"]
    assert route(owner, kind="design", slot="designer", instance="different")["task_id"] == draft["task_id"]
    draft = take(owner, draft, "author")
    payload(report(owner, draft, monkeypatch))
    hub(owner, "release", *ids(draft))
    opts = ["--kind", "baseline", "--slot", "baseline", "--payload-file"]
    assert invoke(owner, "dispatch", *opts, inputs(owner, model="Astra")).returncode
    assert invoke(owner, "dispatch", *opts, inputs(owner, confirmed_design="方案", model="wrong")).returncode
    baseline = route(owner, kind="baseline", slot="baseline", model="Astra", model_request="选择 Astra 或 Sol", confirmed_design="方案")
    assert baseline["status"] == "queued" and baseline["write_set"] == [str(owner)]
    assert "invalid_roster" in invoke(owner, "claim", "--role", "designer", "--model", "wrong", "--worker-id", "author").stderr
    claimed = hub(owner, "claim", "--role", "designer", "--model", "Astra", "--worker-id", "author")
    assert claimed["shared"]["task_id"] == baseline["task_id"]
    baseline["worker_id"] = "author"
    root = owner / "changes/unreleased/service-health"
    (root / "design.md").write_text("# 已确认设计\n\n方案\n")
    commit(owner)
    payload(report(owner, baseline, monkeypatch, output=sha(owner)))
    assert hub(owner, "release", *ids(baseline))["outcome"] == "accepted"
    assert route(owner, "--no-external", kind="design", slot="designer", round="next")["worker_id"] == "native"


def test_online_baseline_slot_precedes_original_designer(tmp_path, monkeypatch):
    owner, _ = delivery(tmp_path)
    draft = take(owner, route(owner, "--external", "designer", kind="design", slot="designer"), "artist")
    payload(report(owner, draft, monkeypatch))
    hub(owner, "release", *ids(draft))
    claims = []
    try:
        for role, wid in (("designer", "artist"), ("baseline", "builder")):
            claims.append(subprocess.Popen([sys.executable, CLI, "hub", "claim", "--repo", str(owner),
                                            "--wait", "--timeout", "15", "--role", role, "--worker-id", wid],
                                           stdout=subprocess.PIPE))
        deadline = time.monotonic() + 10
        while len(hub(owner, "workers")) != 2:
            assert time.monotonic() < deadline
            time.sleep(.05)
        baseline = route(owner, kind="baseline", slot="baseline", confirmed_design="采用独立执行者")
        grant = json.loads(claims[1].communicate(timeout=10)[0])["result"]
        assert grant["worker_id"] == "builder" and grant["shared"]["task_id"] == baseline["task_id"]
        assert claims[0].poll() is None
    finally:
        for process in claims:
            if process.poll() is None:
                process.terminate()
            process.communicate()


def test_failed_serve_writer_requires_stop_for_resume_and_release(tmp_path, monkeypatch):
    owner, _ = delivery(tmp_path)
    job = route(owner, "--external", "qa", kind="write-tests", slot="qa")
    assert not invoke(owner, "serve", "--role", "qa", "--worker-id", "robot", "--exec", "/usr/bin/false", "--once").returncode
    waited = hub(owner, "wait", "--task", job["task_id"])
    assert waited["tasks"][0]["status"] == "failed"
    resume = ["--task", job["task_id"], "--expected-attempt", "1", "--reason", "重新执行"]
    assert invoke(owner, "resume", *resume).returncode
    assert invoke(owner, "release", *ids(job)).returncode
    assert hub(owner, "status")["active"][job["task_id"]]["attempt"] == 1
    retry = hub(owner, "resume", *resume, "--confirm-stopped")
    retry = take(owner, retry, "robot")
    payload(report(owner, retry, monkeypatch, "failed"))
    assert hub(owner, "release", *ids(retry), "--confirm-stopped")["outcome"] == "cancelled"


@pytest.mark.parametrize("strategy", ["best-of-n", "partition"])
def test_external_parallel_handoff_and_converge_takeover(tmp_path, monkeypatch, strategy):
    from mdf_core.lifecycle import delivery_git

    owner, root = delivery(tmp_path, devs=2, flags=("--qa", "2", "--qa-strategy", strategy, "--dev-strategy", strategy))
    jobs = []
    for role, kind in (("qa", "write-tests"), ("dev", "implement")):
        for index in (1, 2):
            slot = f"{role}-{index}"
            job = route(owner, "--external", role, kind=kind, slot=slot)
            jobs.append(take(owner, job, slot))

    def stage(job):
        target = Path(job["local"]["target"])
        cmd = [sys.executable, CLI, "hub"]

        def call(action, *extra, raw=None):
            run = subprocess.run([*cmd, action, "--repo", str(target), *auth(job), *extra],
                                 input=raw, text=True, capture_output=True, check=True)
            return json.loads(run.stdout)["result"]

        git(target, "merge", "--no-ff", "-m", "chore: 同步设计", call("prepare")["merge"])
        call("prepared")
        (target / job["slot"]).write_text(job["slot"])
        commit(target)
        call("submit", "--status", "done", "--result-file", "-", "--output-sha", sha(target), raw="{}")

    with ThreadPoolExecutor(4) as pool:
        list(pool.map(stage, jobs))
    for job in jobs:
        hub(owner, "release", *ids(job))
    obj = root / "objectives.md"
    assert "[ ] write-tests" in obj.read_text() and "[ ] implement" in obj.read_text()
    obj.write_text(obj.read_text().replace("[ ] write-tests", "[x] write-tests").replace("[ ] implement", "[x] implement"))
    commit(owner)
    join = take(owner, route(owner, "--external", "converge", kind="converge", slot="converge"), "first")
    cmd = ["delivery", "roster-join", "--repo", str(owner), "--hub-task", join["task_id"]]
    winners = ["--qa-branch", jobs[0]["local"]["branch"], "--dev-branch", jobs[2]["local"]["branch"]] if strategy == "best-of-n" else []
    first = ["--hub-attempt", "1", "--hub-worker-id", "first"]
    original = delivery_git.merge_role

    def interrupt(repo, material, branch, expected):
        if branch == jobs[2]["local"]["branch"]:
            for action in ("takeover", "fallback"):
                confirm = ["--confirm"] if action == "fallback" else []
                busy = invoke(owner, action, "--task", join["task_id"], "--expected-attempt", "1",
                              "--reason", "申请接手", "--confirm-stopped", *confirm)
                assert "hub_busy" in busy.stderr
            if strategy == "best-of-n":
                payload(report(owner, join, monkeypatch, "failed"))
            else:
                wait = hub(owner, "wait", "--task", join["task_id"], "--timeout", ".01")
                assert wait["tasks"][0]["status"] == "timed_out"
            busy = invoke(owner, "release", *ids(join), "--confirm-stopped")
            assert "hub_busy" in busy.stderr
            assert hub(owner, "status")["active"][join["task_id"]]["write_set"] == join["write_set"]
            raise OSError("模拟 QA 合入后中断")
        original(repo, material, branch, expected)

    with monkeypatch.context() as patch:
        patch.setattr(delivery_git, "merge_role", interrupt)
        assert "模拟 QA 合入后中断" in mdf(sys.executable, *cmd, *first, *winners).stderr
    assert (owner / "qa-1").exists() and not (root / "gates/roster-join.json").exists()
    retry = hub(owner, "takeover", "--task", join["task_id"], "--expected-attempt", "1", "--confirm-stopped")
    retry = take(owner, retry, "second")
    second = ["--hub-attempt", "2", "--hub-worker-id", "second"]
    assert mdf(sys.executable, *cmd, *first, *winners).returncode
    if winners:
        assert mdf(sys.executable, *cmd, *second, "--qa-branch", jobs[1]["local"]["branch"], *winners[2:]).returncode
    payload(mdf(sys.executable, *cmd, *second))
    for job in jobs:
        assert not Path(job["local"]["target"]).exists()
        assert (owner / job["slot"]).exists() == (strategy == "partition" or job["index"] == 1)
    payload(report(owner, retry, monkeypatch, output=sha(owner)))
    hub(owner, "release", *ids(retry))


def test_killed_serve_keeps_live_child_and_write_authority(tmp_path, monkeypatch):
    owner, _ = delivery(tmp_path)
    job = route(owner, "--external", "qa", kind="write-tests", slot="qa")
    ready, stop, ended = [tmp_path / f"child-{key}" for key in ("ready", "stop", "ended")]
    program = tmp_path / "child.py"
    program.write_text(
        "import json, pathlib, sys, time\n"
        "grant = json.load(sys.stdin)\n"
        "ready, stop, ended = map(pathlib.Path, sys.argv[1:])\n"
        "target = pathlib.Path(grant['local']['target']) / 'working'\n"
        "while not stop.exists():\n"
        "    target.write_text(str(time.monotonic()))\n"
        "    ready.touch()\n"
        "    time.sleep(.05)\n"
        "ended.touch()\n"
    )
    import shlex
    executor = shlex.join(list(map(str, (sys.executable, program, ready, stop, ended))))
    args = [sys.executable, CLI, "hub", "serve", "--repo", str(owner), "--role", "qa",
            "--worker-id", "robot", "--exec", executor, "--once"]
    process = subprocess.Popen(args)
    try:
        deadline = time.monotonic() + 10
        while not ready.exists():
            assert process.poll() is None and time.monotonic() < deadline
            time.sleep(.05)
        process.kill()
        process.wait(timeout=5)
        job["worker_id"] = "robot"
        payload(report(owner, job, monkeypatch, "failed"))
        written = Path(job["local"]["target"]) / "working"
        before = written.stat().st_mtime_ns
        assert invoke(owner, "release", *ids(job)).returncode
        assert invoke(owner, "resume", "--task", job["task_id"], "--expected-attempt", "1", "--reason", "续办").returncode
        while written.stat().st_mtime_ns == before:
            assert time.monotonic() < deadline
            time.sleep(.05)
        assert hub(owner, "status")["active"][job["task_id"]]["attempt"] == 1
    finally:
        stop.touch()
        if process.poll() is None:
            process.terminate()
            process.wait(timeout=5)
    deadline = time.monotonic() + 5
    while not ended.exists():
        assert time.monotonic() < deadline
        time.sleep(.05)
    assert hub(owner, "release", *ids(job), "--confirm-stopped")["outcome"] == "cancelled"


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
    repo = local_repo(tmp_path)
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
        payload(report(repo, second, monkeypatch, body='{"slot": "reviewer-2"}'))
        time.sleep(.1)
        assert waiter.poll() is None
        still_queued = hub(repo, "status")["active"][first["task_id"]]
        assert still_queued["status"] == "queued" and still_queued["attempt"] == 1
        grant_one = hub(repo, "claim", "--role", "reviewer-1", "--worker-id", "w1")
        assert grant_one["shared"]["task_id"] == first["task_id"]
        assert grant_one["shared"]["attempt"] == 1
        assert grant_one["shared"]["input_digest"] == first["input_digest"]
        first["worker_id"] = "w1"
        payload(report(repo, first, monkeypatch, body='{"slot": "reviewer-1"}'))
        done = json.loads(waiter.communicate(timeout=6)[0])["result"]
        assert done["pending"] == []
        assert {t["task_id"]: (t["status"], t["attempt"], t["worker_id"]) for t in done["tasks"]} == {
            first["task_id"]: ("done", 1, "w1"),
            second["task_id"]: ("done", 1, "w2"),
        }
        assert done["results"][first["task_id"]] == {"slot": "reviewer-1"}
        assert done["results"][second["task_id"]] == {"slot": "reviewer-2"}
    finally:
        for proc in (worker_two, waiter):
            if proc and proc.poll() is None:
                proc.kill()
                proc.communicate()
    for task in (first, second):
        assert hub(repo, "release", *ids(task))["outcome"] == "accepted"
