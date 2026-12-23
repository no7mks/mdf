"""同机 Hub 的交付角色交接与 serve 子进程控制。"""
import json
import subprocess
import sys
import time
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path

import pytest

from support_delivery import commit, git, git_primary, local_repo, mdf, payload
from support_hub import CLI, assert_occupied, auth, delivery, hub, ids, inputs, invoke, report, route, sha, take, writer


def test_mixed_handoff_drift_and_join_recovery(tmp_path, monkeypatch):
    from mdf_core.lifecycle import delivery_git
    owner, root = delivery(tmp_path)
    qa = route(owner, "--external", "qa", kind="write-tests", slot="qa")
    qa = take(owner, qa, "tester")
    dev = route(owner, "--no-external", kind="implement", slot="dev")
    assert dev["worker_id"] == "native"
    assert_occupied(mdf(sys.executable, "delivery", "roster-join", "--repo", str(owner)))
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
    (owner / "src/pending.py").write_text("value = 1\n")
    first = route(owner, "--no-external")
    second = take(owner, route(owner, "--external", "all", slot="reviewer-2"), "peer")
    root = hub_root(owner)
    from test_review_packets import answer, read
    for job in (first, second):
        packet = read(owner.parent / 'run' / f"shard-r{job['index']}.json")
        payload(report(owner, job, monkeypatch, body=json.dumps(answer(packet))))
        with pytest.raises(MDFError, match="worktree 已占用") as blocked:
            with native_operation(root, owner, "squash", [str(owner)]):
                pytest.fail("读占用期间不能写入")
        assert blocked.value.code == "hub_busy"
        assert_occupied(invoke(owner, "dispatch", "--kind", "converge", "--slot", "converge",
                               "--payload-file", inputs(owner, kind="converge")))
        hub(owner, "release", *ids(job))
    with native_operation(root, owner, "squash", [str(owner)]):
        for args in (("--no-external",), ("--external", "all")):
            assert_occupied(invoke(owner, "dispatch", "--kind", "code-review", "--slot", "reviewer-1",
                                   "--payload-file", inputs(owner, round="another"), *args))
    assert not hub(owner, "status")["active"]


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
                                    "--payload-file", inputs(repo, model="high", instructions="改变原文")).stderr
    with monkeypatch.context() as patch:
        patch.setattr(store, "save_wait", crash)
        assert invoke(repo, "resume", "--task", key, "--expected-attempt", 1, "--reason", "补一项").returncode
    assert hub(repo, "status")["active"][key]["attempt"] == 2
    assert invoke(repo, "release", *ids(live)).returncode
    assert report(repo, live, monkeypatch).returncode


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
    objectives = root / "objectives.md"
    objectives.write_text(objectives.read_text().replace("- [x] design", "- [ ] design"))
    commit(owner)
    payload(report(owner, baseline, monkeypatch, output=sha(owner)))
    assert hub(owner, "release", *ids(baseline))["outcome"] == "accepted"
    assert route(owner, "--no-external", kind="design", slot="designer", round="next")["worker_id"] == "native"


def test_design_review_external_requires_needs_design(tmp_path):
    repo = local_repo(tmp_path)
    objective = tmp_path / "objectives.md"
    objective.write_text("# 目标\n\n- needs_design: no\n\n## 步骤\n\n- [ ] implement\n")
    failed = mdf(
        sys.executable, "start", "--repo", str(repo), "--kind", "feature", "--proposal", "prp-0001",
        "--objectives-file", str(objective), "--roster", "solo", "--external", "design-review",
    )
    assert "invalid_roster" in failed.stderr


