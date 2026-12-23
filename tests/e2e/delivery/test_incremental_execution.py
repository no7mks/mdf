"""正式合流计划的调用方。用真实 CLI 分开证明 smart、paths、against 与增量验收。"""
from copy import deepcopy
import json
from pathlib import Path
from typing import NamedTuple

import pytest

from _support import run
from mdf_core.execution.module_verify import plan_smart
from mdf_core.lifecycle.delivery_state import digest
from mdf_core.lifecycle.target_integration import state_path
from mdf_test_support import FIXTURE, PRP_ID, git, mdf, payload, write_work_objectives
from support_delivery import commit, local_repo
from support_github_flow import error_of
from test_review_recheck import finish, packet, prepare_materials, read, record, save, sha

BRANCH = "feature/service-health"
API = "docs/system/interfaces/api.md"
BOOK = "docs/system/operations/runbook.md"
REPORT = "incremental-integration-verification-report.json"
GROUPS = ("paths", "implementation_paths", "document_paths", "related_documents")
HEALTH = "python3 -B -c 'from src.service import healthy; assert healthy() is True'"


def cli(exe, repo, *argv):
    result = mdf(exe, *argv, cwd=repo)
    with (repo.parent / "incremental.jsonl").open("a") as stream:
        print(json.dumps(dict(argv=argv, exit=result.returncode, stdout=result.stdout, stderr=result.stderr),
                         ensure_ascii=False), file=stream)
    return result


def write(repo, name, value):
    path = repo / name
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(value)


def begin(exe, tmp, files=None, *, modules=False, rule=None, local=None, reviewed=False):
    other = local_repo(tmp)
    if modules:
        write(other, "src/gen.py", "VALUE = 1\n")
        config = other / ".mdf/modules.yaml"
        template = config.read_text().split("modules:\n")[1]
        body = "modules:\n"
        for name, folder, dep in zip("abcd", ("src", "lib", "client", "other"), ("", "a", "b", "")):
            write(other, folder + "/unit.py", "VALUE = 1\n")
            block = template.replace("default:", name + ":").replace("src/**", folder + "/**")
            block = block.replace('lint: "true"', f'lint: "test -s {folder}/unit.py"')
            block = block.replace('build: "true"', f'build: "python3 -B -m ast {folder}/unit.py"')
            quick = f"python3 -B -c 'from {folder}.unit import VALUE; assert VALUE > 0'"
            block = block.replace("echo '<testsuite>", quick + " && echo '<testsuite>")
            if name == "a":
                block = block.replace("ignore: []", "ignore:\n      - pattern: src/gen.py\n        reason: 生成代码")
            body += block + (f"    depends_on: [{dep}]\n" if dep else "")
        config.write_text(body + 'verification:\n  lint: "test -s src/service.py"\n')
    if rule:
        stage, path = rule
        write(other, path, "提交前检查。\n")
        manifest = other / ".mdf/manifest.yaml"
        manifest.write_text(manifest.read_text() + f"rules:\n  {stage}: ./{path.replace('/', '//')}\n")
    for name, value in (files or {}).items():
        write(other, name, value)
    if files or modules or rule:
        commit(other)
        git(other, "branch", "-f", "develop", "master")
    data = payload(mdf(exe, "start", "--repo", str(other), "--kind", "feature", "--proposal", PRP_ID,
                       "--roster", "solo", "--objectives-file", str(write_work_objectives(tmp))))
    repo = Path(data["worktree"])
    ledger = repo / "changes/unreleased/service-health"
    if local:
        for name, text in local.items():
            write(repo, name, text)
        commit(repo)
    if reviewed:
        full = tmp / "full"
        payload(packet(exe, repo, full))
        finish(exe, repo, full)
        assert payload(record(exe, repo, full))["result"]["recorded"]
    prepare_materials(exe, repo, ledger)
    payload(cli(exe, repo, "consolidate", "--repo", "."))
    git(other, "checkout", "-q", "develop")
    return other, repo, ledger


def integrate(exe, repo, base, target):
    result = payload(cli(exe, repo, "incremental-integration", "--repo", "."))
    assert not result["completed"] and result["target"] == "develop"
    snap = read(state_path(repo, BRANCH))["review_snapshot"]
    assert snap["target_ref_oids"]["refs/heads/develop"] == target
    assert snap["base"] == base and snap["head"] == result["head"] and snap["branch"] == BRANCH
    plan = result["plan"]
    assert plan["base"] == base and plan["head"] == result["head"] == sha(repo)
    merge = plan["merges"][0]
    assert merge["kind"] == "upstream"
    assert git(repo, "show", "-s", "--format=%P", merge["commit"]).stdout.split() == [base, target]
    assert not git(repo, "status", "--porcelain").stdout
    return plan


