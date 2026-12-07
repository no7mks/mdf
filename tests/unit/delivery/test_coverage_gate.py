"""所有验证报告消费者共用的 coverage 证据校验。"""
import json

import pytest

from mdf_core.execution.coverage import summarize_coverage, valid_coverage
from mdf_core.execution.modules import parse_modules
from test_coverage import configuration


def evidence(tmp_path):
    targets = {"lines": 80}
    plan = parse_modules(configuration({"targets": targets})).verification()
    (tmp_path / "coverage.json").write_text(json.dumps({"metrics": {"lines": {"covered": 8, "total": 10}}}))
    item = dict(plan.plan("smoke")[-1], passed=True, exit_code=0, log="first", coverage=summarize_coverage(tmp_path, targets))
    return plan, item


@pytest.mark.parametrize("damage", ["coverage", "coverage_targets", "id", "command", "passed", "duplicate", "metric"])
def test_reject_invalid_or_missing_evidence(tmp_path, damage):
    plan, item = evidence(tmp_path)
    report = {"branch": "feature/app", "scope": "branch", "all_passed": True, "results": [item]}
    assert valid_coverage(plan, "feature/app", report)
    if damage == "duplicate":
        report["results"].append(item)
    elif damage == "metric":
        item["coverage"]["metrics"]["lines"]["covered"] = 7
    else:
        del item[damage]
    assert not valid_coverage(plan, "feature/app", report)
    assert valid_coverage(plan, "release/1.0.0", report)
    assert valid_coverage(plan, "adhoc/app", report)


def test_incremental_reuse_requires_original_path_or_new_measurement(tmp_path):
    plan, item = evidence(tmp_path)
    original = dict(item, passed=False, error="test_report_failed")
    evidence_data = {"original": original, "reused": [], "runs": []}
    item["incremental"] = evidence_data
    report = {"branch": "feature/app", "scope": "branch", "all_passed": True, "results": [item]}
    assert not valid_coverage(plan, "feature/app", report)
    evidence_data["reused"].append({"path": "first/coverage.json"})
    assert valid_coverage(plan, "feature/app", report)
    original.update(error="verify_command_failed", exit_code=1,
                    coverage=dict(item["coverage"], command_passed=False, all_passed=False))
    assert valid_coverage(plan, "feature/app", report)
    original.update(error="coverage_failed", coverage={"all_passed": False})
    assert not valid_coverage(plan, "feature/app", report)
    evidence_data["reused"].clear()
    evidence_data["runs"].append({"exit_code": 0, "log": "merged", "coverage": item["coverage"]})
    assert valid_coverage(plan, "feature/app", report)


@pytest.mark.parametrize("damage", [{"exit_code": False}, {"exit_code": 0.0}, {"log": True}, {"log": "  "},
                                    {"details": {"timeout_seconds": 1}}, {"log": "first"}])
def test_fresh_increment_after_passing_measurement(tmp_path, damage):
    plan, item = evidence(tmp_path)
    original = dict(item, passed=False, error="test_report_failed")
    (tmp_path / "coverage.json").write_text('{"metrics":{"lines":{"covered":9,"total":10}}}')
    item["coverage"] = summarize_coverage(tmp_path, item["coverage_targets"])
    run = dict(exit_code=0, log="merged", coverage=item["coverage"])
    item["incremental"] = {"original": original, "runs": [run], "reused": []}
    report = dict(branch="feature/app", scope="branch", all_passed=True, results=[item])
    assert valid_coverage(plan, "feature/app", report)
    run.update(damage)
    assert not valid_coverage(plan, "feature/app", report)


@pytest.mark.parametrize("damage", [{"log": 3}, {"log": " "}, {"details": {"timeout_seconds": 5}},
                                    {"error": "coverage_failed"}])
def test_invalid_original_cannot_supply_coverage(tmp_path, damage):
    plan, item = evidence(tmp_path)
    original = {**item, **damage}
    item["incremental"] = {"original": original, "reused": [f'{original["log"]}/coverage.json']}
    report = dict(branch="feature/app", scope="branch", all_passed=True, results=[item])
    assert not valid_coverage(plan, "feature/app", report)


@pytest.mark.parametrize("code", [False, 0.0, "0", None])
def test_exit_code_must_be_integer(tmp_path, code):
    plan, item = evidence(tmp_path)
    item["exit_code"] = code
    report = dict(branch="feature/app", scope="branch", all_passed=True, results=[item])
    assert not valid_coverage(plan, "feature/app", report)
