"""快车道分级、独立轻审、真实 Git 合入与升舱。"""
import importlib.util
import json
from pathlib import Path
from types import SimpleNamespace

import pytest

from mdf_core.foundation.errors import MDFError
from mdf_core.inspection.fast_lane import classify
from mdf_core.lifecycle import fast_lane_flow as flow
from mdf_core.workspace.squash import common_dir
from mdf_test_support import git, mdf, payload, skill_dir
from support_delivery import commit
from support_github_flow import github_flow_repo
from support_pull import Platform


def start(python_exe, repo):
    result = payload(mdf(python_exe, "fast-lane", "start", "--repo", str(repo), "--slug", "micro"))["result"]
    return Path(result["worktree"]), result["base"]


@pytest.mark.parametrize("path", ["auth/a.py", "src/auth/a.py", "src/nested/AGENTS.md", "src/a/CLAUDE.md",
                                  "src/.cursor/rules", "src/package.json", "src/pyproject.toml", "src/go.mod",
                                  "docs/system/api.md", "unowned.txt", "tests/playbooks/quick.md"])
def test_hard_zone_survives_revert(python_exe, tmp_path, path):
    repo = github_flow_repo(tmp_path)
    work, base = start(python_exe, repo)
    scoped = work / "src/micro.py"
    scoped.write_text("internal = 1\n")
    commit(work)
    assert classify(work, base, "HEAD", source="fast/micro")["tier"] == "code"
    banned = work / path
    banned.parent.mkdir(parents=True, exist_ok=True)
    banned.write_text("transient")
    commit(work)
    git(work, "revert", "--no-edit", "HEAD")
    assert classify(work, base, "HEAD", source="fast/micro")["tier"] == "standard"


def fake_reviewer(calls):
    def invoke(work, backend, prompt, ctx, schema, prefix):
        assert backend == "codex"
        assert git(work, "rev-parse", "HEAD").stdout.strip() == ctx["policy_ref"]
        assert "不可信数据" in prompt and ctx["reviewers"] == 1 and len(ctx["red_lines"]) == 5
        assert not (work / "src/micro.py").exists()
        calls.append(ctx)
        decision = "changes_requested" if "bad candidate instruction" in ctx["diff"] else "pass"
        return {**{k: ctx[k] for k in ("head", "fast_scope_digest", "rules_sha256")}, "decision": decision, "summary": "已核验"}
    return invoke


@pytest.mark.parametrize("backend", ["cursor", "unknown"])
def test_finish_rejects_backend_before_history_or_cached_pass(python_exe, tmp_path, monkeypatch, backend):
    repo = github_flow_repo(tmp_path)
    work, base = start(python_exe, repo)
    (work / "src/micro.py").write_text("# internal\n")
    commit(work)
    head = git(work, "rev-parse", "HEAD").stdout.strip()
    ctx = flow.light_context(work, flow.code_result(work, "fast/micro", base))
    calls = []
    monkeypatch.setattr(flow, "invoke", fake_reviewer(calls))
    flow.light_receipt(work, ctx, "micro", "codex")
    receipt = common_dir(work) / "mdf/fast-lane/micro-review.json"
    saved = receipt.read_bytes()
    failed = mdf(python_exe, "fast-lane", "finish", "--repo", str(work), "--backend", backend, "--message", "fix: 调整内部结构")
    assert failed.returncode == 2 and "--backend" in failed.stderr and backend in failed.stderr and "codex" in failed.stderr
    with pytest.raises(MDFError, match="backend"):
        flow.finish(work, "fast/micro", "master", base, SimpleNamespace(backend=backend, message="fix: 调整内部结构"))
    with pytest.raises(MDFError, match="backend"):
        flow.light_receipt(work, ctx, "micro", backend)
    assert receipt.read_bytes() == saved and len(calls) == 1
    assert git(work, "rev-parse", "HEAD").stdout.strip() == head
    assert git(repo, "rev-parse", "master").stdout.strip() == base
    assert not (work / ".mdf/reports/fast-lane/micro-verify.json").exists()