def current(repo, plan):
    state = read(state_path(repo, BRANCH))
    snap = state["review_snapshot"]
    assert not state.get("accepted_head") and snap["base"] == state["base"] == plan["base"]
    assert sha(repo) == plan["head"] == snap["head"] and not git(repo, "status", "--porcelain").stdout
    assert git(repo, "branch", "--show-current").stdout.strip() == snap["branch"] == BRANCH
    assert git(repo, "rev-parse", "develop").stdout.strip() == state["target_head"] == snap["target_ref_oids"]["refs/heads/develop"]


class SmartRun(NamedTuple):
    head: str
    path: Path
    result_sha256: str
    report: dict


def smart(exe, repo, plan, test, *, paths_only=False):
    current(repo, plan)
    scope = plan["verify"]
    assert scope["action"] == "smart"
    report = repo / ".mdf/reports" / plan["head"] / ("control" if paths_only else "smart") / REPORT
    argv = ["verify", "--repo", ".", "--scope", "smart"]
    if not paths_only:
        argv.extend("--module=" + name for name in scope["modules"])
    argv.extend("--paths=" + path for path in scope["paths"])
    result = payload(cli(exe, repo, *argv, "--test", test, "--report-file", str(report)))
    saved = read(report)
    assert saved == result["result"]
    return SmartRun(sha(repo), report, digest(result["result"]), saved)


def check_smart(repo, plan, test, evidence):
    report = evidence.report
    scope = plan["verify"]
    current(repo, plan)
    assert report["all_passed"] and report["scope"] == "smart" and report["branch"] == BRANCH
    assert report["modules"] == scope["modules"] and report["selection_hint"]["paths"] == scope["paths"]
    commands = plan_smart(repo, scope["modules"]) + [dict(id="test:1", command=test)]
    for expected, item in zip(commands, report["results"], strict=True):
        assert item["passed"] and (item["id"], item["command"]) == (expected["id"], expected["command"])
        if expected.get("entry") == "quick":
            summary = item.get("report", {})
            assert summary.get("passed") == summary.get("tests") == 1
            assert read(repo / summary["path"] / "summary.json")["passed"] == 1
    assert evidence.head == plan["head"], "smart 报告来自其他 head"
    assert evidence.path == repo / ".mdf/reports" / plan["head"] / "smart" / REPORT
    assert digest(report) == evidence.result_sha256 == digest(read(evidence.path))


def audit(exe, repo, plan, *, updated=()):
    current(repo, plan)
    fact = plan["fact"]
    assert fact["action"] in ("audit", "update_required")
    assert set(fact["conflicting_facts"]) == set(updated)
    paths = None
    against = ["fact-audit", "--repo", ".", "--against", plan["base"]]
    if fact["rules_changed"] and not updated:
        assert fact["audit_argv"] == against
        against = fact["audit_argv"]
    else:
        assert "audit_argv" not in fact
    if not fact["rules_changed"]:
        inputs = fact["path_inputs"]
        argv = ["--implementation-path=" + p for p in inputs["implementation"]]
        argv += ["--document-path=" + p for p in inputs["documents"]]
        if argv:
            checked = cli(exe, repo, "fact-audit", "--repo", ".", "--scope", "paths", *argv)
            paths = json.loads(checked.stdout)
            assert checked.returncode in (0, 2)
            assert not any(f["code"].startswith("audit.scope") for f in paths["findings"])
    else:
        assert "path_inputs" not in fact
    outer = payload(cli(exe, repo, *against))
    assert outer["ok"] and outer["mode"] == "against" and outer["semantic_review"] and not outer["skip_audit"]
    ctx = outer["result"]
    assert ctx["against"] == plan["base"] and "clear_state" not in ctx and not ctx["incomplete"]
    current(repo, plan)
    return paths, ctx


def report_for(ctx, evidence):
    report = {k: ctx[k] for k in (*GROUPS, "schema_version", "mode", "operation", "against", "worktree_sha256",
                                  "rules_sha256", "context_sha256")}
    warnings = [dict(index=i, disposition="accepted", evidence=evidence) for i, _ in enumerate(ctx["audit"]["warnings"])]
    return dict(report, warnings=warnings, findings=[], incomplete=[],
                decision="changes_requested" if ctx["audit"]["findings"] else "pass")


def receipt(exe, repo, tmp, ctx, report):
    index = len(list(tmp.glob("context-*.json")))
    context, draft = tmp / f"context-{index}.json", tmp / f"report-{index}.json"
    save(context, ctx)
    save(draft, report)
    return cli(exe, repo, "fact-audit-report-check", "--repo", ".", "--context-file", str(context), "--report-file", str(draft))


