"""共用回执校验的字段路径、根对象与 incomplete 诊断。"""
import copy
import json

import pytest

from mdf_core.foundation.errors import MDFError
from mdf_core.reviewing.fact_report import validate_fact_report
from mdf_core.reviewing.packet_files import aggregate_pages, validate_pages_receipt
from mdf_core.reviewing.report import take_receipt, validate_boundary, validate_slot
from mdf_core.reviewing.schema import check
from mdf_core.reviewing.standalone import validate_against_report
from support_review import shard


def finding(slot, n, path="src/a.py"):
    return dict(id=f"r1-{slot}-f{n}", path=path, line=1, priority=2, trigger="触发", impact="影响", evidence=f"{path}:1")


def slot_row():
    slot = dict(slot_id="r1", shard_id="full", paths=["src/a.py"])
    row = shard(slot, "rules")
    row["findings"] = [finding("r1", i) for i in range(1, 6)]
    return slot, row


def ctx_for(slot):
    return dict(rules_sha256="rules", paths=slot["paths"],
                review_plan=dict(round_number=1, assigned_previous_findings={slot["slot_id"]: []}))


def caught(fn):
    with pytest.raises(MDFError) as caught_error:
        fn()
    err = caught_error.value
    assert err.code == "invalid_review_report"
    assert err.details and "path" in err.details
    return err


def test_schema_root_and_nested_paths():
    schema = dict(type="object", properties=dict(findings=dict(type="array", items=dict(
        type="object", properties=dict(priority=dict(type="integer", minimum=0, maximum=3)),
        required=["priority"], additionalProperties=False))), required=["findings"], additionalProperties=False)
    for raw in ([], None, "x"):
        err = caught(lambda value=raw: check(value, schema))
        assert err.details["path"] == "$"
    err = caught(lambda: check({"findings": [{"priority": 2}] * 4 + [{}]}, schema))
    assert err.details["path"] == "$.findings[4].priority"
    err = caught(lambda: check({"findings": [], "a.b": 1}, schema))
    assert err.details["path"] == '$["a.b"]'


def test_slot_priority_incomplete_and_no_mutation():
    slot, row = slot_row()
    packet = dict(packet_sha256="abc", slot=slot)
    row["packet_sha256"] = "abc"
    original = copy.deepcopy(row)
    body = take_receipt(row, packet)
    validate_slot(ctx_for(slot), slot, body, packet_only=True)
    assert row == original
    for value, path in ((None, "$.findings[4].priority"), (True, "$.findings[4].priority"),
                        (2.0, "$.findings[4].priority"), ("2", "$.findings[4].priority"),
                        (-1, "$.findings[4].priority"), (4, "$.findings[4].priority")):
        bad = copy.deepcopy(body)
        if value is None:
            bad["findings"][4].pop("priority")
        else:
            bad["findings"][4]["priority"] = value
        snapshot = copy.deepcopy(bad)
        err = caught(lambda item=bad: validate_slot(ctx_for(slot), slot, item, packet_only=True))
        assert err.details["path"] == path and bad == snapshot
    for value in (0, 3):
        good = copy.deepcopy(body)
        good["findings"][4]["priority"] = value
        validate_slot(ctx_for(slot), slot, good, packet_only=True)
    for incomplete, path in ((None, "$.incomplete"), ("x", "$.incomplete"), (["x"], "$.incomplete")):
        bad = copy.deepcopy(row)
        if incomplete is None:
            bad.pop("incomplete")
        else:
            bad["incomplete"] = incomplete
        err = caught(lambda item=bad: take_receipt(item, packet))
        assert err.details["path"] == path
    missing = copy.deepcopy(row)
    missing.pop("packet_sha256")
    err = caught(lambda: take_receipt(missing, packet))
    assert err.details["path"] == "$.packet_sha256"
    historical = copy.deepcopy(row)
    historical["incomplete"] = ["later"]
    kept = take_receipt(historical, packet, complete=False)
    assert kept["incomplete"] == ["later"] and historical["packet_sha256"] == "abc"


