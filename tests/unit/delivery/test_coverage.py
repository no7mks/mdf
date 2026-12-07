"""Coverage 可选配置、精确阈值和统一报告失败语义。"""
import json

import pytest

from mdf_core.execution.coverage import parse_coverage, summarize_coverage
from mdf_core.execution.modules import parse_modules
from mdf_core.foundation.errors import MDFError


def configuration(coverage=None):
    module = {"sourceset": ["src/**"], "lint": "true", "build": "true",
              **{name: {"command": "test", "tests": ["tests/**"]} for name in ("quick", "smoke", "release")}}
    if coverage is not None:
        module["smoke"]["coverage"] = coverage
    return {"modules": {"app": module}}


def test_level_targets_are_independent():
    raw = configuration({"targets": {"lines": 90}})
    plan = parse_modules(raw).verification()
    assert plan.plan("smoke")[-1]["coverage_targets"] == {"lines": 90}
    assert "coverage_targets" not in plan.plan("release")[-1]
    raw["modules"]["app"]["release"]["coverage"] = {"targets": {"lines": 70}}
    assert parse_modules(raw).verification().plan("release")[-1]["coverage_targets"] == {"lines": 70}


@pytest.mark.parametrize("where", ["module", "verification", "quick", "smoke"])
def test_reject_invalid_locations_and_separate_command(where):
    raw = configuration()
    module = raw["modules"]["app"]
    parent = {"module": module, "verification": raw.setdefault("verification", {}), "quick": module["quick"],
              "smoke": module["smoke"]}[where]
    parent["coverage"] = {"targets": {"lines": 80}}
    if where == "smoke":
        parent["coverage"]["command"] = "separate"
    with pytest.raises(MDFError):
        parse_modules(raw)


@pytest.mark.parametrize("targets", [{}, {"lines": -1}, {"lines": 101}, {"lines": True},
                                     {"lines": "85"}, {"": 80}, {"lines": float("nan")},
                                     {"lines": float("inf")}, {"lines": 10**400}])
def test_invalid_coverage_targets(targets):
    with pytest.raises(MDFError, match="targets"):
        parse_coverage({"targets": targets}, "coverage")


@pytest.mark.parametrize("raw", [None, "check", {}, {"command": "check"},
                                 {"command": " ", "targets": {"lines": 80}}])
def test_invalid_coverage_definition(raw):
    with pytest.raises(MDFError):
        parse_coverage(raw, "coverage")


def test_coverage_is_reserved_for_named_suite():
    raw = configuration()
    raw["modules"]["app"]["named"] = ["coverage"]
    with pytest.raises(MDFError, match="named"):
        parse_modules(raw)


def test_reserved_coverage_error_identifies_the_reserved_entry():
    from mdf_core.execution.verification import parse_suite_names

    with pytest.raises(MDFError, match="coverage"):
        parse_suite_names(["coverage"])


def test_all_metrics_must_pass_and_threshold_is_not_rounded(tmp_path):
    path = tmp_path / "coverage.json"
    path.write_text(json.dumps({"metrics": {"lines": {"covered": 84999, "total": 100000},
                                             "branches": {"covered": 3, "total": 4}}}))
    with pytest.raises(MDFError) as error:
        summarize_coverage(tmp_path, {"lines": 85, "branches": 75})
    assert error.value.details["metrics"]["lines"]["passed"] is False
    assert error.value.details["metrics"]["branches"]["passed"] is True
    result = summarize_coverage(tmp_path, {"lines": 84.999, "branches": 75})
    assert result["all_passed"] is True
    assert json.loads((tmp_path / "coverage-summary.json").read_text()) == result


@pytest.mark.parametrize("data", [None, "invalid", {}, {"metrics": {}},
                                  {"metrics": {"lines": {"covered": 0, "total": 0}}},
                                  {"metrics": {"lines": {"covered": 2, "total": 1}}},
                                  {"metrics": {"lines": {"covered": True, "total": 1}}},
                                  {"metrics": {"lines": {"covered": 0.5, "total": 1}}}])
def test_missing_or_invalid_report_is_persisted_as_failure(tmp_path, data):
    if data is not None:
        (tmp_path / "coverage.json").write_text(data if isinstance(data, str) else json.dumps(data))
    with pytest.raises(MDFError):
        summarize_coverage(tmp_path, {"lines": 80})
    assert json.loads((tmp_path / "coverage-summary.json").read_text())["all_passed"] is False


def test_timeout_overrides_passing_reports(tmp_path):
    from mdf_core.execution.verify_run import run_verify_command

    command = ("echo '<testsuite><testcase/></testsuite>' > $MDF_REPORT_DIR/r.xml; "
               """echo '{"metrics":{"lines":{"covered":1,"total":1}}}' > $MDF_REPORT_DIR/coverage.json; """
               "exec sleep 5")
    with pytest.raises(MDFError) as failure:
        run_verify_command(tmp_path, command, entry="smoke", junit=True, coverage_targets={"lines": 80}, timeout=0.5)
    details = failure.value.details
    assert details["timeout_seconds"] == 0.5
    assert details["report"]["passed"] == 1
    assert details["coverage"]["metrics"]["lines"]["passed"] is True
    assert details["coverage"]["command_passed"] is False
    assert details["coverage"]["all_passed"] is False


@pytest.mark.parametrize("suite", ["quick", "lint", "build"])
def test_only_smoke_and_release_accept_mapping_overrides(suite):
    raw = configuration()
    raw["verification"] = {suite: {"command": "test"}}
    with pytest.raises(MDFError):
        parse_modules(raw)


@pytest.mark.parametrize("override", [True, False])
def test_null_coverage_is_invalid(override):
    raw = configuration()
    if override:
        raw["verification"] = {"release": {"command": "test", "coverage": None}}
    else:
        raw["modules"]["app"]["release"]["coverage"] = None
    with pytest.raises(MDFError):
        parse_modules(raw)


@pytest.mark.parametrize("xml,code", [("", "missing_test_report"),
                                      ("<testsuite><testcase><failure/></testcase></testsuite>", "test_report_failed")])
def test_double_failure_preserves_junit_error_and_both_reports(tmp_path, xml, code):
    from mdf_core.execution.verify_run import run_verify_command

    command = f"echo '{xml}' > $MDF_REPORT_DIR/r.xml" if xml else "true"
    with pytest.raises(MDFError) as failure:
        run_verify_command(tmp_path, command, entry="smoke", junit=True, coverage_targets={"lines": 80})
    assert failure.value.code == code
    assert failure.value.details["report"]["passed"] == 0
    assert failure.value.details["coverage"]["all_passed"] is False
