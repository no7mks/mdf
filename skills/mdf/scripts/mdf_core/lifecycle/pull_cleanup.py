"""写入前核对 PR 的本地归属、交付材料及剩余操作。"""
import json
import re

from mdf_core.foundation.errors import MDFError
from mdf_core.lifecycle.delivery_state import read_json
from mdf_core.lifecycle.pull_history import missing_anchor, path, commit
from mdf_core.workspace.gitutil import ensure_clean, sibling_worktree, worktree_map
from mdf_core.workspace.merge_policy import git, local_head, sha


def receipts(repo, source, head):
    from mdf_core.lifecycle.consolidation import record_path
    from mdf_core.lifecycle.target_integration import state_path
    from mdf_core.lifecycle.catchup import pending_attempt
    if pending_attempt(repo, source):
        raise MDFError("catch-up 尚未完成", code="pull_state_changed")
    from mdf_core.workspace.workflow_policy import is_github_flow
    frozen = source.startswith(("release/", "hotfix/")) and is_github_flow(repo)
    consolidated = record_path(repo, source)
    old = None
    if consolidated.exists():
        receipt = read_json(consolidated)
        old = receipt.get("head")
        if (receipt.get("pending") or not isinstance(old, str) or not re.fullmatch("[0-9a-f]{40}", old)
                or not path(repo, old, head) or sha(repo, old) != old
                or (not frozen and git(repo, "diff", "--quiet", old, head, check=False).returncode)):
            raise MDFError("consolidate 回执未完成或与 source 不一致", code="pull_state_changed")
    integration = state_path(repo, source)
    if integration.exists():
        receipt = read_json(integration)
        # consolidate 仅写 base。开始合流后先记录 target，完成时才写 accepted_head。
        started = {"target", "target_head", "merge_input", "review_snapshot", "review_bound"} & receipt.keys()
        if receipt.get("pending") or receipt.get("conflicts") or (started and "accepted_head" not in receipt) or receipt.get("accepted_head", head) != head:
            raise MDFError("增量验收回执与 source 不一致", code="pull_state_changed")

    return old is not None and (old == head or (integration.exists() and receipt.get("accepted_head") == head))