def require_evidence(plan, ctx, checked, reviewed, pending=()):
    assert checked["ok"] and checked["result"]["valid"] and checked["result"]["decision"] == "pass"
    assert checked["result"]["against"] == ctx["against"] == plan["base"]
    assert checked["result"]["worktree_sha256"] == ctx["worktree_sha256"], "Fact 回执来自其他工作树快照"
    assert checked["report"]["context_sha256"] == ctx["context_sha256"], "Fact 回执与本轮 context 不符"
    fact = plan["fact"]
    touched = set(fact["implementation"] + fact["facts"] + fact["rules_changed"])
    assert not pending and touched == set(reviewed)


def test_fixed_plan_and_missing_dependent(python_exe, tmp_path):
    exe = python_exe
    other, repo, _ = begin(exe, tmp_path, modules=True)
    base = sha(repo)
    write(other, "src/unit.py", "VALUE = 2\n")
    write(other, "docs/rules/local.md", "说明。\n")
    commit(other)
    plan = integrate(exe, repo, base, sha(other))
    assert plan["verify"]["modules"] == list("abc")
    test = "python3 -B -c 'from src.unit import VALUE; assert VALUE == 2'"
    failed_path = repo / ".mdf/reports/failed" / REPORT
    failed = cli(exe, repo, "verify", "--repo", ".", "--scope", "smart",
                 *("--module=" + m for m in plan["verify"]["modules"]), *("--paths=" + p for p in plan["verify"]["paths"]),
                 "--test", "python3 -B -c 'from src.unit import VALUE; assert VALUE == 1'", "--report-file", str(failed_path))
    assert error_of(failed)["error"] == "verify_command_failed"
    original = read(failed_path)
    assert not original["all_passed"] and not original["results"][-1]["passed"]
    assert integrate(exe, repo, base, sha(other))["verify"] == plan["verify"]
    short = smart(exe, repo, plan, test, paths_only=True)
    assert short.report["modules"] == ["a"]
    with pytest.raises(AssertionError):
        check_smart(repo, plan, test, short)
    evidence = smart(exe, repo, plan, test)
    check_smart(repo, plan, test, evidence)
    report = evidence.report
    assert read(failed_path) == original
    assert [r["id"] for r in report["results"]] == ["lint", "build:a", "build:b", "build:c", "quick:a", "quick:b", "quick:c", "test:1"]
    for missing in ("test", "junit"):
        bad = deepcopy(report)
        if missing == "test":
            bad["results"].pop()
        else:
            del bad["results"][-2]["report"]
        with pytest.raises((AssertionError, ValueError)):
            check_smart(repo, plan, test, evidence._replace(report=bad))
    preview = ["incremental-integration-plan", "--repo", ".", "--base", base]
    clean = payload(cli(exe, repo, *preview))["result"]
    assert all(plan[k] == clean[k] for k in ("verify", "review", "fact"))
    for name, text in [(".mdf/manifest.yaml", "rules:\n  design: docs/rules/local.md\n"),
                       (".mdf/manifest.yaml", "workflow:\n  model: github-flow\n  trunk: main\n"),
                       (".mdf/modules.yaml", None), ("src/unit.py", None)]:
        path = repo / name
        original = path.read_text()
        if text:
            path.write_text(original + text)
        elif name.endswith(".yaml"):
            path.write_text(original.replace("    depends_on: [a]", "    depends_on: []"))
        else:
            path.unlink()
        assert payload(cli(exe, repo, *preview))["result"] == clean
        assert error_of(cli(exe, repo, "incremental-integration", "--repo", "."))["error"] == "dirty_worktree"
        path.write_text(original)
    assert integrate(exe, repo, base, sha(other))["verify"] == plan["verify"]
    paths, ctx = audit(exe, repo, plan)
    assert paths["implementation_paths"] == ctx["implementation_paths"] == ["src/unit.py"]
    assert "VALUE = 2" in ctx["diff"]
    review = report_for(ctx, "仅用于内部自检，unit.py 没有改变服务接口。")
    checked = payload(receipt(exe, repo, tmp_path, ctx, review))
    require_evidence(plan, ctx, checked, ["src/unit.py"])
    write(other, "client/unit.py", "VALUE = 3\n")
    commit(other)
    with pytest.raises(AssertionError):
        current(repo, plan)
    resumed = payload(cli(exe, repo, "incremental-integration", "--repo", "."))["plan"]
    current(repo, resumed)
    assert resumed["base"] == base and len(resumed["merges"]) == 2
    assert resumed["fact"]["path_inputs"]["implementation"] == ["client/unit.py", "src/unit.py"]
    assert receipt(exe, repo, tmp_path, ctx, review).returncode
    test += " && python3 -B -c 'from client.unit import VALUE; assert VALUE == 3'"
    check_smart(repo, resumed, test, smart(exe, repo, resumed, test))
    paths, ctx = audit(exe, repo, resumed)
    assert paths["implementation_paths"] == ctx["implementation_paths"] == ["client/unit.py", "src/unit.py"]
    checked = payload(receipt(exe, repo, tmp_path, ctx, report_for(ctx, "两次内部自检的值与命令一致。")))
    require_evidence(resumed, ctx, checked, ["client/unit.py", "src/unit.py"])


