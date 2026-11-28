"""对象扫描容错不能放宽引用门槛；trunk 不接收维护线处置。"""
import pytest

from mdf_core.foundation.errors import MDFError
from mdf_core.reconciliation.evidence import require_object_outcomes
from mdf_core.reconciliation.records import prepare_records
from support_reconcile import repository, change, proof


@pytest.mark.parametrize("contents", ["<html>unrelated</html>", "---\ninvalid entry\n---\n", "---\ntype: bug\n---\n",
                                      "---\nid: 42\n---\n", "---\nid: []\n---\n", "---\nid: {}\n---\n"])
@pytest.mark.parametrize("referenced", [False, True])
def test_unrelated_invalid_objects_do_not_block_outcomes(tmp_path, contents, referenced):
    root = tmp_path / "docs/bugs"
    root.mkdir(parents=True)
    for name in ("unrelated.html", "incomplete.md"):
        (root / name).write_text(contents)
    (root / "bug-AB12-fixed.md").write_text("---\nid: bug-AB12\ntype: bug\nstatus: closed\nfixed_in: 1.3.0\n---\n")
    require_object_outcomes(tmp_path, {"version": "1.3.0", "fixed": ["bug-AB12"] if referenced else [],
                                      "proposals": [], "closed": []})


@pytest.mark.parametrize("problem", ["missing", "malformed", "missing-id", "duplicate", "wrong-status", "wrong-version"])
def test_invalid_referenced_object_still_fails(tmp_path, problem):
    root = tmp_path / "docs/bugs"
    root.mkdir(parents=True)
    text = "---\nid: bug-AB12\ntype: bug\nstatus: closed\nfixed_in: 1.3.0\n---\n"
    if problem == "malformed":
        text = "---\ninvalid entry\n---\n"
    elif problem == "missing-id":
        text = text.replace("id: bug-AB12\n", "")
    elif problem == "wrong-status":
        text = text.replace("status: closed", "status: open")
    elif problem == "wrong-version":
        text = text.replace("1.3.0", "1.2.0")
    if problem != "missing":
        (root / "bug-AB12-fixed.md").write_text(text)
    if problem == "duplicate":
        archive = root / "archive/1.3"
        archive.mkdir(parents=True)
        (archive / "bug-AB12-fixed.md").write_text(text)
    with pytest.raises(MDFError) as caught:
        require_object_outcomes(tmp_path, {"version": "1.3.0", "fixed": ["bug-AB12"]})
    assert caught.value.code == "object_evidence_required"


@pytest.mark.parametrize("raw", [[], None, [{"bug_id": "bug-AB12", "trunk_disposition": "trunk_not_affected", "reason": "仅维护线"}]])
def test_trunk_record_rejects_trunk_fixes(tmp_path, raw):
    repo = repository(tmp_path)
    head = change(repo)
    release = {"version": "1.3.0", "previous_version": "1.2.0", "record_mode": "ledgerless", "head": head,
               "base": "v1.2.0", "kind": "release", "source": "release/1.3.0", "release_line": "master"}
    spec = {"commit": head, "fact": proof(repo), "trunk_fixes": raw,
            "changes": [{"slug": "external-work", "commits": [head], "release_notes": {"Changed": ["已核实的实现"]}}]}
    with pytest.raises(MDFError) as caught:
        prepare_records(repo, release, spec, "2026-11-28")
    assert caught.value.code == "invalid_closeout_spec"
