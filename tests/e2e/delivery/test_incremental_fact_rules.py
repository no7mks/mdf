"""增量 Fact 在规则变更时给出固定 base 的 against 入口。"""
import json
import shutil
from pathlib import Path

import pytest

from mdf_test_support import FIXTURE, git, mdf, payload
from support_delivery import commit
from test_incremental_plan import merge, plan, started, tick_fact, upstream


ARGV = ["fact-audit", "--repo", ".", "--against"]


def agents_text(repo):
    return (repo / "AGENTS.md").read_text() + "\n推送前须获得授权。\n"


def run_argv(python_exe, work, fact):
    return payload(mdf(python_exe, fact["audit_argv"][0], "--repo", str(work), *fact["audit_argv"][3:]))


def test_upstream_agents_only_plan_emits_against_argv(python_exe, tmp_path):
    repo, work, root = started(python_exe, tmp_path)
    tick_fact(work, root)
    upstream(repo, "AGENTS.md", agents_text(repo))
    merge(work)
    result = plan(python_exe, work)
    fact = result["fact"]
    assert fact["action"] == "audit"
    assert fact["implementation"] == [] and fact["facts"] == []
    assert fact["rules_changed"] == ["AGENTS.md"]
    assert fact["audit_argv"] == [*ARGV, result["base"]]
    empty = mdf(python_exe, "fact-audit", "--repo", str(work), "--scope", "paths")
    typed = mdf(python_exe, "fact-audit", "--repo", str(work), "--scope", "paths", "--document-path", "AGENTS.md")
    impl = mdf(python_exe, "fact-audit", "--repo", str(work), "--scope", "paths", "--implementation-path", "AGENTS.md")
    mixed = mdf(python_exe, "fact-audit", "--repo", str(work), "--against", result["base"], "--scope", "paths")
    assert empty.returncode == 2 and typed.returncode == 2 and impl.returncode == 2 and mixed.returncode != 0
    ran = run_argv(python_exe, work, fact)
    assert ran["ok"] is True and ran["mode"] == "against" and ran["semantic_review"] is True
    assert ran["skip_audit"] is False and ran["result"]["against"] == result["base"]
    assert "AGENTS.md" in ran["result"]["paths"] and "推送前须获得授权。" in ran["result"]["diff"]
    quick = payload(mdf(python_exe, "fact-audit", "--repo", str(work), "--against", result["base"], "--quick"))
    assert quick["semantic_review"] is False


def test_local_agents_only_plan_emits_against_argv(python_exe, tmp_path):
    _, work, root = started(python_exe, tmp_path)
    tick_fact(work, root)
    (work / "AGENTS.md").write_text(agents_text(work))
    commit(work, "docs: 本分支仅改规则")
    result = plan(python_exe, work)
    fact = result["fact"]
    assert fact["implementation"] == [] and fact["facts"] == []
    assert fact["rules_changed"] == ["AGENTS.md"] and fact["audit_argv"][-1] == result["base"]
    ran = run_argv(python_exe, work, fact)
    assert "AGENTS.md" in ran["result"]["paths"]


def test_implementation_only_keeps_paths_dispatch(python_exe, tmp_path):
    _, work, root = started(python_exe, tmp_path)
    tick_fact(work, root)
    (work / "src/service.py").write_text("VALUE = 2\n")
    commit(work, "fix: 仅改实现")
    fact = plan(python_exe, work)["fact"]
    assert fact["action"] == "audit" and fact["implementation"] == ["src/service.py"]
    assert fact["rules_changed"] == [] and "audit_argv" not in fact
    paths = mdf(python_exe, "fact-audit", "--repo", str(work), "--scope", "paths",
                "--implementation-path", "src/service.py")
    body = json.loads(paths.stdout)
    assert paths.returncode in {0, 2} and "audit.scope" not in {row["code"] for row in body["findings"]}
    assert body["implementation_paths"] == ["src/service.py"]


def test_no_increment_still_skips_fact(python_exe, tmp_path):
    _, work, root = started(python_exe, tmp_path)
    tick_fact(work, root)
    fact = plan(python_exe, work)["fact"]
    assert fact["action"] == "skip" and "audit_argv" not in fact