def test_same_scope_new_head_rejects_old_smart_and_fact_receipts(python_exe, tmp_path):
    exe = python_exe
    name = "src/unit.py"
    other, repo, _ = begin(exe, tmp_path, {name: "VALUE = 1\n"})
    base = sha(repo)
    test = "python3 -B -c 'from src.unit import VALUE; assert VALUE > 1'"
    write(other, name, "VALUE = 2\n")
    commit(other)
    first = integrate(exe, repo, base, sha(other))
    old = smart(exe, repo, first, test)
    check_smart(repo, first, test, old)
    quick, = (item for item in old.report["results"] if item.get("entry") == "quick")
    directory = repo / quick["report"]["path"]
    junit = {p: p.read_bytes() for p in directory.rglob("*.xml")}
    assert junit
    _, old_ctx = audit(exe, repo, first)
    old_report = report_for(old_ctx, "内部值 2 满足大于 1 的约束。")
    prior = payload(receipt(exe, repo, tmp_path, old_ctx, old_report))
    require_evidence(first, old_ctx, prior, [name])

    write(other, name, "VALUE = 3\n")
    commit(other)
    plan = payload(cli(exe, repo, "incremental-integration", "--repo", "."))["plan"]
    current(repo, plan)
    assert plan["base"] == base and plan["head"] != first["head"]
    assert git(repo, "show", "-s", "--format=%P", "HEAD").stdout.split() == [first["head"], sha(other)]
    assert plan["verify"] == first["verify"] and plan["fact"] == first["fact"]
    with pytest.raises(AssertionError, match="smart 报告来自其他 head"):
        check_smart(repo, plan, test, old)
    fresh = smart(exe, repo, plan, test)
    check_smart(repo, plan, test, fresh)
    assert old.path != fresh.path and read(old.path) == old.report
    assert all(path.read_bytes() == body for path, body in junit.items())

    _, ctx = audit(exe, repo, plan)
    assert all(ctx[key] == old_ctx[key] for key in GROUPS)
    assert "+VALUE = 3" in ctx["diff"] and "+VALUE = 2" in old_ctx["diff"]
    with pytest.raises(AssertionError, match="Fact 回执来自其他工作树快照"):
        require_evidence(plan, ctx, prior, [name])
    stale = error_of(receipt(exe, repo, tmp_path, old_ctx, old_report))
    assert stale["error"] == "invalid_review_report" and "工作区文件已变化" in stale["message"]
    checked = payload(receipt(exe, repo, tmp_path, ctx, report_for(ctx, "内部值 3 满足大于 1 的约束。")))
    require_evidence(plan, ctx, checked, [name])


@pytest.mark.parametrize("stage,path,extra", [
    ("design", "docs/rules/design.md", "src/unit.py"),
    ("code-review", ".agents/rules/review.md", "src/old.py"),
    ("design", "docs/rules/design.md", None),
])
def test_declared_rule_with_unchanged_manifest(python_exe, tmp_path, stage, path, extra):
    exe = python_exe
    other, repo, _ = begin(exe, tmp_path, {"src/old.py": "OLD = 1\n"}, modules=True, rule=(stage, path))
    base = sha(repo)
    write(other, path, "提交前运行测试。\n")
    test = f"grep -F 提交前运行测试。 {path}"
    if extra == "src/unit.py":
        write(other, extra, "VALUE = 2\n")
        test += " && python3 -B -c 'from src.unit import VALUE; assert VALUE == 2'"
    elif extra:
        (other / extra).unlink()
        test += " && " + HEALTH
    commit(other)
    plan = integrate(exe, repo, base, sha(other))
    assert not git(repo, "diff", base, "HEAD", "--", ".mdf/manifest.yaml").stdout
    assert plan["fact"]["rules_changed"] == [path]
    check_smart(repo, plan, test, smart(exe, repo, plan, test))
    assert plan["verify"]["modules"] == list("abcd")
    _, ctx = audit(exe, repo, plan)
    assert set(ctx["paths"]) == ({path, extra} if extra else {path})
    for side, text in (("base", "提交前检查。"), ("worktree", "提交前运行测试。")):
        row, = ctx["rules"]["project"][side]
        assert row["stage"] == stage and row["path"] == path and row["content"].strip() == text and row["sha256"]
    checked = payload(receipt(exe, repo, tmp_path, ctx, report_for(ctx, "提交约束与测试入口一致，内部示例无接口变更。")))
    require_evidence(plan, ctx, checked, ctx["paths"])


