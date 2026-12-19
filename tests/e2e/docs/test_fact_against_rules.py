"""against 将规则、双重身份实现与无归属源码纳入可核验范围。"""
import json
from pathlib import Path

import pytest

from mdf_test_support import git, mdf, payload
from mdf_core.foundation.errors import MDFError
from mdf_core.reviewing.fact_context import fact_context
from mdf_core.reviewing.fact_report import validate_fact_report
from test_commit_fact_audit import commit, repository, report_for
from test_fact_inputs import report_files


def uncovered(ctx):
    return {(row["code"], row["path"]) for row in ctx["audit"]["warnings"] if row["code"] == "audit.uncovered"}


def check_report(python_exe, repo, tmp_path, ctx, report=None):
    context_file, report_file = tmp_path / "context.json", tmp_path / "report.json"
    context_file.write_text(json.dumps(ctx))
    report_file.write_text(json.dumps(report or report_for(ctx)))
    return mdf(python_exe, "fact-audit-report-check", "--repo", str(repo),
               "--context-file", str(context_file), "--report-file", str(report_file))


def declare_rule(repo, declared, content="设计规则\n"):
    path = repo / ".agents/rules/design.md"
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(content)
    manifest = repo / ".mdf/manifest.yaml"
    manifest.write_text(manifest.read_text() + f"rules:\n  design: {declared}\n")
    return path


@pytest.mark.parametrize("target", [".mdf/manifest.yaml", ".mdf/modules.yaml", "AGENTS.md"])
def test_rule_only_change_enters_paths_and_rejects_empty_pass(python_exe, tmp_path, target):
    repo, base = repository(tmp_path)
    path = repo / target
    path.write_text(path.read_text() + "\n# rule change\n")
    commit(repo)
    ctx = payload(mdf(python_exe, "fact-audit", "--repo", str(repo), "--against", base))["result"]
    assert target in ctx["paths"] and f"diff --git a/{target} b/{target}" in ctx["diff"]
    empty = report_for(ctx)
    empty["paths"] = []
    empty["decision"] = "pass"
    omitted = report_for(ctx)
    omitted["paths"] = [p for p in omitted["paths"] if p != target]
    omitted["decision"] = "pass"
    assert check_report(python_exe, repo, tmp_path, ctx, empty).returncode != 0
    assert check_report(python_exe, repo, tmp_path, ctx, omitted).returncode != 0
    checked = payload(check_report(python_exe, repo, tmp_path, ctx))
    assert checked["result"]["valid"] is True


def test_custom_rule_only_change_enters_review(python_exe, tmp_path):
    repo, _ = repository(tmp_path)
    path = declare_rule(repo, ".agents/rules/design.md")
    base = commit(repo)
    path.write_text("设计规则已更新\n")
    commit(repo)
    ctx = fact_context(repo, base)
    assert ".agents/rules/design.md" in ctx["paths"]
    assert "设计规则已更新" in ctx["diff"]
    report = report_for(ctx)
    report["paths"] = [p for p in report["paths"] if p != ".agents/rules/design.md"]
    with pytest.raises(MDFError):
        validate_fact_report(ctx, report)


def test_ignored_agents_still_requires_rule_review(python_exe, tmp_path):
    repo, _ = repository(tmp_path)
    modules = repo / ".mdf/modules.yaml"
    modules.write_text(modules.read_text().replace('      - "src/**"', '      - "src/**"\n      - "AGENTS.md"')
                       .replace("    ignore: []",
                                "    ignore:\n      - pattern: AGENTS.md\n        reason: 风格豁免"))
    base = commit(repo)
    (repo / "AGENTS.md").write_text((repo / "AGENTS.md").read_text() + "\n忽略后仍须审规则。\n")
    commit(repo)
    ctx = fact_context(repo, base)
    assert "AGENTS.md" in ctx["paths"] and "忽略后仍须审规则。" in ctx["diff"]
    assert any(row["path"] == "AGENTS.md" and row["reason"] == "风格豁免" for row in ctx["ignored"])
    report = report_for(ctx)
    report["paths"] = []
    report["decision"] = "pass"
    assert check_report(python_exe, repo, tmp_path, ctx, report).returncode != 0


