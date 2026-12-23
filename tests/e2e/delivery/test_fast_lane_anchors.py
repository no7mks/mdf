"""T05 历史分级、混合 evidence 拦截及后续标准 feature 全仓验收。"""
import json
from pathlib import Path

import pytest

from mdf_core.inspection.fast_lane import classify
from mdf_core.lifecycle import fast_lane_flow as flow
from mdf_core.lifecycle.manual import STEPS
from mdf_test_support import git, mdf, payload
from support_delivery import commit, write_change
from support_github_flow import github_flow_repo
from test_fast_lane_code import start, fake_reviewer

MIXED = "src/mixed.py"
BODY = "# mdf:contract:start api\nvalue = 1\n# mdf:contract:end api\n"


def setup(tmp_path, mixed=False):
    repo = github_flow_repo(tmp_path)
    (repo / MIXED).write_text(BODY)
    mod = repo / ".mdf/modules.yaml"
    mod.write_text(mod.read_text().replace("    ignore:", '    contracts: ["src/service.py"]\n    ignore:', 1))
    doc = repo / "docs/system/interfaces/mixed.md"
    doc.write_text("---\ndoc_type: system-interfaces\nevidence:\n  - path: src/mixed.py\n    region: api\n---\n\n# 契约\n")
    if mixed:
        (doc.parent / "directory.md").write_text("---\ndoc_type: system-interfaces\nevidence: [src]\n---\n\n# 目录\n")
    commit(repo)
    return repo


@pytest.mark.parametrize("kind", ["contract", "inside", "reverted"])
def test_policy_ref_checks_every_commit(python_exe, tmp_path, kind):
    repo = setup(tmp_path)
    work, base = start(python_exe, repo)
    target = work / ("src/service.py" if kind == "contract" else MIXED)
    target.write_text(BODY.replace(" = 1", " = 2"))
    commit(work)
    if kind == "reverted":
        target.write_text(BODY + "# private\n")
        commit(work)
    result = classify(work, base, "HEAD", source="fast/micro")
    assert result["tier"] == "standard"
    assert result["reason_code"] == ("fast_lane_contract_touched" if kind == "contract" else "fast_lane_anchor_changed")


@pytest.mark.parametrize("mixed", [True, False])
def test_finish_and_following_consolidate(python_exe, tmp_path, monkeypatch, mixed):
    repo = setup(tmp_path, mixed=mixed)
    work, base = start(python_exe, repo)
    (work / MIXED).write_text(BODY + "# private\n")
    commit(work)
    assert classify(work, base, "HEAD", source="fast/micro")["tier"] == "code"
    monkeypatch.setattr(flow, "invoke", fake_reviewer([]))
    checked = mdf(python_exe, "fast-lane", "check", "--repo", str(work))
    finished = mdf(python_exe, "fast-lane", "finish", "--repo", str(work), "--message", "refactor: 整理私有实现")
    if mixed:
        for result in checked, finished:
            assert result.returncode
            error = json.loads(result.stderr.splitlines()[-1])
            assert error["error"] == "audit_not_passed"
            assert any(f["code"] == "evidence.stale" and f["path"].endswith("/directory.md") for f in error["details"])
        assert git(repo, "rev-parse", "HEAD").stdout.strip() == base
        import importlib.util
        from types import SimpleNamespace
        from mdf_core.foundation.errors import MDFError
        from mdf_test_support import skill_dir
        spec = importlib.util.spec_from_file_location("ci_fast_anchor_review", skill_dir("mdf") / "assets/ci/review.py")
        reviewer = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(reviewer)
        monkeypatch.setattr(reviewer, "invoke", lambda *_: pytest.fail("stale 候选不应进入轻审"))
        args = SimpleNamespace(repo=str(work), output_dir=str(tmp_path / "ci"), head="HEAD", policy_ref=base,
                               source="fast/micro", target="master", backend="codex")
        with pytest.raises(MDFError) as failure:
            reviewer.run(args)
        assert failure.value.code == "audit_not_passed"
        return
    payload(checked)
    payload(finished)
    assert not (repo / ".mdf/evidence.lock").exists()
    obj = tmp_path / "manual.md"
    obj.write_text("# 目标\n\n## 步骤\n\n" + "".join(f"- [{'x' if step == 'start' else ' '}] {step}\n" for step in STEPS))
    started = payload(mdf(python_exe, "start", "--repo", str(repo), "--kind", "feature", "--manual",
                          "--name", "downstream", "--objectives-file", str(obj)))
    owner = Path(started["worktree"])
    root = write_change(owner, started["branch"], "downstream")
    change = root / "CHANGE.md"
    change.write_text(change.read_text().replace("change_kind: fix", "change_kind: feature"))
    objectives = root / "objectives.md"
    objectives.write_text(objectives.read_text().replace("[ ]", "[x]").replace("[x] consolidate", "[ ] consolidate"))
    commit(owner)
    result = payload(mdf(python_exe, "consolidate", "--repo", str(owner)))
    assert result["completed"] and result["strict"]["findings"] == []
    assert not (owner / ".mdf/evidence.lock").exists()
