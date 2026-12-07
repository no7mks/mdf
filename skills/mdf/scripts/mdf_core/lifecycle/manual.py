"""人工 feature 的固定 objectives 清单。"""

from mdf_core.foundation.errors import MDFError
from mdf_core.lifecycle.stage_route import parse_items

STEPS = ("start", "人工工作", "lint", "code-review", "verify smoke", "fact update", "catch-up", "consolidate")


def require_manual_objectives(text, *, starting=False, finishing=False, pr_mode=False, coverage=False):
    index = STEPS.index("fact update")
    steps = STEPS[:index] + ("coverage",) + STEPS[index:] if coverage else STEPS
    items = parse_items(text)
    if tuple(item["name"] for item in items) != steps:
        raise MDFError("人工 feature 必须按配置对应的固定顺序填写步骤", code="invalid_manual_objectives")
    checked = [item["checked"] for item in items]
    if starting and (not checked[0] or any(checked[1:])):
        raise MDFError("start 仅勾选 start，人工工作必须由用户显式勾选", code="invalid_manual_objectives")
    if finishing and not all(checked):
        raise MDFError("人工 feature 尚有未完成步骤", code="manual_work_pending")


def feature_completion(repo, source, *, allow_candidate=False):
    """验证 feature Change，返回合入时的 PRP 更新与 roster。"""
    from mdf_core.lifecycle.delivery_state import locate, require_finish, git
    from mdf_core.documents.proposals import records
    from mdf_core.foundation.yamlutil import read_frontmatter

    root, data = locate(repo)
    require_finish(repo, root, data)
    from mdf_core.lifecycle.coverage_gate import require, targets
    require(repo, root, source)
    change = root / "CHANGE.md"
    if not change.is_file():
        raise MDFError("finish 前必须补齐 Change", code="missing_change")
    meta, _ = read_frontmatter(change)
    if data.get("manual"):
        from mdf_core.workspace.merge_policy import configured
        require_manual_objectives((root / "objectives.md").read_text(), finishing=True, coverage=bool(targets(repo)),
                                  pr_mode=configured(repo)["mode"] == "pr")
        if meta.get("proposals") != [] or meta.get("source_branch") != source:
            raise MDFError("人工 feature 的 Change 不引用 PRP", code="invalid_change")
        return None, data["roster"]
    if meta.get("proposals") != [data["proposal"]] or meta.get("source_branch") != source:
        raise MDFError("Change 必须对应本 feature 的唯一 PRP", code="invalid_change")
    path, proposal, _ = records(repo)[data["proposal"]]
    if proposal["status"] != "implemented":
        raise MDFError("先由 consolidate 更新 PRP 为 implemented", code="consolidation_required")
    return None, data["roster"]
