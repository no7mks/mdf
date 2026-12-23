"""发布后在同一 release 分支合回 target，final tag 保持固定。"""
from mdf_test_support import *  # noqa: F403
from support_github_flow import commit, publish_release, error_of
from support_pull import squash_pending
from test_publish_stage import release


def test_release_integrates_main_in_same_worktree(python_exe, tmp_path, monkeypatch):
    repo, remote, platform, work = release(python_exe, tmp_path, monkeypatch)
    (work / "src/release.py").write_text("release_change = True\n")
    commit(work)
    published = publish_release(python_exe, work)
    (repo / "src/service.py").write_text("main_change = True\n")
    (repo / "ci.sh").write_text("echo ok\n")
    (repo / "uv.lock").write_text("version = 1\n")
    commit(repo)
    git(repo, "push", "origin", "main")
    blocked = error_of(mdf(python_exe, "pr", "--repo", str(work)))
    assert blocked["error"] == "integration_required"
    assert git(work, "branch", "--show-current").stdout.strip() == "release/1.3.0"
    pending = payload(mdf(python_exe, "incremental-integration", "--repo", str(work)))
    assert not pending["completed"] and not pending["incr_consolidate"]
    assert pending["plan"]["verify"]["action"] == "smart"
    review = pending["plan"]["review"]
    plan = pending["plan"]["review_plan"]
    assert plan["integration"] == review and plan["single_incremental"]
    assert {"ci.sh", "uv.lock"} <= {p for slot in plan["slots"] if "_unowned" in slot["buckets"] for p in slot["paths"]}
    frozen = tmp_path / "review.json"
    frozen.write_text(json.dumps(review))
    rebuilt = payload(mdf(python_exe, "review-prepare", "--repo", str(work), "--paths-file", str(frozen)))["result"]
    assert rebuilt["plan"] == plan
    assert not git(repo, "branch", "--list", "codex/integrate/*").stdout.strip()
    report = "changes/unreleased/1.3.0/incremental-integration-verification-report.json"
    scope = pending["plan"]["verify"]
    result = payload(mdf(python_exe, "verify", "--repo", str(work), "--scope", "smart",
                         *("--module=" + name for name in scope["modules"]), *("--paths=" + p for p in scope["paths"]),
                         "--test", "grep -F 'main_change = True' src/service.py && grep -F 'echo ok' ci.sh && grep -F 'version = 1' uv.lock",
                         "--report-file", report))["result"]
    assert result["modules"] == scope["modules"] and result["selection_hint"]["paths"] == scope["paths"]
    commit(work)
    head = git(work, "rev-parse", "HEAD").stdout.strip()
    payload(mdf(python_exe, "incremental-integration", "--repo", str(work), "--complete", "--reviewed-head", head,
                "--summary", "本轮 incr-cr、verify smart 和 incr-fa 已通过"))
    context = payload(mdf(python_exe, "review-context", "--repo", str(work), "--source", "release/1.3.0",
                          "--head", "HEAD", "--policy-ref", "origin/main"))["result"]
    assert context["kind"] == "release" and context["delivery_base"] == published
    squash_pending(work)
    payload(mdf(python_exe, "pr", "--repo", str(work)))
    platform.merge(1, tmp_path)
    payload(mdf(python_exe, "finish-gitflow", "--repo", str(work)))
    assert git(remote, "rev-parse", "v1.3.0^{commit}").stdout.strip() == published