def test_design_review_reads_the_baseline_commit_without_a_model(tmp_path, monkeypatch):
    owner, root = delivery(tmp_path, flags=("--external", "designer"))
    blocked = invoke(
        owner, "dispatch", "--kind", "design-review", "--slot", "design-review",
        "--payload-file", inputs(owner, kind="design-review", confirmed_design="方案"),
    )
    assert "须在评审通过后才勾选" in blocked.stderr
    objectives = root / "objectives.md"
    objectives.write_text(objectives.read_text().replace("- [x] design", "- [ ] design"))
    commit(owner)
    missing = invoke(
        owner, "dispatch", "--kind", "design-review", "--slot", "design-review",
        "--payload-file", inputs(owner, kind="design-review", confirmed_design="方案", round="missing"),
    )
    assert "需要已验收" in missing.stderr
    baseline = take(owner, route(owner, kind="baseline", slot="baseline", confirmed_design="方案"), "author")
    (root / "design.md").write_text("# 已确认设计\n\n方案\n")
    commit(owner)
    tip = sha(owner)
    payload(report(owner, baseline, monkeypatch, output=tip))
    waiting = invoke(
        owner, "dispatch", "--kind", "design-review", "--slot", "design-review",
        "--payload-file", inputs(owner, kind="design-review", confirmed_design="方案", round="early"),
    )
    assert "仍在进行" in waiting.stderr
    assert hub(owner, "release", *ids(baseline))["outcome"] == "accepted"
    assert "槽位超出" in invoke(
        owner, "dispatch", "--kind", "design-review", "--slot", "design-review-2",
        "--payload-file", inputs(owner, kind="design-review", confirmed_design="方案", round="wide"),
    ).stderr
    assert "不提模型" in invoke(
        owner, "dispatch", "--kind", "design-review", "--slot", "design-review",
        "--payload-file", inputs(owner, kind="design-review", confirmed_design="方案", model="Astra", round="leak"),
    ).stderr
    assert "不提模型" in invoke(
        owner, "dispatch", "--kind", "design-review", "--slot", "design-review",
        "--payload-file", inputs(owner, kind="design-review", confirmed_design="方案", effort="high", round="effort"),
    ).stderr
    assert "原文" in invoke(
        owner, "dispatch", "--kind", "design-review", "--slot", "design-review",
        "--payload-file", inputs(owner, kind="design-review", confirmed_design="另一方案", round="mismatch"),
    ).stderr
    queued = route(
        owner, "--external", "design-review", kind="design-review", slot="design-review",
        confirmed_design="方案", round="queued",
    )
    assert queued["status"] == "queued" and queued["write_set"] == []
    assert queued["local"]["target"] == str(owner) and queued["design_commit"] == tip
    assert not queued["model"]
    assert "已有 design-review" in invoke(
        owner, "dispatch", "--kind", "design-review", "--slot", "design-review",
        "--payload-file", inputs(owner, kind="design-review", confirmed_design="方案", round="parallel"),
    ).stderr
    assert not invoke(owner, "claim", "--role", "designer", "--worker-id", "artist").stdout
    claimed = hub(owner, "claim", "--role", "design-review", "--worker-id", "reader")
    assert claimed["shared"]["task_id"] == queued["task_id"]
    from mdf_core.reviewing.prompts import opening
    text = claimed['shared']['payload']['instructions']
    assert text.startswith('公共工程底线') and text.index('handoff_fields=') < text.index(opening('design-review'))
    assert '以资深软件工程师' not in text and text.count('首轮审完') == 1
    queued["worker_id"] = "reader"
    payload(report(owner, queued, monkeypatch))
    assert hub(owner, "release", *ids(queued))["outcome"] == "accepted"
    rejected = invoke(
        owner, "dispatch", "--kind", "design-review", "--slot", "design-review",
        "--payload-file", inputs(owner, kind="design-review", confirmed_design="方案", round="native"),
    )
    assert rejected.returncode and "已有 design-review" in rejected.stderr
    assert sha(owner) == tip and "- [ ] design" in objectives.read_text()


def test_design_review_model_stays_in_its_own_slot(tmp_path, monkeypatch):
    owner, root = delivery(tmp_path, flags=(
        "--design-model", "选择 Astra 或 Sol", "--design-review-model", "选择 Nova，effort high",
    ))
    baseline = route(
        owner, kind="baseline", slot="baseline", model="Astra",
        model_request="选择 Astra 或 Sol", confirmed_design="方案",
    )
    assert baseline["worker_id"] == "native" and baseline["model"] == "Astra"
    (root / "design.md").write_text("# 已确认设计\n\n方案\n")
    objectives = root / "objectives.md"
    objectives.write_text(objectives.read_text().replace("- [x] design", "- [ ] design"))
    commit(owner)
    payload(report(owner, baseline, monkeypatch, output=sha(owner)))
    assert hub(owner, "release", *ids(baseline))["outcome"] == "accepted"
    opts = ["--kind", "design-review", "--slot", "design-review", "--payload-file"]
    borrowed = inputs(owner, kind="design-review", confirmed_design="方案", model="Astra", model_request="选择 Astra 或 Sol")
    assert "须提供冻结" in invoke(owner, "dispatch", *opts, borrowed).stderr
    review = route(
        owner, kind="design-review", slot="design-review", model="Nova",
        model_request="选择 Nova，effort high", confirmed_design="方案", round="review",
    )
    assert review["model"] == "Nova" and review["write_set"] == [] and review["worker_id"] == "native"


