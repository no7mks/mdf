"""非 support 发布线在 apply 写入任何材料之前拒绝 trunk_fixes。"""
import json

import pytest

from mdf_test_support import git
from support_github_flow import error_of
from support_reconcile import repository, change, prepare, apply, spec_file


@pytest.mark.parametrize("historical", [False, True])
def test_trunk_fixes_rejected_without_record_changes(python_exe, tmp_path, historical):
    repo = repository(tmp_path)
    if not historical:
        git(repo, "switch", "-c", "release/1.3.0")
    head = change(repo)
    if historical:
        git(repo, "tag", "v1.3.0")
    work = prepare(python_exe, repo)
    spec = spec_file(tmp_path, work, head)
    data = json.loads(spec.read_text())
    data["trunk_fixes"] = [{"bug_id": "bug-CD34", "trunk_disposition": "trunk_not_affected", "reason": "仅维护线"}]
    spec.write_text(json.dumps(data))
    before = git(work, "rev-parse", "HEAD").stdout
    assert error_of(apply(python_exe, work, spec))["error"] == "invalid_closeout_spec"
    assert git(work, "rev-parse", "HEAD").stdout == before
    assert not (work / "changes/1.3.0").exists()
    assert not git(work, "status", "--porcelain").stdout
