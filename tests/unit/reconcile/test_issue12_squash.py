"""连续 squash 同步可证明的 consolidation 起点，不留下失效端点。"""
import json

from mdf_test_support import git
from support_reconcile import repository, change
from support_delivery import commit
from mdf_core.lifecycle.squash_state import paths, covered_by_consolidation
from mdf_core.lifecycle.delivery_state import write_json
from mdf_core.workspace.squash import check
from squash_execute import execute


def test_second_squash_preserves_mapped_consolidation_start(tmp_path):
    repo = repository(tmp_path)
    git(repo, "switch", "-c", "release/1.3.0")
    floor = git(repo, "rev-parse", "HEAD").stdout.strip()
    change(repo, "first")
    accepted = change(repo, "second")
    (repo / "README.md").write_text("发布记录\n")
    commit(repo)
    tip = git(repo, "rev-parse", "HEAD").stdout.strip()
    catchup, _, consolidation = paths(repo, "release/1.3.0")
    write_json(catchup, {"base": floor, "completed_head": accepted, "summary": "已验收"})
    write_json(consolidation, {"head": tip, "start_head": accepted})
    plan = check(repo)
    plan.update(start_commit=floor, segments=[{"tip": accepted, "message": "test: 合并实现"}, {"tip": tip, "message": "docs: 发布记录"}])
    first = execute(repo.resolve(), plan, False, [])
    state = json.loads(consolidation.read_text())
    assert state["start_head"] == first["commits"][0]
    plan = check(repo)
    assert plan["floor"] == floor
    plan.update(start_commit=floor, segments=[{"tip": plan["old_tip"], "message": "test: 再次整理"}])
    final = execute(repo.resolve(), plan, False, [])
    state = json.loads(consolidation.read_text())
    assert state["head"] == final["head"]
    assert covered_by_consolidation(repo, final["head"], state)