@pytest.mark.parametrize("new", ["other/new [id].py", None])
def test_historical_paths_never_become_current_arguments(python_exe, tmp_path, new):
    exe = python_exe
    old = "src/old.py"
    neighbor = "other/new i.py"
    other, repo, _ = begin(exe, tmp_path, {old: "VALUE = 41\n", neighbor: "VALUE = 99\n"}, modules=True)
    base = sha(repo)
    if new:
        (other / old).rename(other / new)
        test = """python3 -B -c 'import runpy; assert runpy.run_path("other/new [id].py")["VALUE"] == 41'"""
    else:
        (other / old).unlink()
        test = HEALTH
    commit(other)
    plan = integrate(exe, repo, base, sha(other))
    scope, fact = plan["verify"], plan["fact"]
    assert scope["modules"] == list("abcd" if new else "abc")
    assert scope["paths"] == fact["implementation"] == sorted([old, new] if new else [old])
    check_smart(repo, plan, test, smart(exe, repo, plan, test))
    control = cli(exe, repo, "fact-audit", "--repo", ".", "--scope", "paths", "--implementation-path", old)
    assert control.returncode == 2 and "audit.scope_path" in control.stdout
    assert fact["path_inputs"] == dict(implementation=[new] if new else [], documents=[])
    paths, ctx = audit(exe, repo, plan)
    assert set(ctx["paths"]) == set(scope["paths"]) and old in ctx["diff"]
    assert git(repo, "show", f"{base}:{old}").stdout == "VALUE = 41\n"
    assert old not in ctx["audit"]["implementation_paths"]
    if new:
        assert paths["implementation_paths"] == [new] and new in ctx["diff"]
        assert neighbor not in ctx["diff"] and (repo / neighbor).read_text() == "VALUE = 99\n"
        assert git(repo, "show", f"HEAD:{new}").stdout == "VALUE = 41\n"
    else:
        assert paths is None
    checked = payload(receipt(exe, repo, tmp_path, ctx, report_for(ctx, "已核旧文件与 API，内部常量没有外部引用。")))
    with pytest.raises(AssertionError):
        require_evidence(plan, ctx, checked, [new] if new else [])
    require_evidence(plan, ctx, checked, scope["paths"])


@pytest.mark.parametrize("kind", ["lock", "ci", "temporary", "restored", "ignored", "mixed"])
def test_report_check_alone_does_not_cover_increment(python_exe, tmp_path, kind):
    exe = python_exe
    ci = ".github/workflows/test.yml"
    path = dict(lock="uv.lock", ci=ci, temporary="src/tmp.py", restored="src/unit.py", ignored="src/gen.py", mixed=ci)[kind]
    other, repo, _ = begin(exe, tmp_path, modules=True)
    base = sha(repo)
    value = "name: service\n" if path == ci else "version = 1\n" if kind == "lock" else "VALUE = 2\n"
    write(other, path, value)
    if kind == "mixed":
        write(other, "src/unit.py", "VALUE = 2\n")
    commit(other)
    first = sha(other)
    if kind in ("temporary", "restored"):
        if kind == "temporary":
            (other / path).unlink()
        else:
            write(other, path, "VALUE = 1\n")
        commit(other)
    plan = integrate(exe, repo, base, sha(other))
    assert path in plan["fact"]["implementation"] and plan["fact"]["action"] == "audit"
    if kind == "ignored":
        assert plan["verify"]["action"] == "skip" and plan["review"]["action"] == "focused"
        assert any(r["kind"] == "ignore" and r["path"] == path for r in plan["verify"]["reasons"])
    else:
        assert plan["verify"]["modules"] == list("abc" if kind in ("temporary", "restored") else "abcd")
        test = HEALTH
        if path == ci:
            test += " && grep -F 'name: service' " + ci
        if kind == "lock":
            test += " && grep -F 'version = 1' uv.lock"
        if kind in ("restored", "mixed"):
            test += " && python3 -B -c 'from src.unit import VALUE; assert VALUE == " + ("1'" if kind == "restored" else "2'")
        check_smart(repo, plan, test, smart(exe, repo, plan, test))
    paths, ctx = audit(exe, repo, plan)
    assert path not in ctx["paths"]
    if kind == "mixed":
        assert ctx["paths"] == paths["implementation_paths"] == ["src/unit.py"]
    else:
        assert not any(ctx[key] for key in GROUPS) and not ctx["diff"]
    if kind == "ignored":
        assert paths["ignored"] == ctx["ignored"] == [dict(path=path, ignore_path=path, reason="生成代码")]
    if kind == "restored":
        assert any(w["code"] == "audit.uncovered" and w["path"] == path for w in paths["warnings"])
    review = report_for(ctx, "内部 unit 仅用于自检。")
    checked = payload(receipt(exe, repo, tmp_path, ctx, review))
    assert checked["result"]["valid"] and checked["result"]["decision"] == "pass"
    with pytest.raises(AssertionError):
        require_evidence(plan, ctx, checked, ctx["paths"])
    assert not read(state_path(repo, BRANCH)).get("accepted_head")
    assert git(repo, "show", f"{first}:{path}").stdout == value
    assert first in plan["incoming_commits"]
    if kind in ("temporary", "restored"):
        assert sha(other) in plan["incoming_commits"]
        assert not git(repo, "diff", base, "HEAD", "--", path).stdout
    else:
        assert git(repo, "show", f"HEAD:{path}").stdout == value
    assert run(["git", "grep", "-l", "-F", path, "--", "docs"], cwd=repo).returncode == 1
    reviewed = [*ctx["paths"], path]
    if paths and paths["warnings"]:
        with pytest.raises(AssertionError):
            require_evidence(plan, ctx, checked, reviewed, paths["warnings"])
        assert all(w["code"] == "audit.uncovered" and w["path"] == "src/unit.py" for w in paths["warnings"])
    require_evidence(plan, ctx, checked, reviewed)
    for bad in (dict(review, paths=["fabricated.py"]), dict(review, context_sha256="0" * 64)):
        assert receipt(exe, repo, tmp_path, ctx, bad).returncode