@pytest.mark.parametrize("declared", ["./.agents/rules/design.md", ".agents//rules/./design.md"])
def test_normalized_custom_rule_paths_hit_changed_file(python_exe, tmp_path, declared):
    _, work, root = started(python_exe, tmp_path)
    rule = work / ".agents/rules/design.md"
    rule.parent.mkdir(parents=True)
    rule.write_text("设计须记录边界。\n")
    manifest = work / ".mdf/manifest.yaml"
    manifest.write_text(manifest.read_text() + f"rules:\n  design: {declared}\n")
    commit(work, "docs: 声明自定义规则")
    tick_fact(work, root)
    rule.write_text("设计须记录边界与回滚。\n")
    commit(work, "docs: 只改自定义规则")
    result = plan(python_exe, work)
    fact = result["fact"]
    assert fact["rules_changed"] == [".agents/rules/design.md"]
    assert fact["audit_argv"][-1] == result["base"]
    ctx = run_argv(python_exe, work, fact)["result"]
    assert ".agents/rules/design.md" in ctx["paths"]
    assert any(row["path"] == ".agents/rules/design.md" and row["stage"] == "design" and row.get("present")
               for row in ctx["rules"]["project"]["worktree"])
    assert ctx["rules_sha256"] and ctx["context_sha256"]


def test_conflict_resolution_agents_only_audits_fact_without_changing_review(python_exe, tmp_path):
    from support_delivery import local_repo
    from mdf_test_support import write_work_objectives, PRP_ID
    repo = local_repo(tmp_path)
    git(repo, "checkout", "-q", "develop")
    (repo / "docs/note.md").write_text("base\n")
    commit(repo, "docs: 冲突页")
    git(repo, "checkout", "-q", "master")
    git(repo, "merge", "-q", "--ff-only", "develop")
    data = payload(mdf(python_exe, "start", "--repo", str(repo), "--kind", "feature", "--proposal", PRP_ID,
                       "--roster", "solo", "--objectives-file", str(write_work_objectives(tmp_path))))
    work, root = Path(data["worktree"]), Path(data["worktree"]) / "changes/unreleased/service-health"
    tick_fact(work, root)
    (work / "docs/note.md").write_text("feature\n")
    commit(work, "docs: 本分支说明")
    upstream(repo, "docs/note.md", "upstream\n")
    merge(work, resolve={"docs/note.md": "resolved\n", "AGENTS.md": agents_text(work)})
    result = plan(python_exe, work)
    assert result["review"]["action"] == "skip" and result["verify"]["action"] == "skip"
    assert result["fact"]["action"] == "audit" and result["fact"]["rules_changed"] == ["AGENTS.md"]
    assert result["fact"]["audit_argv"][-1] == result["base"]


def test_reverted_agents_change_still_requires_rule_audit(python_exe, tmp_path):
    _, work, root = started(python_exe, tmp_path)
    base_text = (work / "AGENTS.md").read_text()
    tick_fact(work, root)
    (work / "AGENTS.md").write_text(agents_text(work))
    commit(work, "docs: 改规则")
    (work / "AGENTS.md").write_text(base_text)
    commit(work, "docs: 撤销规则")
    fact = plan(python_exe, work)["fact"]
    assert fact["action"] == "audit" and fact["rules_changed"] == ["AGENTS.md"]
    assert fact["audit_argv"][-1] == plan(python_exe, work)["base"]