def test_custom_rule_change_and_retarget_keep_both_texts(tmp_path):
    repo, _ = repository(tmp_path)
    rules = repo / ".agents/rules"
    rules.mkdir(parents=True)
    (rules / "old.md").write_text("旧规则\n")
    (rules / "new.md").write_text("新规则\n")
    manifest = repo / ".mdf/manifest.yaml"
    manifest.write_text(manifest.read_text() + "rules:\n  design: .agents/rules/old.md\n")
    base = commit(repo)
    manifest.write_text(manifest.read_text().replace(".agents/rules/old.md", ".agents/rules/new.md"))
    commit(repo)
    ctx = fact_context(repo, base)
    assert ".mdf/manifest.yaml" in ctx["paths"]
    texts = {(row["stage"], row["path"], row.get("content")) for row in ctx["rules"]["project"]["base"]
             + ctx["rules"]["project"]["worktree"] if row.get("present")}
    assert ("design", ".agents/rules/old.md", "旧规则\n") in texts
    assert ("design", ".agents/rules/new.md", "新规则\n") in texts
    absent = [row for row in ctx["rules"]["project"]["worktree"] if row["path"] == ".agents/rules/old.md"]
    assert absent and absent[0]["present"] is False


def test_deleted_and_renamed_custom_rules_keep_diff(tmp_path):
    repo, _ = repository(tmp_path)
    path = declare_rule(repo, ".agents/rules/design.md", "将被删除\n")
    base = commit(repo)
    path.unlink()
    manifest = repo / ".mdf/manifest.yaml"
    manifest.write_text(manifest.read_text().replace("rules:\n  design: .agents/rules/design.md\n", ""))
    commit(repo)
    deleted = fact_context(repo, base)
    assert ".agents/rules/design.md" in deleted["paths"]
    repo, _ = repository(tmp_path / "rename")
    path = declare_rule(repo, ".agents/rules/design.md", "改名规则\n")
    base = commit(repo)
    path.rename(path.with_name("renamed.md"))
    manifest = repo / ".mdf/manifest.yaml"
    manifest.write_text(manifest.read_text().replace(".agents/rules/design.md", ".agents/rules/renamed.md"))
    commit(repo)
    renamed = fact_context(repo, base)
    assert {".agents/rules/design.md", ".agents/rules/renamed.md"} <= set(renamed["paths"])


def test_tampered_rule_fingerprint_is_rejected(tmp_path):
    repo, _ = repository(tmp_path)
    path = declare_rule(repo, ".agents/rules/design.md")
    base = commit(repo)
    path.write_text("设计规则 v2\n")
    commit(repo)
    ctx = fact_context(repo, base)
    report = report_for(ctx)
    ctx["rules"]["project"]["worktree"][0]["content"] = "伪造\n"
    with pytest.raises(MDFError, match="指纹"):
        validate_fact_report(ctx, report)


def test_unowned_script_and_agents_both_enter_paths(python_exe, tmp_path):
    repo, base = repository(tmp_path)
    (repo / "deploy.py").write_text("print(1)\n")
    (repo / "AGENTS.md").write_text((repo / "AGENTS.md").read_text() + "\n同时改脚本。\n")
    commit(repo)
    ctx = fact_context(repo, base)
    assert {"deploy.py", "AGENTS.md"} <= set(ctx["paths"])
    assert "deploy.py" in ctx["diff"] and "AGENTS.md" in ctx["diff"]
    assert "deploy.py" not in ctx["implementation_paths"]
    assert ("audit.uncovered", "deploy.py") not in uncovered(ctx)
    report = report_for(ctx)
    report["paths"] = [p for p in report["paths"] if p != "deploy.py"]
    report["decision"] = "pass"
    assert check_report(python_exe, repo, tmp_path, ctx, report).returncode != 0