def test_baseline_handoff_rejects_more_than_one_commit(tmp_path, monkeypatch):
    owner, root = delivery(tmp_path)
    baseline = route(owner, kind="baseline", slot="baseline", confirmed_design="方案")
    objectives = root / "objectives.md"
    objectives.write_text(objectives.read_text().replace("- [x] design", "- [ ] design"))
    (root / "design.md").write_text("# 已确认设计\n\n方案\n")
    commit(owner)
    (root / "design.md").write_text("# 已确认设计\n\n方案\n\n再一笔\n")
    commit(owner)
    payload(report(owner, baseline, monkeypatch, output=sha(owner)))
    failed = invoke(owner, "release", *ids(baseline))
    assert failed.returncode and "直接子提交" in failed.stderr


def test_missing_design_item_rejects_baseline_handoff_and_review(tmp_path, monkeypatch):
    owner, root = delivery(tmp_path)
    baseline = route(owner, kind="baseline", slot="baseline", confirmed_design="方案")
    objectives = root / "objectives.md"
    text = objectives.read_text()
    assert "- [x] design\n" in text
    objectives.write_text(text.replace("- [x] design\n", ""))
    (root / "design.md").write_text("# 已确认设计\n\n方案\n")
    commit(owner)
    payload(report(owner, baseline, monkeypatch, output=sha(owner)))
    failed = invoke(owner, "release", *ids(baseline))
    assert failed.returncode and "缺少 design" in failed.stderr
    review = invoke(
        owner, "dispatch", "--kind", "design-review", "--slot", "design-review",
        "--payload-file", inputs(owner, kind="design-review", confirmed_design="方案"),
    )
    assert review.returncode and "缺少 design" in review.stderr


def test_design_review_retries_after_failure_and_new_baseline(tmp_path, monkeypatch):
    owner, root = delivery(tmp_path)
    objectives = root / "objectives.md"
    objectives.write_text(objectives.read_text().replace("- [x] design", "- [ ] design"))
    (root / "design.md").write_text("# 已确认设计\n\n方案\n")
    commit(owner)
    baseline = route(owner, kind="baseline", slot="baseline", confirmed_design="方案", round="base")
    (root / "design.md").write_text("# 已确认设计\n\n方案\n\n基线\n")
    commit(owner)
    tip = sha(owner)
    payload(report(owner, baseline, monkeypatch, output=tip))
    assert hub(owner, "release", *ids(baseline))["outcome"] == "accepted"
    failed = route(owner, kind="design-review", slot="design-review", confirmed_design="方案", round="once")
    payload(report(owner, failed, monkeypatch, "failed"))
    retry = route(owner, kind="design-review", slot="design-review", confirmed_design="方案", round="retry")
    assert retry["task_id"] != failed["task_id"] and retry["input_sha"] == tip
    assert hub(owner, "release", *ids(failed))["outcome"] == "cancelled"
    assert "已有 design-review" in invoke(
        owner, "dispatch", "--kind", "design-review", "--slot", "design-review",
        "--payload-file", inputs(owner, kind="design-review", confirmed_design="方案", round="busy"),
    ).stderr
    payload(report(owner, retry, monkeypatch))
    assert hub(owner, "release", *ids(retry))["outcome"] == "accepted"
    assert "已有 design-review" in invoke(
        owner, "dispatch", "--kind", "design-review", "--slot", "design-review",
        "--payload-file", inputs(owner, kind="design-review", confirmed_design="方案", round="again"),
    ).stderr
    revised = route(owner, kind="baseline", slot="baseline", confirmed_design="方案", round="revise")
    (root / "design.md").write_text("# 已确认设计\n\n方案\n\n修订\n")
    commit(owner)
    tip2 = sha(owner)
    payload(report(owner, revised, monkeypatch, output=tip2))
    assert hub(owner, "release", *ids(revised))["outcome"] == "accepted"
    follow = route(owner, kind="design-review", slot="design-review", confirmed_design="方案", round="follow")
    assert follow["input_sha"] == tip2 and follow["design_commit"] == tip2 and follow["task_id"] != retry["task_id"]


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
                              "--reason", "申请接手", "--confirm-stopped", "--yolo", *confirm)
                assert "hub_busy" in busy.stderr
                assert not hub(owner, "status")["active"][join["task_id"]]["yolo"]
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