def test_boundary_and_pages_paths():
    page = dict(packet_sha256="p1", page_index=1, total_pages=2, rules_sha256="rules", round_number=1,
                expected_boundary_ids=["edge"], assigned_previous_findings=[], parent_adjudications={}, boundaries=[])
    row = dict(packet_sha256="p1", page_index=1, id="boundary", rules_sha256="rules", executed=True,
               independence_degraded=False, checks=[dict(boundary_id="edge", result="ok", evidence="src/a.py:1")],
               findings=[], previous_findings=[], incomplete=[])
    ctx = dict(rules_sha256="rules", review_plan=dict(round_number=1, boundaries=[],
                                                     assigned_previous_findings={"boundary": []}))
    body = take_receipt(row, page, "$.pages[0]", page_index=1)
    validate_boundary(ctx, body, ["edge"], [], packet_only=True, path="$.pages[0]")
    bad = copy.deepcopy(row)
    bad.pop("packet_sha256")
    err = caught(lambda: take_receipt(bad, page, "$.pages[0]", page_index=1))
    assert err.details["path"] == "$.pages[0].packet_sha256"
    pages = [page, dict(page, packet_sha256="p2", page_index=2)]
    rows = [row, dict(row, packet_sha256="p2", page_index=2)]
    aggregate_pages(ctx, pages, rows, packet_only=True)
    err = caught(lambda: validate_pages_receipt(ctx, pages, {"pages": rows, "packet_sha256": "index"}))
    assert err.details["path"] == "$.packet_sha256"
    err = caught(lambda: validate_pages_receipt(ctx, pages, {"pages": "oops"}))
    assert err.details["path"] == "$.pages"
    swapped = [rows[1], rows[0]]
    err = caught(lambda: aggregate_pages(ctx, pages, swapped, packet_only=True))
    assert err.details["path"] == "$.pages[0].page_index"
    pair = [list(rows[0].items()), rows[1]]
    err = caught(lambda: aggregate_pages(ctx, pages, pair, packet_only=True))
    assert err.details["path"] == "$.pages[0]"
    err = caught(lambda: aggregate_pages(ctx, pages, None, packet_only=True))
    assert err.details["path"] == "$.pages"


def test_packet_only_skips_untouched_path_owner_check():
    slot = dict(slot_id="r1", shard_id="full", paths=["src/a.py"])
    old = dict(id="r1-r1-f1", path="other.py", untouched_path=True, priority=2)
    ctx = dict(rules_sha256="rules", paths=slot["paths"],
               review_plan=dict(round_number=2, assigned_previous_findings={"r1": [old]}))
    row = shard(slot, "rules", assigned=[old])
    row["previous_findings"][0]["evidence"] = "other.py:1"
    validate_slot(ctx, slot, row, packet_only=True)
    err = caught(lambda: validate_slot(ctx, slot, row, packet_only=False))
    assert err.details["path"] == "$.previous_findings[0].evidence"


