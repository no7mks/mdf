"""将固定发布区间的落地提交与 child Change、显式说明逐项对账。"""
import re

from mdf_core.foundation.constants import CHANGELOG_CATEGORIES
from mdf_core.foundation.errors import MDFError, emit
from mdf_core.lifecycle.delivery_state import read_json
from mdf_core.workspace.gitutil import repo_path
from mdf_core.workspace.merge_policy import ancestor, git, sha

BREAKING = re.compile(r"^(?:[a-z]+(?:\([^\n()]+\))?!: |BREAKING[ -]CHANGE:)", re.MULTILINE)


def require_coverage(expected, included, excluded):
    owned, omitted = set(included), set(excluded)
    if (len(owned) != len(included) or len(omitted) != len(excluded)
            or owned & omitted or owned | omitted != set(expected)):
        raise MDFError("区间内每个 commit 必须恰好归属一项", code="invalid_reconciliation",
                       details={"missing": sorted(set(expected) - owned - omitted), "overlap": sorted(owned & omitted)})


def entries(repo, base, head):
    base, head = sha(repo, base), sha(repo, head)
    if not ancestor(repo, base, head):
        raise MDFError("发布区间 head 必须包含 base", code="invalid_reconciliation")
    prefix = "changes/unreleased/"
    candidates = set(git(repo, "ls-tree", "-rz", "--name-only", head, "--", prefix).stdout.split("\0"))
    children = {p for p in candidates if re.fullmatch(r"changes/unreleased/[^/]+/CHANGE\.md", p)}
    landed, assigned = [], []
    for row in git(repo, "rev-list", "--first-parent", "--reverse", "--parents", f"{base}..{head}").stdout.splitlines():
        commit, *parents = row.split()
        # 只将确实从侧支合入、且本版仍保留材料的 Change 归给 child。revert 单独对账。
        child = []
        if len(parents) == 2:
            added = git(repo, "diff", "--no-renames", "--name-only", "--diff-filter=A", "-z",
                        parents[0], commit, "--", prefix).stdout.split("\0")
            child = sorted(p.split("/")[2] for p in children.intersection(added)
                           if not git(repo, "diff", "--quiet", parents[1], commit, "--", p, check=False).returncode)
        members = git(repo, "rev-list", commit, "--not", base, *parents[:1]).stdout.split()
        assigned.extend(members)
        body = git(repo, "show", "-s", "--format=%B", commit).stdout
        side = (git(repo, "log", "--format=%B", parents[1], "--not", parents[0]).stdout if len(parents) == 2 else "")
        landed.append({"sha": commit, "subject": body.splitlines()[0] if body.strip() else "",
                       "members": members, "children": child, "breaking": bool(BREAKING.search(body) or BREAKING.search(side))})
    require_coverage(git(repo, "rev-list", f"{base}..{head}").stdout.split(), assigned, [])
    return {"base": base, "head": head, "commits": landed}


def validate_notes(repo, raw, base, head):
    if (not isinstance(raw, dict) or raw.keys() != {"base", "head", "commits"} or raw["base"] != base
            or raw["head"] != head or not isinstance(raw["commits"], list)):
        raise MDFError("commit-notes 必须绑定固定发布区间", code="invalid_reconciliation")
    interval = entries(repo, base, head)
    expected = {row["sha"]: row for row in interval["commits"] if not row["children"]}
    included, excluded = [], []
    for row in raw["commits"]:
        if not isinstance(row, dict) or not isinstance(row.get("sha"), str) or row["sha"] not in expected:
            raise MDFError("说明对应的 commit 不在未覆盖集合内", code="invalid_reconciliation")
        commit = row["sha"]
        if row.get("disposition") == "included":
            if (set(row) != {"sha", "disposition", "category", "note", "breaking"}
                    or row["category"] not in CHANGELOG_CATEGORIES or type(row["breaking"]) is not bool
                    or not isinstance(row["note"], str) or not row["note"].strip() or len(row["note"].splitlines()) != 1
                    or ((expected[commit]["breaking"] or row["category"] == "Removed") and not row["breaking"])):
                raise MDFError("included 须给出单行发布说明、有效 category 并声明 breaking", code="invalid_reconciliation")
            included.append(commit)
        elif (row.get("disposition") == "excluded" and set(row) == {"sha", "disposition", "reason"}
              and isinstance(row["reason"], str) and row["reason"].strip() and not expected[commit]["breaking"]):
            excluded.append(commit)
        else:
            raise MDFError("excluded 需要明确理由；breaking commit 须纳入发布说明", code="invalid_reconciliation")
    require_coverage(expected, included, excluded)
    return raw


def closeout_notes(repo, raw, previous, version):
    if raw is None:
        rev = "HEAD"
        if previous:
            tag = f"refs/tags/v{previous}"
            if git(repo, "rev-parse", "--verify", "--quiet", tag, check=False).returncode:
                return None
            rev = f"{tag}..HEAD"
        fast = git(repo, "log", "-1", "--format=%H", "--grep=^MDF-Fast-Scope: ", rev).stdout.strip()
        if fast:
            raise MDFError("区间有快车道提交，请运行 release-commits 并提供 --commit-notes-json", code="reconciliation_required")
        return None
    ledger = repo / "changes/unreleased" / version / "delivery.json"
    if not isinstance(raw, dict) or not isinstance(raw.get("base"), str):
        raise MDFError("commit-notes 缺少 base", code="invalid_reconciliation")
    base = sha(repo, f"refs/tags/v{previous}" if previous else raw["base"])
    head = raw.get("head")
    if not isinstance(head, str) or not re.fullmatch(r"[0-9a-f]{40}", head) or not ancestor(repo, head, "HEAD"):
        raise MDFError("发布区间 head 须为当前候选历史的完整 SHA", code="invalid_reconciliation")
    if ledger.is_file() and not ancestor(repo, read_json(ledger)["start_commit"], head):
        raise MDFError("区间未覆盖 release 的固定切点", code="invalid_reconciliation")
    from mdf_core.workspace.merge_policy import commit_paths
    for commit in git(repo, "rev-list", f"{head}..HEAD").stdout.split():
        if any(not p.startswith(f"changes/unreleased/{version}/") for p in commit_paths(repo, commit)):
            raise MDFError("候选在对账后有新增改动，请重新冻结区间", code="invalid_reconciliation")
    return validate_notes(repo, raw, base, head)


def archive(directory, data):
    from mdf_core.lifecycle.delivery_state import write_json
    write_json(directory / "commit-notes.json", data)
    path = directory / "release-reconciliation.md"
    original = path.read_text(encoding="utf-8").rstrip() if path.is_file() else "# 发布区间对账"
    path.write_text(render_reconciliation(original, data), encoding="utf-8")


def render_reconciliation(original, data):
    lines = [original.rstrip(), "", "## Commit 说明", "", f"- 基线 `{data['base']}`", f"- 候选 `{data['head']}`", ""]
    for row in data["commits"]:
        text = row["reason"] if row["disposition"] == "excluded" else row["category"] + " · " + row["note"]
        lines.append(f"- `{row['sha']}` {row['disposition']} · {text}")
    return "\n".join(lines) + "\n"


def command(args):
    repo = repo_path(args.repo)
    emit({"ok": True, "operation": "release-commits", "result": entries(repo, args.base, args.head)})
