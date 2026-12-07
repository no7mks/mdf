"""交付 coverage 的配置、清单与报告一致性。"""
import json
import re

from mdf_core.execution.verification import repo_verification
from mdf_core.foundation.errors import MDFError
from mdf_core.lifecycle.delivery_state import safe


def targets(repo):
    return repo_verification(repo).coverage_items()


def start_steps(checklist, enabled):
    from mdf_core.lifecycle.stage_route import parse_items

    items = parse_items(checklist)
    if enabled and not any(item["name"] == "coverage" for item in items):
        checklist = re.sub(r"(?m)^- \[ \] verify [^\n]+\n", lambda m: m[0] + "- [ ] coverage\n", checklist, count=1)
        items = parse_items(checklist)
    check_position([item["name"] for item in items], enabled)
    if any(item["checked"] and item["name"] == "coverage" for item in items):
        raise MDFError("启动时 coverage 必须未勾选", code="invalid_objectives")
    return checklist


def check_position(names, enabled):
    if not enabled and "coverage" not in names:
        return
    i = names.index("coverage") if "coverage" in names else -1
    if not (enabled and names.count("coverage") == 1 and 0 < i < len(names) - 1
            and names[i-1].startswith("verify ") and names[i+1].startswith("fact ")):
        raise MDFError("coverage 配置与 verify、coverage、fact 清单顺序不符", code="invalid_objectives")


REPORTS = ("coverage-report.json", "catch-up-coverage-report.json", "incremental-integration-coverage-report.json")


def passed(report, branch):
    if not (isinstance(report, dict) and report.get("branch") == branch and report.get("all_passed") is True):
        return False
    results = report.get("results")
    return (isinstance(results, list) and bool(results)
            and all(isinstance(r, dict) and r.get("passed") is True and type(r.get("exit_code")) is int
                    and r["exit_code"] == 0 and isinstance(r.get("log"), str) and r["log"]
                    and isinstance(r.get("report"), dict) and r["report"].get("all_passed") is True
                    and isinstance(r.get("command"), str) and isinstance(r.get("coverage_targets"), dict)
                    and r["coverage_targets"] and all(type(v) in (int, float) for v in r["coverage_targets"].values())
                    for r in results))


def valid(report, branch, items):
    if not items or not passed(report, branch):
        return False
    results = report["results"]
    fields = ("id", "module", "command", "coverage_targets")
    return len(results) == len(items) and all(
        all(r.get(key) == item.get(key) for key in fields) for r, item in zip(results, items)
    )


def valid_series(reports, branch, items):
    return (REPORTS[0] in reports and all(passed(r, branch) for r in reports.values())
            and any(valid(r, branch, items) for r in reports.values()))


def read_passed(path, branch, items):
    try:
        report = json.loads(path.read_text(encoding="utf-8"))
    except (OSError, ValueError):
        return None
    return report if valid(report, branch, items) else None


def resuming_increment(repo, branch):
    from mdf_core.lifecycle.catchup import pending_attempt
    from mdf_core.lifecycle.target_integration import state_path
    from mdf_core.lifecycle.delivery_state import read_json

    path = state_path(repo, branch)
    if pending_attempt(repo, branch):
        return True
    state = read_json(path) if path.is_file() else {}
    from mdf_core.workspace.merge_policy import sha
    accepted = state.get("accepted_head")
    return accepted != sha(repo, "HEAD") if accepted else "target" in state


def fresh_increment(repo, plan, rel):
    """只认本轮提交的报告；报告之后的验证输入变化必须重新采集。"""
    from mdf_core.execution.verification_inputs import document_path, input_patterns, is_input
    from mdf_core.lifecycle.delivery_state import git

    base, head = plan["base"], plan["head"]
    if not git(repo, "diff", "--name-only", base, head, "--", rel).stdout.strip():
        return False
    # 跟随报告内容所在的 parent，合入旧报告的 merge 不能充当采集点。
    last = git(repo, "log", "-1", "--format=%H", f"{base}..{head}", "--", rel).stdout.strip()
    if not last:
        return False
    from mdf_core.workspace.clear_commits import changed_paths
    paths = changed_paths(repo, last, head)
    if last != head:
        # 同时覆盖报告提交之后改动再还原的输入。
        later = git(repo, "log", "--ancestry-path", "--no-merges", "--no-renames", "--format=",
                    "--name-only", "-z", f"{last}..{head}", "--").stdout
        paths.update(later.split("\0"))
    declared = input_patterns(repo)
    return all(document_path(path) and not is_input(path, declared) for path in paths if path)


def require(repo, root, branch, *, ledger=True, plan=None, prefix="", preparing=False):
    items = targets(repo)
    if ledger:
        from mdf_core.lifecycle.stage_route import parse_items
        steps = parse_items(safe(repo, root / "objectives.md").read_text())
        check_position([step["name"] for step in steps], bool(items))
        if any(s["name"] == "coverage" and not s["checked"] for s in steps):
            raise MDFError("coverage 尚未完成", code="stage_prerequisite")
    if not items:
        return
    from mdf_core.lifecycle.delivery_state import read_json
    reports = {}
    names = REPORTS[:1] if preparing else REPORTS
    for name in names:
        path = safe(repo, root / name)
        if path.is_file():
            reports[name] = read_json(path)
    if preparing:
        if not passed(reports.get(REPORTS[0]), branch):
            raise MDFError("缺少通过的 coverage-report.json", code="coverage_required")
        return
    if plan and plan["coverage"]["action"] != "skip":
        name = prefix + "-coverage-report.json"
        rel = (root / name).relative_to(repo).as_posix()
        if not valid(reports.get(name), branch, items) or not fresh_increment(repo, plan, rel):
            raise MDFError(f"本轮须重新生成并提交 {name}", code="coverage_required")
    if not valid_series(reports, branch, items):
        raise MDFError("coverage-report.json 缺失、失败或与当前配置不符", code="coverage_required")