@pytest.mark.parametrize("name,old,new,test", [
    ("tool.py", "print(41)", "print(42)", 'test "$(python3 -B tool.py)" = 42'),
    ("uv.lock", "version = 41", "version = 42", "grep -F 'version = 42' uv.lock"),
])
def test_outside_module_stale_then_repair(python_exe, tmp_path, name, old, new, test):
    exe = python_exe
    text = f"---\ntitle: Current operations\ndoc_type: system-operations\nevidence:\n  - path: {name}\n---\n\n# 操作\n\n当前数值为 41。\n"
    other, repo, _ = begin(exe, tmp_path, {name: old + "\n", BOOK: text}, modules=True)
    base = sha(repo)
    write(other, name, new + "\n")
    commit(other)
    plan = integrate(exe, repo, base, sha(other))
    check_smart(repo, plan, test, smart(exe, repo, plan, test))
    assert plan["verify"]["modules"] == list("abcd")
    paths, ctx = audit(exe, repo, plan)
    if name == "tool.py":
        assert not paths["implementation_paths"] and not paths["document_paths"]
        assert ctx["paths"] == [name] and new in ctx["diff"]
    else:
        assert paths is None and not ctx["paths"] and not ctx["diff"]
    assert BOOK in ctx["document_paths"]
    assert any(f["code"] == "evidence.stale" and f["path"] == BOOK for f in ctx["audit"]["findings"])
    review = report_for(ctx, "运行手册仍记录 41。")
    checked = payload(receipt(exe, repo, tmp_path, ctx, review))
    assert checked["result"]["valid"] and checked["result"]["decision"] == "changes_requested"
    with pytest.raises(AssertionError):
        require_evidence(plan, ctx, checked, [name])
    assert receipt(exe, repo, tmp_path, ctx, dict(review, decision="pass")).returncode
    write(repo, BOOK, text.replace("41", "42"))
    commit(repo)
    updated = integrate(exe, repo, base, sha(other))
    check_smart(repo, updated, test, smart(exe, repo, updated, test))
    paths, ctx = audit(exe, repo, updated)
    assert BOOK in paths["document_paths"] and "42" in ctx["diff"]
    checked = payload(receipt(exe, repo, tmp_path, ctx, report_for(ctx, "命令输出、锁定值与手册一致。")))
    require_evidence(updated, ctx, checked, [name, BOOK])


@pytest.mark.parametrize("rules", [False, True])
def test_conflicting_fact_requires_update_before_supplement(python_exe, tmp_path, rules):
    exe = python_exe
    original = (FIXTURE / API).read_text()
    other, repo, _ = begin(exe, tmp_path, local={API: original + "\n分支核对返回类型。\n"})
    base = sha(repo)
    write(other, API, original + "\n上游核对服务状态。\n")
    if rules:
        write(other, "AGENTS.md", (other / "AGENTS.md").read_text() + "\n提交前验证服务状态。\n")
    commit(other)
    failed = cli(exe, repo, "incremental-integration", "--repo", ".")
    assert error_of(failed)["error"] == "merge_conflict"
    assert git(repo, "rev-parse", "MERGE_HEAD").stdout.strip() == sha(other)
    assert "分支核对" in git(repo, "show", ":2:" + API).stdout
    assert "上游核对" in git(repo, "show", ":3:" + API).stdout
    write(repo, API, original + "\n核对服务返回类型。\n")
    commit(repo)
    plan = integrate(exe, repo, base, sha(other))
    assert plan["fact"]["action"] == "update_required" and plan["fact"]["conflicting_facts"] == [API]
    with pytest.raises(AssertionError):
        audit(exe, repo, plan)
    assert "return True" in git(repo, "show", "HEAD:src/service.py").stdout
    write(repo, API, original + "\n服务正常时返回布尔值 True。\n")
    commit(repo)
    updated = integrate(exe, repo, base, sha(other))
    assert updated["fact"] == plan["fact"] and "audit_argv" not in updated["fact"]
    if rules:
        check_smart(repo, updated, HEALTH, smart(exe, repo, updated, HEALTH))
    else:
        assert updated["verify"]["action"] == "skip"
    paths, ctx = audit(exe, repo, updated, updated=[API])
    assert (paths is None) == rules and API in ctx["document_paths"]
    assert "服务正常时返回布尔值 True" in ctx["diff"]
    checked = payload(receipt(exe, repo, tmp_path, ctx, report_for(ctx, "已核双方原文、健康检查实现与更新后的页面。")))
    require_evidence(updated, ctx, checked, [API, "AGENTS.md"] if rules else [API])