def test_owned_root_script_reports_uncovered(tmp_path):
    repo, _ = repository(tmp_path)
    modules = repo / ".mdf/modules.yaml"
    modules.write_text(modules.read_text().replace('      - "src/**"', '      - "src/**"\n      - "deploy.py"'))
    base = commit(repo)
    (repo / "deploy.py").write_text("print(1)\n")
    commit(repo)
    ctx = fact_context(repo, base)
    assert "deploy.py" in ctx["implementation_paths"]
    assert ("audit.uncovered", "deploy.py") in uncovered(ctx)


@pytest.mark.parametrize("kind,target", [
    ("contracts", "docs/README.md"),
    ("contracts", "docs/contracts/http.md"),
    ("sourceset", "docs/README.md"),
])
def test_document_implementation_keeps_paths_uncovered(python_exe, tmp_path, kind, target):
    repo, _ = repository(tmp_path)
    path = repo / target
    path.parent.mkdir(parents=True, exist_ok=True)
    if not path.exists():
        path.write_text("# HTTP\n")
        git(repo, "add", target)
    modules = repo / ".mdf/modules.yaml"
    text = modules.read_text()
    if kind == "contracts":
        text = text.replace("    ignore: []", f"    contracts: [{target}]\n    ignore: []", 1)
    else:
        text = text.replace('      - "src/**"', f'      - "src/**"\n      - "{target}"')
    modules.write_text(text)
    base = commit(repo)
    path.write_text(path.read_text() + "\nchanged\n")
    commit(repo)
    against = fact_context(repo, base)
    paths = payload(mdf(python_exe, "fact-audit", "--repo", str(repo), "--scope", "paths",
                        "--implementation-path", target))
    path_warnings = {(row["code"], row["path"]) for row in paths["warnings"]}
    assert target in against["implementation_paths"]
    assert target in against["audit"]["implementation_paths"]
    assert ("audit.uncovered", target) in uncovered(against)
    assert ("audit.uncovered", target) in path_warnings
    assert len([row for row in against["audit"]["warnings"] if row["code"] == "audit.uncovered"
                and row["path"] == target]) == 1
    if kind == "contracts":
        assert not any(row["path"] == target for row in against["ignored"])
    omitted = report_for(against)
    omitted["implementation_paths"] = []
    omitted["decision"] = "needs-review"
    omitted["incomplete"] = ["漏实现组"]
    checked = payload(check_report(python_exe, repo, tmp_path, against, omitted))
    assert checked["result"]["decision"] != "pass"


def test_agents_contract_remains_invalid(python_exe, tmp_path):
    repo, base = repository(tmp_path)
    modules = repo / ".mdf/modules.yaml"
    modules.write_text(modules.read_text().replace("    ignore: []", "    contracts: [AGENTS.md]\n    ignore: []", 1))
    commit(repo)
    ctx = fact_context(repo, base)
    assert any(row["code"] == "modules.contracts_invalid" for row in ctx["audit"]["findings"])


def test_mixed_rule_change_detects_stale_runbook(tmp_path):
    repo, _ = repository(tmp_path)
    runbook = repo / "docs/system/operations/runbook.md"
    runbook.write_text(runbook.read_text().replace("path: src/service.py", "path: AGENTS.md")
                       + "\n推送无需授权。\n")
    base = commit(repo)
    (repo / "AGENTS.md").write_text((repo / "AGENTS.md").read_text() + "\n推送前须获得授权。\n")
    (repo / "src/config.yaml").write_text("enabled: true\n")
    api = repo / "docs/system/interfaces/api.md"
    api.write_text(api.read_text() + "\n补充接口说明。\n")
    commit(repo)
    ctx = fact_context(repo, base)
    assert "docs/system/operations/runbook.md" in ctx["document_paths"]
    assert any(row["code"] == "evidence.stale" and row["path"] == "docs/system/operations/runbook.md"
               for row in ctx["audit"]["findings"])
    assert ("audit.uncovered", "src/config.yaml") in uncovered(ctx)
    assert "AGENTS.md" in ctx["paths"] and "src/config.yaml" in ctx["paths"]
    assert "docs/system/interfaces/api.md" in ctx["paths"]


