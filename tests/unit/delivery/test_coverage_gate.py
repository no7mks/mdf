"""交付 coverage 的清单、历史证据与续办状态。"""
import json

import pytest

from mdf_core.foundation.errors import MDFError
from mdf_core.lifecycle import coverage_gate as gate


@pytest.mark.parametrize("suffix", ["", "  ", "（自动验收）", " （说明）  "])
def test_start_parses_the_same_labels_as_route(suffix):
    steps = f"- [ ] verify branch\n- [ ] coverage{suffix}\n- [ ] fact audit\n"
    assert gate.start_steps(steps, True) == steps
    with pytest.raises(MDFError):
        gate.start_steps(steps.replace("[ ] coverage", "[x] coverage"), True)
    with pytest.raises(MDFError):
        gate.start_steps(steps, False)


@pytest.mark.parametrize("names", [
    ["verify branch", "fact audit"], ["coverage", "verify branch", "fact audit"],
    ["verify branch", "coverage", "coverage", "fact audit"], ["verify branch", "fact audit", "coverage"],
])
def test_position_rejects_missing_misordered_or_duplicate_steps(names):
    with pytest.raises(MDFError):
        gate.check_position(names, True)


def test_series_needs_passing_baseline_and_current_config():
    branch = "feature/example"
    item = {"id": "coverage", "command": "measure", "coverage_targets": {"lines": 90}}
    result = dict(item, passed=True, exit_code=0, log="logs", report={"all_passed": True})
    report = dict(branch=branch, results=[result], all_passed=True)
    old = dict(report, results=[dict(result, command="old")])
    assert gate.passed(old, branch) and not gate.valid(old, branch, [item])
    assert gate.valid(report, branch, [item]) and not gate.valid(report, "other", [item])
    assert not gate.valid_series({gate.REPORTS[1]: report}, branch, [item])
    assert gate.valid_series({gate.REPORTS[0]: old, gate.REPORTS[1]: report}, branch, [item])
    for broken in ({"passed": False}, {"exit_code": 1}, {"report": {}}, {"coverage_targets": {"lines": True}}):
        failed = dict(report, results=[dict(result, **broken)])
        assert not gate.passed(failed, branch)
        assert not gate.valid_series({gate.REPORTS[0]: report, gate.REPORTS[1]: failed}, branch, [item])


@pytest.mark.parametrize("state,expected", [
    ({"base": "old"}, False), ({"base": "old", "target": "develop"}, True),
    ({"target": "develop", "accepted_head": "now"}, False),
    ({"target": "develop", "accepted_head": "old"}, True),
])
def test_resume_distinguishes_initial_receipt_and_rework(tmp_path, monkeypatch, state, expected):
    from mdf_core.lifecycle import catchup, target_integration
    from mdf_core.workspace import merge_policy
    path = tmp_path / "integration.json"
    path.write_text(json.dumps(state))
    monkeypatch.setattr(catchup, "pending_attempt", lambda *_: False)
    monkeypatch.setattr(target_integration, "state_path", lambda *_: path)
    monkeypatch.setattr(merge_policy, "sha", lambda *_: "now")
    assert gate.resuming_increment(tmp_path, "feature/example") is expected