def test_moved_fact_and_glossary_keep_old_baseline(python_exe, tmp_path):
    exe = python_exe
    other, repo, _ = begin(exe, tmp_path)
    base = sha(repo)
    new = "docs/system/interfaces/http.md"
    (other / API).rename(other / new)
    write(other, "GLOSSARY.md", (other / "GLOSSARY.md").read_text() + "\n服务状态由 healthy 判断。\n")
    commit(other)
    plan = integrate(exe, repo, base, sha(other))
    assert plan["verify"]["action"] == "skip"
    assert plan["fact"]["facts"] == sorted(["GLOSSARY.md", API, new])
    assert plan["fact"]["path_inputs"] == dict(implementation=[], documents=[new])
    paths, ctx = audit(exe, repo, plan)
    assert new in paths["document_paths"] and API in ctx["paths"] and new in ctx["paths"]
    assert {"baseline.document", "evidence.stale"} <= {f["code"] for f in ctx["audit"]["findings"]}
    checked = payload(receipt(exe, repo, tmp_path, ctx, report_for(ctx, "原基线仍指向旧文件。")))
    assert checked["result"]["decision"] == "changes_requested"
    manifest = repo / ".mdf/manifest.yaml"
    manifest.write_text(manifest.read_text().replace(API, new))
    guide = "docs/system/testing/conventions.md"
    write(repo, guide, (repo / guide).read_text() + "\n验证 healthy 的返回类型。\n")
    commit(repo)
    current = integrate(exe, repo, base, sha(other))
    test = "grep -F docs/system/interfaces/http.md .mdf/manifest.yaml && " + HEALTH
    check_smart(repo, current, test, smart(exe, repo, current, test))
    _, ctx = audit(exe, repo, current)
    assert API in ctx["diff"] and new in ctx["diff"]
    checked = payload(receipt(exe, repo, tmp_path, ctx, report_for(ctx, "已更新接口基线，核对迁移前后内容与术语。")))
    require_evidence(current, ctx, checked, [API, new, "GLOSSARY.md", ".mdf/manifest.yaml", guide])