def test_against_without_historical_manifest_keeps_new_files(tmp_path):
    repo = tmp_path / "repo"
    repo.mkdir()
    git(repo, "init", "-b", "master")
    (repo / "src").mkdir()
    (repo / "src/app.py").write_text("VALUE = 1\n")
    git(repo, "add", ".")
    git(repo, "commit", "-m", "plain")
    base = git(repo, "rev-parse", "HEAD").stdout.strip()
    fixture = repository(tmp_path / "fixture")[0]
    for path in fixture.rglob("*"):
        if path.is_file() and ".git" not in path.parts:
            target = repo / path.relative_to(fixture)
            target.parent.mkdir(parents=True, exist_ok=True)
            target.write_bytes(path.read_bytes())
    git(repo, "add", ".")
    git(repo, "commit", "-m", "init mdf")
    (repo / "src/app.py").write_text("VALUE = 2\n")
    commit(repo)
    ctx = fact_context(repo, base)
    assert ctx["against"] == base and "src/app.py" in ctx["paths"]
    assert ".mdf/manifest.yaml" in ctx["paths"]
    assert ctx["rules"]["project"]["base"] == []


def test_quick_against_is_not_semantic_pass(python_exe, tmp_path):
    repo, base = repository(tmp_path)
    (repo / "AGENTS.md").write_text((repo / "AGENTS.md").read_text() + "\n仅规则。\n")
    commit(repo)
    quick = payload(mdf(python_exe, "fact-audit", "--repo", str(repo), "--against", base, "--quick"))
    assert quick["semantic_review"] is False and quick["mode"] == "quick"
    mixed = mdf(python_exe, "fact-audit", "--repo", str(repo), "--against", base, "--scope", "paths")
    full = mdf(python_exe, "fact-audit", "--repo", str(repo), "--scope", "full")
    dirty = repo / "src/service.py"
    dirty.write_text("dirty = True\n")
    against_dirty = payload(mdf(python_exe, "fact-audit", "--repo", str(repo), "--against", base))
    assert mixed.returncode != 0
    assert full.returncode in {0, 2}
    assert "src/service.py" in against_dirty["result"]["paths"]


def test_h2_replay_of_h1_report_fails_after_material_commit(python_exe, tmp_path):
    repo, base = repository(tmp_path)
    objectives = repo / "changes/unreleased/candidate/objectives.md"
    objectives.parent.mkdir(parents=True)
    objectives.write_text("# objectives\n")
    commit(repo)
    h1_base = git(repo, "rev-parse", "HEAD").stdout.strip()
    (repo / "AGENTS.md").write_text((repo / "AGENTS.md").read_text() + "\nH1 审阅。\n")
    objectives.write_text("# objectives\n- [x] fact\n")
    commit(repo)
    ctx = fact_context(repo, base)
    assert "changes/unreleased/candidate/objectives.md" in ctx["paths"] or \
        "changes/unreleased/candidate/objectives.md" in ctx["diff"]
    context_file, report_file = report_files(tmp_path, ctx)
    first = payload(mdf(python_exe, "fact-audit-report-check", "--repo", str(repo),
                        "--context-file", context_file, "--report-file", report_file))
    assert first["result"]["valid"] is True
    folder = repo / "changes/unreleased/candidate"
    (folder / "fact-audit.md").write_text("# 本轮记录\n")
    commit(repo)
    replay = mdf(python_exe, "fact-audit-report-check", "--repo", str(repo),
                 "--context-file", context_file, "--report-file", report_file)
    assert replay.returncode != 0
    tampered = json.loads(Path(context_file).read_text())
    tampered["worktree_sha256"] = "0" * 64
    (tmp_path / "bad-context.json").write_text(json.dumps(tampered))
    assert mdf(python_exe, "fact-audit-report-check", "--repo", str(repo),
               "--context-file", str(tmp_path / "bad-context.json"),
               "--report-file", report_file).returncode != 0
    assert h1_base


def _owned_temp(repo):
    path = repo / "src/temp_del.py"
    path.write_text("VALUE = 1\n")
    return path