def test_fact_conflict_keeps_update_required_without_argv(python_exe, tmp_path):
    repo, work, root = started(python_exe, tmp_path)
    tick_fact(work, root)
    api = work / "docs/system/interfaces/api.md"
    api.write_text(api.read_text() + "\n本分支补充。\n")
    (work / "AGENTS.md").write_text(agents_text(work))
    commit(work, "docs: 本分支事实与规则")
    upstream(repo, "docs/system/interfaces/api.md",
             (repo / "docs/system/interfaces/api.md").read_text() + "\n上游补充。\n")
    merge(work, resolve={"docs/system/interfaces/api.md": api.read_text() + "\n合流补充。\n"})
    fact = plan(python_exe, work)["fact"]
    assert fact["action"] == "update_required" and "audit_argv" not in fact
    assert "AGENTS.md" in fact["rules_changed"]
    api.write_text(api.read_text() + "\n已按冲突更新。\n")
    commit(work, "docs: 更新冲突事实页")
    again = plan(python_exe, work)["fact"]
    assert again["action"] == "update_required" and "audit_argv" not in again


def test_dirty_manifest_does_not_change_frozen_fact(python_exe, tmp_path):
    _, work, root = started(python_exe, tmp_path)
    tick_fact(work, root)
    (work / "src/service.py").write_text("VALUE = 3\n")
    commit(work, "fix: 实现")
    before = plan(python_exe, work)["fact"]
    manifest = work / ".mdf/manifest.yaml"
    manifest.write_text(manifest.read_text() + "rules:\n  design: .agents/rules/design.md\n")
    after = plan(python_exe, work)["fact"]
    assert after == before
    dirty = mdf(python_exe, "incremental-integration", "--repo", str(work))
    assert dirty.returncode != 0


def test_missing_base_manifest_rejects_preview_and_formal_plan(python_exe, tmp_path):
    repo, work, root = started(python_exe, tmp_path)
    tick_fact(work, root)
    delivery = json.loads((root / "delivery.json").read_text())
    branch = delivery["branch"]
    plain = tmp_path / "plain"
    plain.mkdir()
    git(plain, "init", "-b", "master")
    (plain / "README.md").write_text("plain\n")
    git(plain, "add", ".")
    git(plain, "commit", "-m", "plain")
    missing = git(plain, "rev-parse", "HEAD").stdout.strip()
    for path in FIXTURE.rglob("*"):
        if path.is_file():
            target = plain / path.relative_to(FIXTURE)
            target.parent.mkdir(parents=True, exist_ok=True)
            shutil.copy2(path, target)
        dest = plain / root.relative_to(work)
    dest.mkdir(parents=True, exist_ok=True)
    for name in ("delivery.json", "objectives.md"):
        shutil.copy2(root / name, dest / name)
    git(plain, "checkout", "-b", branch)
    git(plain, "add", ".")
    git(plain, "commit", "-m", "init mdf")
    delivery["start_commit"] = missing
    (dest / "delivery.json").write_text(json.dumps(delivery))
    git(plain, "add", str(dest / "delivery.json"))
    git(plain, "commit", "-m", "docs: 固定交付起点")
    preview = mdf(python_exe, "incremental-integration-plan", "--repo", str(plain), "--base", missing)
    assert preview.returncode != 0
    assert "缺少" in (preview.stdout + preview.stderr)


@pytest.mark.parametrize("stage", ["design", "code-review"])
@pytest.mark.parametrize("directory", [".agents/rules", "docs/system"])
def test_review_verify_and_fact_use_same_rule_target(python_exe, tmp_path, stage, directory):
    from mdf_core.reviewing.prepare import rule_changes
    _, work, root = started(python_exe, tmp_path)
    manifest = work / ".mdf/manifest.yaml"
    base = manifest.read_text()
    rule = work / directory / "rule.md"
    rule.parent.mkdir(parents=True, exist_ok=True)
    rule.write_text("条款\n")
    relative = rule.relative_to(work).as_posix()
    for raw in (relative, "./" + relative, relative.replace("/", "//")):
        manifest.write_text(base + f"rules:\n  {stage}: {raw}\n")
        commit(work)
        left = git(work, "rev-parse", "HEAD").stdout.strip()
        rule.write_text(rule.read_text() + "新条款\n")
        commit(work)
        result = plan(python_exe, work, "--base", left)
        assert "rules_or_contract_changed" in result["review"]["reasons"]
        assert result["verify"]["action"] == "smart"
        assert result["fact"]["rules_changed"] == [relative]
        assert rule_changes(work, left, result["head"], False) == (stage == "code-review")