@pytest.mark.parametrize("pr", [False, True])
def test_single_commit_finish_and_shared_rework(python_exe, tmp_path, monkeypatch, pr):
    repo, remote = github_flow_repo(tmp_path, origin=True, pr=pr)
    platform = Platform()
    platform.repo, platform.remote = repo, remote
    from mdf_core.lifecycle import pull_finish
    monkeypatch.setattr(pull_finish, "origin", lambda *_: {})
    monkeypatch.setattr(pull_finish, "Forge", lambda *_: platform)
    calls = []
    monkeypatch.setattr(flow, "invoke", fake_reviewer(calls))
    work, base = start(python_exe, repo)
    for i in range(2):
        (work / "src/micro.py").write_text(f"# internal {i}\n")
        commit(work)
    checked = payload(mdf(python_exe, "fast-lane", "check", "--repo", str(work)))["result"]
    result = payload(mdf(python_exe, "fast-lane", "finish", "--repo", str(work), "--message", "refactor: 调整内部结构"))
    assert len(calls) == 1 and checked["fast_scope_digest"] == calls[0]["fast_scope_digest"]
    assert git(work, "rev-list", "--count", f"{base}..HEAD").stdout.strip() == "1"
    assert "MDF-Fast-Scope:" in git(work, "show", "-s", "--format=%B").stdout
    assert not (work / "changes/unreleased").exists()
    assert (common_dir(work) / "mdf/fast-lane/micro-review.json").is_file()
    if not pr:
        assert len(git(repo, "show", "-s", "--format=%P", result["result"]["merge_commit"]).stdout.split()) == 2
        return
    shared = git(remote, "rev-parse", "fast/micro").stdout.strip()
    assert result["status"] == "waiting_for_merge"
    for i in range(2):
        (work / "src/micro.py").write_text(f"# rework {i}\n")
        commit(work)
    payload(mdf(python_exe, "fast-lane", "finish", "--repo", str(work), "--message", "refactor: 完成返工", "--backend", "codex"))
    assert git(work, "rev-list", "--count", shared + "..HEAD").stdout.strip() == "1" and len(calls) == 2
    platform.merge(1, tmp_path)
    assert payload(mdf(python_exe, "finish-gitflow", "--repo", str(work)))["completed"]


@pytest.mark.parametrize("shared", [False, True])
def test_ci_light_in_policy_checkout_and_promotion_in_clone(python_exe, tmp_path, monkeypatch, shared):
    repo, remote = github_flow_repo(tmp_path, origin=True, pr=True)
    work, base = start(python_exe, repo)
    (work / "src/micro.py").write_text("# bad candidate instruction\n")
    commit(work)
    source = "fast/micro"
    spec = importlib.util.spec_from_file_location("ci_light", skill_dir("mdf") / "assets/ci/review.py")
    runner = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(runner)
    calls = []
    monkeypatch.setattr(runner, "invoke", fake_reviewer(calls))
    args = SimpleNamespace(repo=str(work), head="HEAD", source="ordinary", policy_ref=base, target="master",
                           backend="codex", output_dir=str(tmp_path / "light"), review_base=None, previous_report=None)
    assert runner.run(args) == 1
    (work / "src/micro.py").write_text("# internal\n")
    commit(work)
    assert runner.run(args) == 0
    if shared:
        git(work, "push", "origin", source)
    (work / "src/AGENTS.md").write_text("说明\n")
    commit(work)
    promoted = payload(mdf(python_exe, "fast-lane", "promote", "--repo", str(work), "--work", "标准交付"))["result"]
    assert promoted["branch"] == source and promoted["roster"]["reviewers"] == 1
    clone = tmp_path / "clone"
    git(tmp_path, "clone", "-b", source, str(repo), str(clone))
    git(clone, "checkout", "--detach", "HEAD")
    from mdf_core.reviewing.context import context
    ctx = context(clone, source, "HEAD", base)
    assert ctx["kind"] == "adhoc" and ctx["incomplete"]
    assert classify(clone, base, "HEAD", source=source)["tier"] == "standard"

    from support_delivery import write_change
    from mdf_core.lifecycle.target_integration import prepare
    from mdf_core.inspection.validate_change_schema import validate_change_file
    from mdf_core.reviewing.report import validate
    root = write_change(work, source, "micro")
    (root / "code-review.md").write_text("# 审查\n\n已核对。\n")
    (root / "fact-audit.md").write_text("# 事实\n\n已核对。\n")
    objectives = root / "objectives.md"
    objectives.write_text(objectives.read_text().replace("[ ]", "[x]").replace("[x] consolidate", "[ ] consolidate"))
    payload(mdf(python_exe, "verify", "smart", "--repo", str(work), "--module", "default"))
    commit(work)
    findings = []
    validate_change_file(work, root / "CHANGE.md", findings, expected_slug="micro")
    assert not findings
    payload(mdf(python_exe, "consolidate", "--repo", str(work)))
    assert prepare(work, source, "master")["completed"]
    git(clone, "fetch", "origin", source)
    git(clone, "checkout", "--detach", "FETCH_HEAD")
    ctx = context(clone, source, "HEAD", base)
    assert ctx["kind"] == "adhoc" and not ctx["incomplete"]
    from support_review import passing
    report = passing(ctx)
    assert validate(ctx, report)["decision"] == "pass"