def test_committed_owned_deletion_keeps_diff_without_inner_coverage(python_exe, tmp_path):
    repo, _ = repository(tmp_path)
    target = _owned_temp(repo)
    base = commit(repo)
    target.unlink()
    commit(repo)
    ctx = payload(mdf(python_exe, "fact-audit", "--repo", str(repo), "--against", base))["result"]
    assert "src/temp_del.py" in ctx["implementation_paths"]
    assert "src/temp_del.py" in ctx["paths"] and "src/temp_del.py" in ctx["diff"]
    assert "src/temp_del.py" not in ctx["audit"]["implementation_paths"]
    assert ("audit.uncovered", "src/temp_del.py") not in uncovered(ctx)


def test_ignored_owned_deletion_does_not_enter_inner_audit(python_exe, tmp_path):
    repo, _ = repository(tmp_path)
    modules = repo / ".mdf/modules.yaml"
    modules.write_text(modules.read_text().replace(
        "    ignore: []",
        "    ignore:\n      - pattern: src/temp_del.py\n        reason: 忽略测试",
    ))
    target = _owned_temp(repo)
    base = commit(repo)
    target.unlink()
    commit(repo)
    ctx = payload(mdf(python_exe, "fact-audit", "--repo", str(repo), "--against", base))["result"]
    assert ctx["implementation_paths"] == []
    assert ctx["ignored"] == [{"path": "src/temp_del.py", "ignore_path": "src/temp_del.py", "reason": "忽略测试"}]
    assert "src/temp_del.py" not in ctx["audit"]["implementation_paths"]
    assert ("audit.uncovered", "src/temp_del.py") not in uncovered(ctx)


def test_dirty_owned_deletion_does_not_invent_uncovered(python_exe, tmp_path):
    repo, _ = repository(tmp_path)
    target = _owned_temp(repo)
    base = commit(repo)
    target.unlink()
    ctx = payload(mdf(python_exe, "fact-audit", "--repo", str(repo), "--against", base))["result"]
    assert "src/temp_del.py" in ctx["implementation_paths"]
    assert "src/temp_del.py" in ctx["paths"] and "src/temp_del.py" in ctx["diff"]
    assert "src/temp_del.py" not in ctx["audit"]["implementation_paths"]
    assert ("audit.uncovered", "src/temp_del.py") not in uncovered(ctx)


def test_unrelated_bad_bug_blocks_pass(python_exe, tmp_path):
    repo, _ = repository(tmp_path)
    bugs = repo / "docs/bugs"
    bugs.mkdir(parents=True, exist_ok=True)
    (bugs / "bug-0099.md").write_text("# broken\n")
    base = commit(repo)
    (repo / "AGENTS.md").write_text((repo / "AGENTS.md").read_text() + "\n规则变化。\n")
    commit(repo)
    ctx = payload(mdf(python_exe, "fact-audit", "--repo", str(repo), "--against", base))["result"]
    assert ctx["audit"]["findings"]
    report = report_for(ctx)
    report["decision"] = "pass"
    assert check_report(python_exe, repo, tmp_path, ctx, report).returncode != 0


@pytest.mark.parametrize("setup", ["symlink", "untracked", "blank", "binary", "missing"])
def test_invalid_declared_rule_targets_are_rejected(tmp_path, setup):
    repo, _ = repository(tmp_path)
    path = declare_rule(repo, ".agents/rules/design.md")
    commit(repo)
    base = git(repo, "rev-parse", "HEAD").stdout.strip()
    if setup == "symlink":
        path.unlink()
        path.symlink_to(repo / "AGENTS.md")
    elif setup == "untracked":
        git(repo, "rm", "--cached", ".agents/rules/design.md")
    elif setup == "blank":
        path.write_text("\n")
        git(repo, "add", ".agents/rules/design.md")
    elif setup == "binary":
        path.write_bytes(b"\xff\xfe")
        git(repo, "add", ".agents/rules/design.md")
    else:
        path.unlink()
        git(repo, "add", ".agents/rules/design.md")
    with pytest.raises(MDFError):
        fact_context(repo, base)
