"""首次冻结失败不得用过期 pending 锁住后续有效 Review。"""
import json
from pathlib import Path

from mdf_core.lifecycle.catchup import state_path
from mdf_core.reviewing.history import pointer_file
from mdf_core.workspace.squash import check
from mdf_test_support import PRP_ID, git, mdf, payload, write_work_objectives
from squash_execute import execute
from support_delivery import commit, local_repo
from support_github_flow import error_of
from support_review import shard
from _support import run
from test_catchup import complete, prepared


def read(path):
    return json.loads(Path(path).read_text())


def save(path, value):
    Path(path).write_text(json.dumps(value))


def sha(repo):
    return git(repo, "rev-parse", "HEAD").stdout.strip()


def ancestor(repo, left, right="HEAD"):
    return run(["git", "merge-base", "--is-ancestor", left, right], cwd=repo).returncode == 0


def finish_review(python_exe, repo, run_dir, *, force=False):
    run_dir = Path(run_dir)
    extra = ("--force",) if force else ()
    payload(mdf(python_exe, "review-packet", "--repo", str(repo), "--output-dir", str(run_dir), *extra))
    for file in run_dir.glob("shard-*.json"):
        packet = read(file)
        row = shard(packet["slot"], packet["rules_sha256"], assigned=packet["assigned_previous_findings"])
        row["packet_sha256"] = packet["packet_sha256"]
        save(run_dir / "reports" / (row["slot_id"] + ".json"), row)
    staged = payload(mdf(python_exe, "review-packet", "--repo", str(repo), "--output-dir", str(run_dir),
                         "--stage", "boundary"))["result"]
    if staged["boundary_required"]:
        page = read(run_dir / "boundary-packet.json")
        body = dict(packet_sha256=page["packet_sha256"], id="boundary", rules_sha256=page["rules_sha256"],
                    checks=[dict(boundary_id=key, result="ok", evidence="src/own.py:1")
                            for key in page["expected_boundary_ids"]],
                    executed=True, independence_degraded=False, findings=[], previous_findings=[], incomplete=[])
        save(run_dir / "reports/boundary.json", body)
    left = read(run_dir / "plan.json")["left"]
    recorded = payload(mdf(python_exe, "review-record", "--repo", str(repo), "--against", left,
                           "--head", sha(repo), "--run-dir", str(run_dir)))
    assert recorded["result"]["recorded"]
    return recorded["result"]


def tick_until_catchup(work, root):
    path = root / "objectives.md"
    text = path.read_text()
    before, after = text.split("- [ ] catch-up", 1)
    path.write_text(before.replace("- [ ]", "- [x]") + "- [ ] catch-up" + after)
    commit(work, "docs: 勾选 catch-up 前置")


def started_feature(python_exe, tmp_path):
    repo = local_repo(tmp_path)
    data = payload(mdf(python_exe, "start", "--repo", str(repo), "--kind", "feature", "--proposal", PRP_ID,
                       "--roster", "solo", "--objectives-file", str(write_work_objectives(tmp_path))))
    work = Path(data["worktree"])
    return work, work / "changes/unreleased/service-health", data["branch"]


def squash_after_review(python_exe, tmp_path):
    work, root, branch = started_feature(python_exe, tmp_path)
    (work / "src/own.py").write_text("own = 1\n")
    commit(work, "feat: first")
    finish_review(python_exe, work, tmp_path / "review-1")
    reviewed = sha(work)
    (work / "src/own.py").write_text("own = 2\n")
    commit(work, "feat: second")
    plan = check(work)
    assert not plan["noop"]
    plan.update(start_commit=plan["floor"], segments=[{"tip": plan["old_tip"], "message": "feat: 整理本地交付"}])
    execute(work.resolve(), plan, False, [])
    execute(work.resolve(), plan, True, [])
    tick_until_catchup(work, root)
    assert not ancestor(work, reviewed)
    return work, root, branch, reviewed


