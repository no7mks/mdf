"""复核固定历史来源与已提交的补账产物，不把完成标记当成验收。"""
from mdf_core.foundation.errors import MDFError
from mdf_core.inspection.validate_reconcile import historical_head
from mdf_core.workspace.changelog_sync import section
from mdf_core.workspace.merge_policy import git, sha


def merge_trunk_fixes(previous, incoming, version):
    merged = {}
    for rows in (previous, incoming):
        if rows is not None and not isinstance(rows, list):
            raise MDFError("trunk_fixes 必须为列表", code="invalid_closeout_spec")
        seen = set()
        for row in rows or []:
            if not isinstance(row, dict) or not isinstance(row.get("bug_id"), str) or row["bug_id"] in seen:
                raise MDFError("trunk_fixes 的 Bug ID 无效或重复", code="invalid_closeout_spec")
            identifier = row["bug_id"]
            seen.add(identifier)
            value = {**row, "released_in": row.get("released_in", version)}
            if identifier in merged and merged[identifier] != value:
                raise MDFError("新旧 trunk_fixes 对同一 Bug 的处置冲突", code="invalid_closeout_spec", details={"id": identifier})
            merged[identifier] = value
    return list(merged.values())


def checked_trunk_fixes(repo, meta, raw):
    from mdf_core.lifecycle.support_line import normalize_trunk_fixes, verify_trunk_first, trunk_bug
    if meta.get("closed") or meta.get("deferred"):
        raise MDFError("维护线仅记录 fixed/trunk_fixes，不处置 trunk Bug 状态", code="invalid_closure")
    if raw is not None and not isinstance(raw, list):
        raise MDFError("trunk_fixes 必须为列表", code="invalid_closeout_spec")
    for item in raw or []:
        if isinstance(item, dict) and item.get("released_in", meta["version"]) != meta["version"]:
            raise MDFError("trunk_fixes 的 released_in 与版本不符", code="invalid_closeout_spec")
    normalized = normalize_trunk_fixes([
        {k: v for k, v in item.items() if k != "released_in"} if isinstance(item, dict) else item for item in raw or []
    ], meta.get("fixed", []))
    for item in normalized:
        trunk_bug(repo, item["bug_id"])
    return verify_trunk_first(repo, normalized, meta["version"], historical=meta.get("record_mode") == "post_hoc")


def require_history_source(repo, release):
    historical_head(repo, release)
    for tag_key, oid_key in (("release_tag", "release_tag_oid"), ("previous_tag", "previous_tag_oid")):
        tag = release.get(tag_key)
        if tag:
            actual = git(repo, "rev-parse", "--verify", f"refs/tags/{tag}", check=False)
            if actual.returncode or actual.stdout.strip() != release.get(oid_key):
                raise MDFError("历史 tag 对象已改变，先重新核对发布来源", code="reconcile_state_changed")
    if release.get("previous_tag") and sha(repo, f"refs/tags/{release['previous_tag']}") != release["base"]:
        raise MDFError("历史发布区间的基线已改变", code="reconcile_state_changed")


def require_record(repo, plan, version):
    tree = git(repo, "rev-parse", "--verify", f"HEAD:changes/{version}", check=False)
    try:
        excerpt = section((repo / "CHANGELOG.md").read_text(), version)
    except (OSError, MDFError) as exc:
        raise MDFError("已记录的 CHANGELOG 章节缺失", code="reconcile_state_changed") from exc
    if (tree.returncode or tree.stdout.strip() != plan.get("record_trees", {}).get(version)
            or excerpt != plan.get("record_sections", {}).get(version)):
        raise MDFError("已补账材料被修改；保留现场核对", code="reconcile_state_changed")
    if plan["record_mode"] == "post_hoc":
        release = next(r for r in plan["releases"] if r["version"] == version)
        require_history_source(repo, release)
