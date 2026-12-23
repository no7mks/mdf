"""普通与发布原模板的 route、CI、合流人工基线及固定对象。"""
import json
from pathlib import Path

import pytest

from mdf_core.foundation.errors import MDFError
from mdf_core.lifecycle.delivery_state import locate
from mdf_core.reviewing.history import manual_baseline
from mdf_test_support import git, mdf, official_objectives, payload
from support_delivery import commit, start_repo, write_change
from support_hub import sha
from support_review import passing
from test_review_integration import packet

REVIEW = "code-review（由 `$mdf code-review` 自勾；报告见 code-review.md）"
CLOSED = "# Code Review\n## 结论\n通过\n## 已采纳\n- 修复失败用例\n## 未解决\n- 无\n"


def original(exe, tmp_path, kind):
    primary, remote = start_repo(tmp_path, previous_release=True)
    file = official_objectives(tmp_path, kind)
    args = ("--version", "1.3.0") if kind == "release" else ("--proposal", "prp-0001")
    opened = payload(mdf(exe, "start", "--repo", str(primary), "--kind", kind, *args, "--objectives-file", str(file)))
    repo = Path(opened["worktree"])
    root, data = locate(repo)
    path = root / "objectives.md"
    assert file.read_bytes() == path.read_bytes()
    before, after = path.read_text().split("- [ ] " + REVIEW)
    path.write_text(before.replace("- [ ]", "- [x]") + "- [ ] " + REVIEW + after)
    (root / "code-review.md").write_text(CLOSED)
    (root / "fact-audit.md").write_text("# 事实\n\n已核实。\n")
    (root / "design.md").write_text("# 设计\n\n已确认。\n")
    (root / "design-policy.json").write_text(json.dumps(dict(protected_paths=["tests/"], suites=["billing"])))
    (repo / "src/service.py").write_text("value = 1\n")
    write_change(repo, data["branch"], data["slug"])
    commit(repo)
    payload(mdf(exe, "verify", "branch", "--repo", str(repo)))
    commit(repo)
    return repo, remote, path, data


def context(exe, tmp_path, repo, data, head):
    ctx = tmp_path / "context.json"
    policy = "master" if data["branch"].startswith("release/") else "develop"
    result = payload(mdf(exe, "review-context", "--repo", str(repo), "--source", data["branch"], "--head", head,
                         "--policy-ref", policy, "--output-file", str(ctx)))["result"]
    assert Path(result["output_file"]) == ctx.resolve()
    return json.loads(ctx.read_text())


def check(exe, tmp_path, ctx, decision):
    report = tmp_path / "review.json"
    report.write_text(json.dumps(dict(passing(ctx), decision=decision)))
    return mdf(exe, "review-report-check", "--context-file", str(tmp_path / "context.json"), "--report-file", str(report))


@pytest.mark.parametrize("kind", ["feature", "release"])
def test_template_fixed_commits_and_manual_packet(python_exe, tmp_path, kind):
    exe = python_exe
    repo, remote, path, data = original(exe, tmp_path, kind)
    pending = path.read_text()
    route = ("delivery", "route", "--repo", str(repo))
    assert payload(mdf(exe, *route))["result"]["next"] == "code-review"
    left = sha(repo)
    ticked = pending.replace("- [ ] " + REVIEW, "- [x] " + REVIEW)
    assert sum(a != b for a, b in zip(ticked, pending, strict=True)) == 1
    path.write_text(ticked)
    commit(repo)
    right = sha(repo)
    assert payload(mdf(exe, *route))["result"]["next"] == "verify branch"
    ctx = context(exe, tmp_path, repo, data, left)
    assert len(ctx["incomplete"]) == 1 and "code-review" in ctx["incomplete"][0]
    assert check(exe, tmp_path, ctx, "pass").returncode == 1
    with pytest.raises(MDFError, match="清单"):
        manual_baseline(repo, data, left)
    path.write_text(ticked.replace(REVIEW, "code-review"))
    commit(repo)
    bare = sha(repo)
    path.write_text(pending)
    git(repo, "add", "--", str(path))
    assert payload(mdf(exe, *route))["result"]["next"] == "code-review"
    for head in (right, bare):
        ctx = context(exe, tmp_path, repo, data, head)
        assert ctx["incomplete"] == []
        assert payload(check(exe, tmp_path, ctx, "pass"))["result"]["valid"]
        manual_baseline(repo, data, head)
    path.write_text(ticked.replace("- [ ] verify branch", "- [x] verify branch").replace("- [ ] fact audit", "- [x] fact audit"))
    commit(repo)
    base = sha(repo)
    git(repo, "push", "origin", "HEAD")
    peer = tmp_path / "peer"
    git(tmp_path, "clone", "--branch", data["branch"], str(remote), str(peer))
    (peer / "src/peer.py").write_text("added = True\n")
    commit(peer)
    git(peer, "push", "origin", "HEAD")
    plan = payload(mdf(exe, "catch-up", "--repo", str(repo)))["plan"]
    assert plan["base"] == base and plan["review"]["action"] == "focused"
    frozen = tmp_path / "paths.json"
    frozen.write_text(json.dumps(plan["review"]))
    opts = ("--single-incremental", "--against", base, "--paths-file", str(frozen))
    assert "缺少必需父轮" in packet(exe, repo, tmp_path / "next", *opts).stderr
    run = tmp_path / "manual"
    payload(packet(exe, repo, run, *opts))
    assert json.loads((run / "plan.json").read_text())["plan"]["history_verified"] is False