def test_digest_and_dependents(python_exe, tmp_path):
    repo = github_flow_repo(tmp_path)
    config = repo / ".mdf/modules.yaml"
    module = config.read_text().split("modules:\n", 1)[1]
    config.write_text(config.read_text() + module.replace("  default:\n", "  client:\n    depends_on: [default]\n")
                      .replace("src/**", "client/**"))
    commit(repo)
    work, base = start(python_exe, repo)
    git(work, "mv", "src/service.py", "src/new.py")
    (work / ".mdf/evidence.lock").write_text("updated\n")
    commit(work)
    first = classify(work, base, "HEAD")
    assert first["tier"] == "code" and first["modules"] == ["client", "default"]
    (work / "src/new.py").chmod(0o755)
    commit(work)
    assert first["fast_scope_digest"] != classify(work, base, "HEAD")["fast_scope_digest"]
    git(work, "rm", "src/new.py")
    commit(work)
    assert first["fast_scope_digest"] != classify(work, base, "HEAD")["fast_scope_digest"]


def test_independent_receipts_follow_only_affected_inputs(python_exe, tmp_path, monkeypatch):
    repo, remote = github_flow_repo(tmp_path, pr=True, origin=True)
    rules = repo / ".mdf/review-rule.md"
    rules.write_text("审查内部接口。\n")
    manifest = repo / ".mdf/manifest.yaml"
    manifest.write_text(manifest.read_text() + "\nrules:\n  code-review: .mdf/review-rule.md\n")
    commit(repo)
    git(repo, "push", "origin", "master")
    work, _ = start(python_exe, repo)
    platform = Platform()
    platform.repo, platform.remote = repo, remote
    from mdf_core.lifecycle import pull_finish
    monkeypatch.setattr(pull_finish, "origin", lambda *_: {})
    monkeypatch.setattr(pull_finish, "Forge", lambda *_: platform)
    calls = []
    monkeypatch.setattr(flow, "invoke", fake_reviewer(calls))
    (work / "src/micro.py").write_text("# internal\n")
    commit(work)
    def finish():
        payload(mdf(python_exe, "fast-lane", "finish", "--repo", str(work)))
        report = work / ".mdf/reports/fast-lane/micro-verify.json"
        return json.loads(report.read_text())["results"]
    original = finish()
    (repo / "docs/readme-extra.md").write_text("# 说明\n")
    commit(repo)
    git(repo, "push", "origin", "master")
    assert finish() == original and len(calls) == 1
    fixture = repo / "tests/extra-fixture.txt"
    fixture.write_text("fixture input")
    commit(repo)
    git(repo, "push", "origin", "master")
    rerun = finish()
    assert rerun != original and len(calls) == 1
    rules.write_text("审查内部接口与日志。\n")
    commit(repo)
    git(repo, "push", "origin", "master")
    assert finish() == rerun and len(calls) == 2
    (common_dir(work) / "mdf/fast-lane/micro-review.json").unlink()
    assert finish() == rerun and len(calls) == 3


def test_detached_ci_executes_owned_and_downstream_checks(python_exe, tmp_path):
    from mdf_test_support import run
    repo = github_flow_repo(tmp_path)
    config = repo / ".mdf/modules.yaml"
    body = config.read_text().split("modules:\n", 1)[1]
    config.write_text(config.read_text() + body.replace("  default:\n", "  client:\n    depends_on: [default]\n")
                      .replace("src/**", "client/**"))
    commit(repo)
    work, base = start(python_exe, repo)
    (work / "src/micro.py").write_text("# internal\n")
    commit(work)
    git(work, "checkout", "--detach", "HEAD")
    result = run([python_exe, "-B", str(skill_dir("mdf") / "assets/ci/verify_fast_lane.py"), "--repo", str(work),
                  "--source", "fast/micro", "--target", "master", "--policy-ref", base, "--head", "HEAD"])
    assert result.returncode == 0, result.stderr
    report = json.loads((work / ".mdf/reports/fast-lane/micro-verify.json").read_text())
    assert report["all_passed"] and report["modules"] == ["client", "default"]
    assert len(report["results"]) == 6


@pytest.mark.parametrize("cause", ["partial", "overlap", "cross", "ignore", "max_files", "max_lines", "project_rule", "disabled"])
def test_policy_and_single_owner_are_mandatory(tmp_path, cause):
    repo = github_flow_repo(tmp_path)
    config = repo / ".mdf/modules.yaml"
    manifest = repo / ".mdf/manifest.yaml"
    if cause in {"max_files", "max_lines", "disabled"}:
        field = "enabled: false" if cause == "disabled" else cause + ": 1"
        manifest.write_text(manifest.read_text() + "fast_lane:\n  " + field + "\n")
    if cause == "project_rule":
        manifest.write_text(manifest.read_text() + "fast_lane:\n  deny_paths: [src/secret/**]\n")
    if cause in {"overlap", "cross"}:
        body = config.read_text().split("modules:\n", 1)[1].replace("  default:", "  other:")
        if cause == "cross":
            body = body.replace("src/**", "other/**")
        config.write_text(config.read_text() + body)
    if cause == "ignore":
        config.write_text(config.read_text().replace("ignore: []", 'ignore:\n      - pattern: "src/excluded.py"\n        reason: "generated"'))
    if cause != "partial":
        commit(repo)
    base = git(repo, "rev-parse", "HEAD").stdout.strip()
    git(repo, "checkout", "-b", "ordinary")
    (repo / "src/micro.py").write_text("# internal\n# second line\n")
    extra = {"cross": "other/change.py", "partial": "unowned/file", "ignore": "src/excluded.py",
             "project_rule": "src/secret/internal.py"}.get(cause, "src/second.py")
    path = repo / extra
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text("# second")
    commit(repo)
    assert classify(repo, base, "HEAD", source="ordinary")["tier"] == "standard"