def materials(repo, state):
    from mdf_core.inspection.fast_lane import ordinary_source, eligible_source, classify
    from mdf_core.lifecycle.adhoc import require_identity, require_objectives
    from mdf_core.lifecycle.roster import require_roster
    from mdf_core.inspection.validate_change_schema import validate_change_file
    from mdf_core.reconciliation.context import metadata
    from mdf_core.reviewing.context import blob
    from mdf_core.workspace.gitutil import branch_details
    head, source, tip = state["head"], state["source"], state["target_tip"]
    if ordinary_source(source) and eligible_source(repo, source, head, tip):
        from mdf_core.lifecycle.fast_lane_flow import receipt_slug
        from mdf_core.workspace.squash import common_dir
        from mdf_core.reviewing.light_context import light_context, validate_light
        receipt = common_dir(repo) / "mdf/fast-lane" / (receipt_slug(source) + "-review.json")
        if not receipt.is_file():
            raise MDFError("缺少快车道审查证据", code="fast_lane_required")
        report = read_json(receipt)
        policy = report.pop("policy_ref", None)
        if not commit(repo, policy) or not path(repo, policy, head):
            raise MDFError("缺少快车道范围基线", code="fast_lane_standard")
        result = classify(repo, policy, head, source=source)
        if result["tier"] != "code" or report.get("decision") != "pass":
            raise MDFError("快车道范围或审查不通过", code="fast_lane_standard")
        if not commit(repo, report.get("head")):
            raise MDFError("快车道审查来源无效", code="invalid_review_report")
        validate_light(dict(light_context(repo, result), head=report["head"]), report)
        return
    slug = branch_details(source, repo=repo, ref=head, policy_ref=tip)["slug"]
    files = {}
    roots = set()
    for entry in git(repo, "ls-tree", "-rz", head, "--", "changes/unreleased").stdout.split("\0"):
        if not entry:
            continue
        mode, _, name = entry.partition("\t")
        parts = name.split("/")
        if len(parts) != 4 or parts[-1] not in ("delivery.json", "objectives.md", "CHANGE.md"):
            continue
        if not mode.startswith("100"):
            raise MDFError("交付材料必须是普通文件", code="invalid_delivery")
        root, key = parts[-2:]
        raw = blob(repo, head, name)
        if key == "delivery.json":
            try:
                raw = json.loads(raw)
            except ValueError as exc:
                raise MDFError("交付记录损坏", code="invalid_delivery") from exc
            if not isinstance(raw, dict):
                raise MDFError("交付记录无效", code="invalid_delivery")
            if raw.get("branch") == source:
                roots.add(root)
        if key == "CHANGE.md":
            raw = metadata(raw)
            if raw[0].get("source_branch") == source:
                roots.add(root)
        files[root, key] = raw
    if len(roots) != 1:
        raise MDFError("缺少唯一对应的交付材料", code="collision" if roots else "missing_change")
    root, = roots
    change = files.get((root, "CHANGE.md"))
    if not change:
        raise MDFError("缺少 Change", code="missing_change")
    meta, body = change
    if meta.get("source_branch") != source or meta.get("change_kind") not in ("adhoc", "fix") or meta.get("proposals") != []:
        raise MDFError("Change 交付身份无效", code="invalid_change")
    record = files.get((root, "delivery.json"))
    objectives = files.get((root, "objectives.md"))
    if record is not None:
        if (record.get("branch") != source or record.get("slug") != root or not objectives
                or not commit(repo, record.get("start_commit")) or not path(repo, record["start_commit"], head)
                or record.get("needs_design") is not False):
            raise MDFError("交付记录不一致", code="invalid_delivery")
        require_roster(record.get("roster"))
        require_identity(record)
        require_objectives(objectives, finishing=True, pr_mode=True)
        return
    if objectives is not None or (slug, "objectives.md") in files:
        raise MDFError("缺少匹配的账本", code="invalid_delivery")
    findings = []
    validate_change_file(repo, repo / "changes/unreleased" / root / "CHANGE.md", findings, expected_slug=root, frozen=change)
    fixed = meta.get("evidence", {}).get("range") if not findings else None
    if (not fixed or not all(commit(repo, oid) for oid in fixed.values())
            or not path(repo, fixed["base"], fixed["source_head"]) or not path(repo, fixed["source_head"], head)):
        raise MDFError("Change 或固定范围不完整", code="invalid_change", details=[f.as_dict() for f in findings])


def check_site(repo, state, kind):
    from mdf_core.lifecycle.pull_finish import remote_source_head, retained_owner
    source, head = state["source"], state["head"]
    local = local_head(repo, source)
    work = sibling_worktree(repo, source)
    occupant = worktree_map(repo).get(source)
    detached = retained_owner(repo, source, head)
    state["retained_worktree"] = str(occupant or detached) if occupant or detached else None
    state["local_exists"] = local is not None
    remote = remote_source_head(repo, source)
    state["remote_exists"] = remote is not None
    from mdf_core.workspace.gitutil import resolve_git_dirs, git_common_dir
    # 两端已清理后，原路径上的另一个独立 clone 既不是 retained owner，也不授予写权限。
    other = resolve_git_dirs(work) if not local and not remote and not occupant and not detached else None
    foreign = other and other[1] != git_common_dir(repo)
    if (local not in (None, head) or remote not in (None, head) or (work.exists() and work != occupant and not detached and not foreign)
            or (occupant and sha(occupant, "HEAD") != head)):
        raise MDFError("源分支或工作区变化，保留现场", code="pull_state_changed")
    for root in {repo, occupant, detached} - {None}:
        ensure_clean(root)
    accepted = receipts(repo, source, head)
    if local is None and not detached:
        if (remote or occupant or kind not in {"pm", "release", "hotfix", "feature", "bugfix"}
                or (kind != "pm" and not accepted)):
            missing_anchor(repo, source)
        return True
    return False