def re_review(python_exe, work, root):
    pointer = read(pointer_file(work, read(root / "delivery.json")))
    finish_review(python_exe, work, Path(pointer["last"]) / "next", force=True)
    return sha(work), pointer


def material_head(work):
    path = work / "docs/system/overview.md"
    path.write_text(path.read_text() + "\n")
    commit(work, "docs: 验证与事实审阅")
    return sha(work)


def test_first_freeze_failure_does_not_leave_stale_pending(python_exe, tmp_path):
    work, _, branch, reviewed = squash_after_review(python_exe, tmp_path)
    failed = error_of(mdf(python_exe, "catch-up", "--repo", str(work)))
    assert failed["error"] == "invalid_review_report" and failed["details"]["reason"] == "not_ancestor"
    assert failed["details"]["left"] == reviewed
    assert not state_path(work, branch).exists()


def test_retry_after_rereview_uses_current_head(python_exe, tmp_path):
    work, root, branch, _ = squash_after_review(python_exe, tmp_path)
    first = mdf(python_exe, "catch-up", "--repo", str(work))
    assert first.returncode != 0
    (work / "src/own.py").write_text("own = 3\n")
    commit(work, "fix: 冻结失败后继续修复")
    reviewed, pointer_before = re_review(python_exe, work, root)
    head = material_head(work)
    assert ancestor(work, reviewed, head)
    ready = payload(mdf(python_exe, "catch-up", "--repo", str(work)))
    assert ready["plan"]["base"] == head
    state = read(state_path(work, branch))
    assert state["base"] == head and state["review_snapshot"]["head"] == head
    pointer_after = read(pointer_file(work, read(root / "delivery.json")))
    assert Path(pointer_after["last"]).is_dir() and Path(pointer_before["last"]).is_dir()
    again = payload(mdf(python_exe, "catch-up", "--repo", str(work)))
    assert again["plan"]["base"] == head and again["head"] == head
    payload(complete(python_exe, work, head))


def test_legacy_unfrozen_pending_recovers_without_manual_git_edit(python_exe, tmp_path):
    work, root, branch, _ = squash_after_review(python_exe, tmp_path)
    stale = sha(work)
    path = state_path(work, branch)
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(json.dumps({"base": stale, "remote": None}))
    (work / "src/own.py").write_text("own = 3\n")
    commit(work, "fix: 冻结失败后继续修复")
    reviewed, _ = re_review(python_exe, work, root)
    head = material_head(work)
    ready = payload(mdf(python_exe, "catch-up", "--repo", str(work)))
    assert ready["plan"]["base"] == head and ready["plan"]["base"] != stale
    assert ancestor(work, reviewed, head)
    assert read(state_path(work, branch))["review_snapshot"]["base"] == head


def test_frozen_pending_keeps_original_base(python_exe, tmp_path, monkeypatch):
    _, _, work, _ = prepared(python_exe, tmp_path, monkeypatch)
    ready = payload(mdf(python_exe, "catch-up", "--repo", str(work)))
    base = ready["plan"]["base"]
    state = read(state_path(work, "release/1.3.0"))
    assert state["review_snapshot"]["base"] == base
    (work / "src/after.py").write_text("after = True\n")
    commit(work)
    resumed = payload(mdf(python_exe, "catch-up", "--repo", str(work)))
    assert resumed["plan"]["base"] == base
    kept = read(state_path(work, "release/1.3.0"))
    assert kept["base"] == base and kept["review_snapshot"]["base"] == base


def test_rereview_still_required_when_review_is_not_ancestor(python_exe, tmp_path):
    work, _, branch, reviewed = squash_after_review(python_exe, tmp_path)
    failed = error_of(mdf(python_exe, "catch-up", "--repo", str(work)))
    retry = error_of(mdf(python_exe, "catch-up", "--repo", str(work)))
    assert failed["details"]["reason"] == retry["details"]["reason"] == "not_ancestor"
    assert retry["details"]["left"] == reviewed
    assert not state_path(work, branch).exists()