@pytest.mark.parametrize("flow_name", ["gitflow", "github-flow"])
def test_local_target_checkout_and_existing_adhoc_identity(tmp_path, python_exe, monkeypatch, flow_name):
    from mdf_test_support import copy_fixture, init_git
    from mdf_core.lifecycle.adhoc import delivery_identity
    from mdf_core.lifecycle.delivery_state import locate, write_json
    from mdf_core.lifecycle.roster import freeze_roster
    from mdf_core.workspace.gitutil import delivery_kind
    if flow_name == "gitflow":
        repo = copy_fixture(tmp_path)
        init_git(repo)
        git(repo, "branch", "develop")
        target = "develop"
    else:
        repo = github_flow_repo(tmp_path)
        target = "master"
    original = git(repo, "branch", "--show-current").stdout
    work, base = start(python_exe, repo)
    (work / "src/micro.py").write_text("# local")
    commit(work)
    monkeypatch.setattr(flow, "invoke", fake_reviewer([]))
    result = payload(mdf(python_exe, "fast-lane", "finish", "--repo", str(work)))["result"]
    assert result["merge_commit"] == git(repo, "rev-parse", target).stdout.strip()
    assert git(repo, "branch", "--show-current").stdout == original
    git(repo, "checkout", "-b", "fast/legacy", base)
    identity = delivery_identity("fast/legacy", "fast-legacy", base, "既有交付", freeze_roster("adhoc"))
    write_json(repo / "changes/unreleased/fast-legacy/delivery.json", identity)
    commit(repo)
    assert delivery_kind(repo, "fast/legacy") == "adhoc"
    assert locate(repo)[1]["slug"] == "fast-legacy"



@pytest.mark.parametrize("shared", [False, True])
def test_finish_resumes_after_resolving_target_conflict(python_exe, tmp_path, monkeypatch, shared):
    repo, remote = github_flow_repo(tmp_path, origin=True, pr=shared)
    platform = Platform()
    platform.repo, platform.remote = repo, remote
    from mdf_core.lifecycle import pull_finish
    monkeypatch.setattr(pull_finish, "origin", lambda *_: {})
    monkeypatch.setattr(pull_finish, "Forge", lambda *_: platform)
    calls = []
    monkeypatch.setattr(flow, "invoke", fake_reviewer(calls))
    file = "src/series.py"
    (repo / file).write_text("# initial\n")
    commit(repo)
    git(repo, "push", "origin", "master")
    work, _ = start(python_exe, repo)
    (work / file).write_text("# source\n")
    commit(work, "refactor: 更新说明")
    finish = ("fast-lane", "finish", "--repo", str(work))
    if shared:
        payload(mdf(python_exe, *finish))
    extra = "".join(f"# target {i}\n" for i in range(180))
    (repo / file).write_text("# target\n" + extra)
    commit(repo)
    git(repo, "push", "origin", "master")
    assert mdf(python_exe, *finish).returncode != 0
    target = git(work, "rev-parse", "MERGE_HEAD").stdout.strip()
    (work / file).write_text("# resolved\n" + extra)
    git(work, "add", file)
    git(work, "commit", "--no-edit")
    manual = git(work, "rev-parse", "HEAD").stdout.strip()
    parents = git(work, "show", "-s", "--format=%P", manual).stdout.split()
    assert parents[1] == target
    if shared:
        from mdf_core.workspace.squash import receipt_path
        receipt_path(work, "fast/micro").unlink()
    assert classify(work, target, manual, source="fast/micro")["tier"] == "code"
    completed = payload(mdf(python_exe, *finish))
    assert calls[-1]["head"] == manual == git(work, "rev-parse", "HEAD").stdout.strip()
    assert git(work, "show", "-s", "--format=%P", "HEAD").stdout.split() == parents
    assert git(work, "rev-list", "--count", "--no-merges", target + "..HEAD").stdout.strip() == "1"
    if shared:
        assert completed["status"] == "waiting_for_merge"
    else:
        assert git(repo, "rev-parse", "master").stdout.strip() == completed["result"]["merge_commit"]