def test_item_paths_for_mismatch_duplicate_and_handoff():
    slot = dict(slot_id="r1", shard_id="full", paths=["src/a.py"])
    old = [dict(id="r1-r1-f1", path="src/a.py", untouched_path=False, priority=2),
           dict(id="r1-r1-f2", path="src/a.py", untouched_path=False, priority=2)]
    ctx = dict(rules_sha256="rules", paths=slot["paths"],
               review_plan=dict(round_number=2, assigned_previous_findings={"r1": old}))
    row = shard(slot, "rules", assigned=old)
    validate_slot(ctx, slot, row, packet_only=True)
    bad = copy.deepcopy(row)
    bad["previous_findings"][1]["id"] = "r1-r1-f9"
    err = caught(lambda: validate_slot(ctx, slot, bad, packet_only=True))
    assert err.details["path"] == "$.previous_findings[1].id"
    bad = copy.deepcopy(row)
    bad["previous_findings"][1]["id"] = bad["previous_findings"][0]["id"]
    err = caught(lambda: validate_slot(ctx, slot, bad, packet_only=True))
    assert err.details["path"] == "$.previous_findings[1].id"
    bad = copy.deepcopy(row)
    bad["previous_findings"] = bad["previous_findings"][:1]
    err = caught(lambda: validate_slot(ctx, slot, bad, packet_only=True))
    assert err.details["path"] == "$.previous_findings"
    reopen = copy.deepcopy(row)
    reopen["previous_findings"][0]["state"] = "reopened"
    err = caught(lambda: validate_slot(ctx, slot, reopen, packet_only=True))
    assert err.details["path"] == "$.findings"
    reopen["findings"] = [finding("r1", 1)]
    reopen["findings"][0]["id"] = "r1-r1-f1"
    reopen["findings"][0]["priority"] = 1
    err = caught(lambda: validate_slot(ctx, slot, reopen, packet_only=True))
    assert err.details["path"] == "$.findings[0].priority"
    good = copy.deepcopy(row)
    good["handoff_digest"]["exported_changes"] = ["x" * 240] * 30
    validate_slot(ctx, slot, good, packet_only=True)
    bad = copy.deepcopy(row)
    bad["handoff_digest"]["boundary_hints"] = ["ok", "  "]
    err = caught(lambda: validate_slot(ctx, slot, bad, packet_only=True))
    assert err.details["path"] == "$.handoff_digest.boundary_hints[1]"
    bad = copy.deepcopy(row)
    bad["handoff_digest"]["exported_changes"] = ["x" * 241]
    err = caught(lambda: validate_slot(ctx, slot, bad, packet_only=True))
    assert err.details["path"] == "$.handoff_digest.exported_changes[0]"
    page = dict(packet_sha256="p1", page_index=1, total_pages=2, rules_sha256="rules", round_number=1,
                expected_boundary_ids=["a", "b"], assigned_previous_findings=[], parent_adjudications={}, boundaries=[])
    checks = [dict(boundary_id=key, result="ok", evidence="src/a.py:1") for key in ("a", "b")]
    brow = dict(id="boundary", rules_sha256="rules", executed=True, independence_degraded=False,
                checks=checks, findings=[], previous_findings=[], incomplete=[])
    bctx = dict(rules_sha256="rules", review_plan=dict(round_number=1, boundaries=[],
                                                      assigned_previous_findings={"boundary": []}))
    validate_boundary(bctx, brow, ["a", "b"], [], packet_only=True, path="$.pages[0]")
    bad = copy.deepcopy(brow)
    bad["checks"][1]["boundary_id"] = "other"
    err = caught(lambda: validate_boundary(bctx, bad, ["a", "b"], [], packet_only=True, path="$.pages[0]"))
    assert err.details["path"] == "$.pages[0].checks[1].boundary_id"
    bad = copy.deepcopy(brow)
    bad["checks"][1]["boundary_id"] = "a"
    err = caught(lambda: validate_boundary(bctx, bad, ["a", "b"], [], packet_only=True, path="$.pages[0]"))
    assert err.details["path"] == "$.pages[0].checks[1].boundary_id"
    bad = copy.deepcopy(brow)
    bad["checks"] = bad["checks"][:1]
    err = caught(lambda: validate_boundary(bctx, bad, ["a", "b"], [], packet_only=True, path="$.pages[0]"))
    assert err.details["path"] == "$.pages[0].checks"


def test_against_and_fact_nested_paths():
    schema = dict(type="object", properties=dict(shard_reports=dict(type="array", items=dict(
        type="object", properties=dict(findings=dict(type="array", items=dict(
            type="object", properties=dict(priority=dict(type="integer")), required=["priority"],
            additionalProperties=False))), required=["findings"], additionalProperties=False))),
        required=["shard_reports"], additionalProperties=False)
    report = dict(shard_reports=[dict(findings=[{}])])
    err = caught(lambda: check(report, schema))
    assert err.details["path"] == "$.shard_reports[0].findings[0].priority"
    fact_schema = json.loads((__import__("pathlib").Path(__file__).resolve().parents[3] /
                              "skills/mdf/assets/templates/against-fact-audit-report.schema.json").read_text())
    broken = dict(schema_version=3, rules_sha256="r", context_sha256="c", decision="pass", incomplete=[],
                  mode="against", paths=[], findings=[{}], operation="fact-audit", implementation_paths=[],
                  document_paths=[], warnings=[], against="a", worktree_sha256="w", related_documents=[])
    err = caught(lambda: check(broken, fact_schema))
    assert err.details["path"] == "$.findings[0].id"
    with pytest.raises(MDFError) as against:
        validate_against_report({}, [])
    assert against.value.code == "invalid_review_report" and against.value.details["path"] == "$"
    with pytest.raises(MDFError) as against_null:
        validate_against_report({}, None)
    assert against_null.value.details["path"] == "$"
    with pytest.raises(MDFError) as fact:
        validate_fact_report({}, [])
    assert fact.value.code == "invalid_review_report" and fact.value.details["path"] == "$"
    with pytest.raises(MDFError) as fact_null:
        validate_fact_report({}, None)
    assert fact_null.value.details["path"] == "$"
