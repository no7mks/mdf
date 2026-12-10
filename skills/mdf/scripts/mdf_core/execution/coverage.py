"""可选 coverage 配置与项目统一 JSON 报告的确定性判定。"""
import json
import math
from fractions import Fraction
from pathlib import Path

from mdf_core.foundation.errors import MDFError


def parse_coverage(raw, label):
    if not isinstance(raw, dict) or set(raw) != {"targets"}:
        raise MDFError(f"{label} 只能含 targets", code="invalid_coverage")
    targets = raw["targets"]
    if not isinstance(targets, dict) or not targets:
        raise MDFError(f"{label}.targets 必须是非空 mapping", code="invalid_coverage")
    for metric, target in targets.items():
        if (not isinstance(metric, str) or not metric.strip()
                or type(target) not in (int, float) or not 0 <= target <= 100
                or not math.isfinite(target)):
            raise MDFError(f"{label}.targets 需要非空 metric 与 0–100 的有限数", code="invalid_coverage")
    return {"targets": dict(targets)}


def measure(metrics, targets):
    if not isinstance(metrics, dict):
        raise ValueError("metrics 必须是 mapping")
    results = {}
    for name, target in targets.items():
        counts = metrics[name]
        covered, total = counts["covered"], counts["total"]
        if type(covered) is not int or type(total) is not int or not 0 <= covered <= total or total <= 0:
            raise ValueError(f"{name} 需要 0 <= covered <= total 且 total > 0 的整数")
        results[name] = {"covered": covered, "total": total, "target": target,
                         "actual": covered * 100 / total,
                         "passed": covered * 100 >= Fraction(str(target)) * total}
    return results


def summarize_coverage(directory: Path, targets, *, command_passed=True):
    path = directory / "coverage.json"
    try:
        if path.is_symlink():
            raise ValueError("coverage.json 不得为 symlink")
        data = json.loads(path.read_text(encoding="utf-8"))
        results = measure(data["metrics"], targets)
        summary = {"metrics": results,
                   "all_passed": command_passed and all(item["passed"] for item in results.values())}
    except (OSError, ValueError, KeyError, TypeError) as exc:
        summary = {"all_passed": False, "error": str(exc)}
    summary.update(targets=targets, command_passed=command_passed)
    (directory / "coverage-summary.json").write_text(json.dumps(summary, ensure_ascii=False, indent=2) + "\n", encoding="utf-8")
    if not summary["all_passed"]:
        raise MDFError("coverage 报告无效或未达到 target", code="coverage_failed", details=summary)
    return summary


def matches(summary, targets):
    """从 counts 重算每个 metric，拒绝只声明通过或篡改阈值的证据。"""
    if (not isinstance(summary, dict) or summary.get("all_passed") is not True
            or summary.get("command_passed") is not True or "error" in summary):
        return False
    return metrics_pass(summary, targets)


def metrics_pass(summary, targets):
    try:
        metrics = summary["metrics"]
        expected = measure(metrics, targets)
        return (same_targets(summary.get("targets"), targets) and metrics == expected
                and all(metrics[name]["passed"] is True for name in targets))
    except (ValueError, KeyError, TypeError):
        return False


def same_targets(actual, expected):
    return actual == expected and all(type(v) in (int, float) for v in actual.values())


def valid_coverage(verification, branch, report, *, kind=None):
    from mdf_core.execution.verification import required_suite
    from mdf_core.workspace.gitutil import branch_details

    kind = kind or branch_details(branch)["kind"]
    if kind == "adhoc":
        return True
    items = verification._items_for_entry(required_suite(kind))
    results = report.get("results", [])
    for item in items:
        targets = item.get("coverage_targets")
        if not targets:
            continue
        if (report.get("branch") != branch or report.get("scope") != "branch"
                or report.get("all_passed") is not True or not isinstance(results, list)):
            return False
        found = [r for r in results if isinstance(r, dict) and r.get("id") == item["id"]]
        if len(found) != 1:
            return False
        result = found[0]
        if (result.get("passed") is not True or result.get("command") != item["command"]
                or not same_targets(result.get("coverage_targets"), targets)
                or not matches(result.get("coverage"), targets)):
            return False
        if "incremental" not in result and not _successful_exit(result):
            return False
        if "incremental" in result and not valid_increment(result, targets):
            return False
    return True


def _successful_exit(item):
    return type(item.get("exit_code")) is int and item["exit_code"] == 0 and not _timed_out(item)


def _timed_out(item):
    details = item.get("details")
    return "timeout_seconds" in item or (isinstance(details, dict) and "timeout_seconds" in details)


def _has_log(item):
    return isinstance(item.get("log"), str) and bool(item["log"].strip())


def valid_increment(result, targets):
    from mdf_core.execution.verification import incremental_result_passed

    if not incremental_result_passed(result):
        return False
    evidence = result["incremental"]
    first = evidence["original"]
    original = first.get("coverage")
    log = first.get("log")
    path = f"{log}/coverage.json"
    reused = evidence.get("reused", [])
    if not isinstance(reused, list):
        return False
    recorded = any(r == path or isinstance(r, dict) and r.get("path") == path for r in reused)
    if recorded:
        # 失败 case 可使原命令退出非零，超时中断的测量则不能复用。
        return (_has_log(first) and not _timed_out(first) and first.get("error") != "coverage_failed"
                and metrics_pass(original, targets) and result["coverage"]["metrics"] == original["metrics"])
    runs = evidence.get("runs")
    return isinstance(runs, list) and any(
        isinstance(run, dict) and _successful_exit(run) and _has_log(run)
        and run["log"] != log and matches(run.get("coverage"), targets)
        and run["coverage"] == result["coverage"] for run in runs)
