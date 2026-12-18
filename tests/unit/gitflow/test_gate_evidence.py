"""保留通用状态归属与合流回执检查。"""
import json

import pytest

from mdf_core.foundation.errors import MDFError
from mdf_core.integrations.integration_gate import latest_statuses, CONTEXT


def test_latest_status_across_pages():
    row = dict(created_at="2026-12-01T00:00:00Z", state="failure")
    values = latest_statuses([dict(row, id=i, context=value) for i, value in enumerate(["CI", "ci", CONTEXT, CONTEXT.upper()], 1)])
    assert set(values) == {"CI", "ci", CONTEXT}
    assert values[CONTEXT]["id"] == 4


@pytest.mark.parametrize("attempt", [
    {"target": "develop"}, {"target_head": "b"*40}, {"review_snapshot": {"head": "a"*40}}, {"review_bound": True},
    {"merge_input": {"before": "a"*40, "other": "b"*40}},
])
def test_unfinished_integration_needs_acceptance(tmp_path, monkeypatch, attempt):
    from mdf_core.lifecycle import pull_finish, consolidation, target_integration
    head = "a"*40
    from mdf_core.lifecycle import catchup, pull_cleanup
    monkeypatch.setattr(catchup, "pending_attempt", lambda *_: False)
    monkeypatch.setattr(consolidation, "record_path", lambda *_: tmp_path / "missing")
    receipt = tmp_path / "attempt.json"
    monkeypatch.setattr(target_integration, "state_path", lambda *_: receipt)
    receipt.write_text(json.dumps({"base": head}))
    pull_cleanup.receipts(tmp_path, "adhoc/demo", head)
    receipt.write_text(json.dumps({"base": head, **attempt}))
    with pytest.raises(MDFError) as caught:
        pull_cleanup.receipts(tmp_path, "adhoc/demo", head)
    assert caught.value.code == "pull_state_changed"
    receipt.write_text(json.dumps({"base": head, **attempt, "accepted_head": head}))
    pull_cleanup.receipts(tmp_path, "adhoc/demo", head)