def test_bound_integration_from_plan_to_complete(python_exe, tmp_path):
    exe = python_exe
    other, repo, ledger = begin(exe, tmp_path, local={"src/own.py": "VALUE = 1\n"}, reviewed=True)
    base = sha(repo)
    baseline = {name: (ledger / name).read_bytes() for name in ("verification-report.json", "objectives.md")}
    write(other, "AGENTS.md", (other / "AGENTS.md").read_text() + "\n提交前须运行健康检查。\n")
    commit(other)
    target = sha(other)
    plan = integrate(exe, repo, base, target)
    assert plan["review"]["action"] == "focused" and not plan["verify"]["paths"]
    h1 = plan["head"]
    assert integrate(exe, repo, base, target)["review"] == plan["review"]
    path = tmp_path / "review.json"
    save(path, plan["review"])
    root = tmp_path / "full/next"
    payload(packet(exe, repo, root, "--single-incremental", "--against", base, "--paths-file", str(path)))
    finish(exe, repo, root)
    assert payload(packet(exe, repo, root, "--stage", "verify"))["result"]["valid"]
    assert read(state_path(repo, BRANCH))["review_bound"]
    bad = cli(exe, repo, "verify", "--repo", ".", "--scope", "smart", "--test", HEALTH)
    assert error_of(bad)["error"] == "verify_modules"
    evidence = smart(exe, repo, plan, HEALTH)
    check_smart(repo, plan, HEALTH, evidence)
    report = evidence.report
    _, ctx = audit(exe, repo, plan)
    assert ctx["paths"] == ["AGENTS.md"] and "提交前须运行健康检查" in ctx["diff"]
    review = report_for(ctx, "已检查规则、健康检查实现与执行结果。")
    checked = payload(receipt(exe, repo, tmp_path, ctx, review))
    require_evidence(plan, ctx, checked, ["AGENTS.md"])
    save(ledger / REPORT, report)
    commit(repo, "test: 保存本轮独立验证报告")
    payload(cli(exe, repo, "consolidate", "--repo", ".", "--incremental"))
    h2 = sha(repo)
    assert h2 != h1 and git(repo, "rev-list", "--parents", f"{h1}..{h2}").stdout.split() == [h2, h1]
    assert git(repo, "diff", "--name-only", h1, h2).stdout.splitlines() == [(ledger / REPORT).relative_to(repo).as_posix()]
    assert read(ledger / REPORT) == report
    assert git(repo, "ls-tree", h2, "--", (ledger / REPORT).relative_to(repo).as_posix()).stdout.startswith("100644 blob ")
    assert receipt(exe, repo, tmp_path, ctx, review).returncode
    with pytest.raises(AssertionError):
        check_smart(repo, plan, HEALTH, evidence)
    verified = payload(packet(exe, repo, root, "--stage", "verify"))["result"]
    assert verified["valid"] and verified["checked_head"] == h2 and verified["review_head"] == h1
    assert sha(other) == target and not git(repo, "status", "--porcelain").stdout
    done = payload(cli(exe, repo, "incremental-integration", "--repo", ".", "--complete",
                       "--reviewed-head", h2, "--summary", "已审根规则并运行健康检查，事实报告已在原头核验。"))
    assert done["completed"] and read(state_path(repo, BRANCH))["accepted_head"] == h2
    assert all((ledger / name).read_bytes() == body for name, body in baseline.items())
    write(other, "docs/notes.md", "第二轮仅备注。\n")
    commit(other)
    next_plan = integrate(exe, repo, h2, sha(other))
    assert [next_plan[k]["action"] for k in ("review", "verify", "fact")] == ["skip"] * 3
    assert "path_inputs" not in next_plan["fact"] and "audit_argv" not in next_plan["fact"]


def test_automatic_fact_merge_and_resolution_ignore(python_exe, tmp_path):
    exe = python_exe
    original = (FIXTURE / API).read_text()
    branch = original.replace("Current interfaces", "服务接口")
    other, repo, _ = begin(exe, tmp_path, modules=True, local={API: branch, "docs/notes.md": "分支记录。\n"})
    base = sha(repo)
    write(other, API, original + "\n服务正常时返回 True。\n")
    write(other, "docs/notes.md", "上游记录。\n")
    commit(other)
    assert error_of(cli(exe, repo, "incremental-integration", "--repo", "."))["error"] == "merge_conflict"
    assert git(repo, "diff", "--name-only", "--diff-filter=U").stdout.splitlines() == ["docs/notes.md"]
    assert (repo / API).read_text() == branch + "\n服务正常时返回 True。\n"
    write(repo, "docs/notes.md", "保留双方记录。\n")
    write(repo, "src/gen.py", "VALUE = 3\n")
    commit(repo)
    plan = integrate(exe, repo, base, sha(other))
    assert "src/gen.py" in plan["merges"][0]["resolution_paths"]
    assert plan["verify"]["action"] == "skip" and plan["review"]["action"] == "focused"
    assert plan["fact"]["action"] == "update_required" and plan["fact"]["conflicting_facts"] == [API]
    assert "return True" in (repo / "src/service.py").read_text()
    paths, ctx = audit(exe, repo, plan, updated=[API])
    assert API in paths["document_paths"] and paths["ignored"] == ctx["ignored"]
    checked = payload(receipt(exe, repo, tmp_path, ctx, report_for(ctx, "合入页面保留双方事实，生成文件具有有效排除。")))
    require_evidence(plan, ctx, checked, [API, "src/gen.py"])


def test_referenced_deletion_is_not_an_empty_audit(python_exe, tmp_path):
    exe = python_exe
    other, repo, _ = begin(exe, tmp_path, {"src/keep.py": "VALUE = 1\n"})
    base = sha(repo)
    (other / "src/service.py").unlink()
    commit(other)
    plan = integrate(exe, repo, base, sha(other))
    test = """python3 -B -c 'import importlib.util; assert importlib.util.find_spec("src.service") is None'"""
    check_smart(repo, plan, test, smart(exe, repo, plan, test))
    paths, ctx = audit(exe, repo, plan)
    assert paths is None and ctx["paths"] == ["src/service.py"]
    missing = {r["path"] for r in ctx["audit"]["findings"] if r["code"] == "evidence.missing_path"}
    assert {API, BOOK} <= missing
    review = report_for(ctx, "服务入口已删除，事实页仍引用旧实现。")
    assert receipt(exe, repo, tmp_path, ctx, dict(review, decision="pass")).returncode
    assert payload(receipt(exe, repo, tmp_path, ctx, review))["result"]["decision"] == "changes_requested"
