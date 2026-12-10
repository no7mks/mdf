"""固定发布区间中 child、直接提交、revert、breaking 以及无 child 发版。"""
import json

import pytest

from mdf_core.foundation.errors import MDFError
from mdf_core.lifecycle.release_commits import entries, validate_notes
from mdf_core.workspace.merge_policy import sha
from mdf_test_support import copy_fixture, git, init_git, mdf, payload, seed_verify_branch, write_unreleased_change
from support_delivery import commit


def included(oid, *, breaking=False):
    return {"sha": oid, "disposition": "included", "category": "Changed", "note": "调整内部服务",
            "breaking": breaking}


def test_mixed_interval_counts_each_landing_and_breaking(tmp_path):
    repo = copy_fixture(tmp_path)
    init_git(repo)
    base = sha(repo, "HEAD")
    git(repo, "checkout", "-b", "feature/health")
    write_unreleased_change(repo, "health")
    commit(repo)
    git(repo, "checkout", "main")
    git(repo, "merge", "--no-ff", "--no-edit", "feature/health")
    child = sha(repo, "HEAD")
    git(repo, "checkout", "-b", "fast/micro")
    (repo / "src/micro.py").write_text("value = 1\n")
    commit(repo, "refactor: 微调")
    git(repo, "checkout", "main")
    git(repo, "merge", "--no-ff", "--no-edit", "fast/micro")
    fast = sha(repo, "HEAD")
    git(repo, "revert", "-m", "1", "--no-edit", fast)
    revert = sha(repo, "HEAD")
    (repo / "src/service.py").write_text("internal = 1\n")
    commit(repo, "feat!: 改变契约")
    breaking = sha(repo, "HEAD")
    (repo / "src/service.py").write_text("internal = 2\n")
    commit(repo, "refactor: 调整\n\nBREAKING CHANGE: 方法签名")
    head = sha(repo, "HEAD")
    rows = entries(repo, base, head)["commits"]
    assert [row["sha"] for row in rows] == [child, fast, revert, breaking, head]
    assert rows[0]["children"] == ["health"] and rows[-2]["breaking"] and rows[-1]["breaking"]
    exclusions = [{"sha": oid, "disposition": "excluded", "reason": "已完整撤回"} for oid in (fast, revert)]
    data = {"base": base, "head": head, "commits": [*exclusions, included(breaking, breaking=True), included(head, breaking=True)]}
    assert validate_notes(repo, data, base, head) == data
    for wrong in ([*data["commits"], included(child)], data["commits"][1:], [*data["commits"], exclusions[0]],
                  [*data["commits"][:-1], included(head)]):
        with pytest.raises(MDFError):
            validate_notes(repo, {**data, "commits": wrong}, base, head)


def test_commit_only_release_writes_archive_and_root_notes(python_exe, tmp_path):
    from pathlib import Path
    from support_github_flow import github_flow_repo
    from mdf_test_support import write_release_objectives
    repo, _ = github_flow_repo(tmp_path, origin=True, previous_release=True)
    base = sha(repo, "v1.2.0")
    service = repo / "src/service.py"
    service.write_text("# 内部说明。\n" + service.read_text())
    commit(repo)
    code = sha(repo, "HEAD")
    from mdf_core.inspection.validate_evidence import fact_documents, frontmatter_evidence
    from mdf_core.foundation.yamlutil import read_frontmatter
    for page in fact_documents(repo):
        if "src/service.py" in frontmatter_evidence(read_frontmatter(page)[0]):
            payload(mdf(python_exe, "evidence-lock", "record", "--repo", str(repo), "--head", code,
                        "--document", str(page.relative_to(repo)), "--evidence", "src/service.py"))
    commit(repo)
    head = sha(repo, "HEAD")
    git(repo, "push", "origin", "master")
    started = payload(mdf(python_exe, "start", "--repo", str(repo), "--kind", "release", "--version", "1.3.0",
                          "--objectives-file", str(write_release_objectives(tmp_path))))
    work = Path(started["worktree"])
    seed_verify_branch(python_exe, work)
    root = work / "changes/unreleased/1.3.0"
    (root / "release-reconciliation.md").write_text("# 发布区间核对\n\n已核对原始平台记录。\n")
    objectives = root / "objectives.md"
    before, after = objectives.read_text().split("- [ ] catch-up", 1)
    objectives.write_text(before.replace("[ ]", "[x]") + "- [ ] catch-up" + after)
    card = {"title": "内部服务", "analogy": "说明", "before": "之前", "after": "之后", "tip": "使用",
            "hot": False, "entries": ["Changed#1"]}
    page = {"project": "项目", "audience": "用户", "title": "标题", "subtitle": "本版", "summary": "说明",
            "groups": [{"id": "release", "label": "变更", "cards": [card]}]}
    (root / "release-notes.json").write_text(json.dumps(page))
    commit(work)
    sync = payload(mdf(python_exe, "catch-up", "--repo", str(work)))
    payload(mdf(python_exe, "catch-up", "--repo", str(work), "--complete", "--reviewed-head", sync["head"], "--summary", "已核对"))
    data = {"base": base, "head": head, "commits": [included(code), {"sha": head, "disposition": "excluded", "reason": "证据锁"}]}
    args = ["consolidate", "--repo", str(work)]
    result = payload(mdf(python_exe, *args, "--release-date", "2026-12-11", "--commit-notes-json", json.dumps(data),
                         "--closures-json", json.dumps([{"id": "bug-CD34", "resolution": "deferred"}]),
                         "--deferred-acceptance-json", json.dumps({"bug-CD34": {"accepted": True, "reason": "本版内部整理",
                                                                              "follow_up": "下版修复"}})))["release"]
    archive = work / "changes/1.3.0"
    assert result["release_set"] == [] and result["semver"]["required_bump"] == "minor"
    assert json.loads((archive / "commit-notes.json").read_text()) == data
    assert "已核对原始平台记录" in (archive / "release-reconciliation.md").read_text()
    assert head in (archive / "release-reconciliation.md").read_text()
    assert "调整内部服务" in (archive / "CHANGE.md").read_text() and "调整内部服务" in (work / "CHANGELOG.md").read_text()
    payload(mdf(python_exe, *args, "--incremental"))
    final = sha(work, "HEAD")
    payload(mdf(python_exe, *args, "--incremental"))
    assert sha(work, "HEAD") == final
    page["groups"][0]["cards"][0]["entries"] = []
    (archive / "release-notes.json").write_text(json.dumps(page))
    commit(work)
    from mdf_core.documents.release_notes import prepare_release_notes
    with pytest.raises(MDFError) as caught:
        prepare_release_notes(work, "1.3.0", required=True)
    assert caught.value.code == "release_notes_audit"