def test_context_explains_incomplete_steps_and_keeps_other_checks(python_exe, tmp_path):
    exe = python_exe
    repo, _, path, data = original(exe, tmp_path, "feature")
    heading = "## 步骤\n"
    done = "* [X] code-review\n"
    cases = [
        (done, "缺少 ##"), (heading + "说明\n", "没有有效任务"), (heading + done + heading, "重复"),
        (heading + done * 2, "2、3"), (heading + done + "- [ ] code-review （说明）", "2、3"),
        (heading + "- [x] code-review extra\n", "缺少 code-review"),
        (heading + "```\n" + done + "```\n<!--\n" + done + "-->\n- [ ] code-review\n## 引用\n" + done, "未勾选"),
    ]
    for text, reason in cases:
        path.write_text(text)
        commit(repo)
        ctx = context(exe, tmp_path, repo, data, sha(repo))
        assert len(ctx["incomplete"]) == 1 and reason in ctx["incomplete"][0]
        for decision in ("pass", "changes_requested"):
            assert "needs-review" in check(exe, tmp_path, ctx, decision).stderr
        for decision in ("needs-review", "error"):
            assert payload(check(exe, tmp_path, ctx, decision))["result"]["decision"] == decision
        with pytest.raises(MDFError, match="清单"):
            manual_baseline(repo, data, sha(repo))
        if reason in {"重复", "2、3", "没有有效任务", "缺少 ##"}:
            assert "invalid_objectives" in mdf(exe, "delivery", "route", "--repo", str(repo)).stderr
    path.write_text(heading + done)
    review = path.with_name("code-review.md")
    review.write_text(CLOSED.replace("- 无", "- 待处理"))
    commit(repo)
    assert context(exe, tmp_path, repo, data, sha(repo))["incomplete"] == []
    with pytest.raises(MDFError, match="清单"):
        manual_baseline(repo, data, sha(repo))
    review.unlink()
    path.write_text(heading + "- [ ] code-review\n")
    path.with_name("verification-report.json").write_text("{}")
    commit(repo)
    missing = context(exe, tmp_path, repo, data, sha(repo))["incomplete"]
    assert all(any(name in gap for gap in missing) for name in ("code-review.md", "未勾选", "verification-report.json"))
    with pytest.raises(MDFError):
        manual_baseline(repo, data, sha(repo))


def test_detached_archived_release_reads_only_fixed_blobs(python_exe, tmp_path):
    exe = python_exe
    repo, _, path, data = original(exe, tmp_path, "release")
    archive = repo / "changes/1.3.0"
    path.parent.rename(archive)
    saved = archive / "objectives.md"
    saved.write_text(saved.read_text().replace("- [ ] " + REVIEW, "* [X] " + REVIEW))
    commit(repo)
    fixed = sha(repo)
    clone = tmp_path / "detached"
    git(tmp_path, "clone", "--no-local", str(repo), str(clone))
    git(clone, "checkout", "--detach", fixed)
    git(clone, "branch", "master", "origin/master")
    current = clone / saved.relative_to(repo)
    current.write_text("## 步骤\n- [ ] code-review\n")
    git(clone, "add", "--", str(current))
    ctx = context(exe, tmp_path, clone, data, fixed)
    assert not ctx["incomplete"] and ctx["artifacts"]["changes/1.3.0/objectives.md"] == saved.read_text()
    manual_baseline(clone, data, fixed)
    current.unlink()
    current.symlink_to("code-review.md")
    commit(clone)
    bad = mdf(exe, "review-context", "--repo", str(clone), "--source", data["branch"], "--head", sha(clone), "--policy-ref", "master")
    assert bad.returncode and "invalid_review_context" in bad.stderr


def test_hidden_closing_parenthesis_never_proves_review(python_exe, tmp_path):
    repo, _, path, data = original(python_exe, tmp_path, "feature")
    path.write_text("## 步骤\n- [x] code-review（说明 <!-- 示例）\n-->\n- [ ] verify branch\n")
    commit(repo)
    ctx = context(python_exe, tmp_path, repo, data, sha(repo))
    assert any("缺少 code-review" in gap for gap in ctx["incomplete"])
    with pytest.raises(MDFError, match="清单"):
        manual_baseline(repo, data, sha(repo))
