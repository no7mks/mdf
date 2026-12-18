"""GitHub Integration Gate 对合并候选的持久证明。"""
from datetime import datetime
import re

from mdf_core.foundation.errors import MDFError


BOT = "integration-gate[bot]"
WORKFLOW = ".github/workflows/integration-gate-checks.yml"
CONTEXT = "integration-gate/verified-merge"
COMMENT_QUERY = """
query($id: ID!) {
  node(id: $id) {
    ... on IssueComment { id databaseId url lastEditedAt editor { login } body }
  }
}
"""


def bot(user):
    return bool(user and user.get("login") == BOT and user.get("type") == "Bot")


def positive(value):
    return type(value) is int and value > 0


def timestamp(value):
    if not isinstance(value, str) or not re.fullmatch(r"\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.\d+)?Z", value):
        raise MDFError("GitHub 时间戳无效", code="forge_invalid_response")
    return datetime.fromisoformat(value)


def latest_statuses(rows):
    latest = {}
    for row in rows:
        if not positive(row["id"]) or not row["context"]:
            raise MDFError("commit status 身份无效", code="forge_invalid_response")
        # IG 大小写变体不得遮蔽最新记录。第三方 context 按原名独立核验。
        context = row["context"]
        key = CONTEXT if context.casefold() == CONTEXT else context
        order = timestamp(row["created_at"]), row["id"]
        if key not in latest or order > latest[key][0]:
            latest[key] = order, row
    return {key: row for key, (_, row) in latest.items()}


def check_integrity(forge, comment):
    try:
        node_id = comment["node_id"]
        if not isinstance(node_id, str) or not node_id:
            raise ValueError
        result = forge.api("graphql", "POST", {"query": COMMENT_QUERY, "variables": {"id": node_id}})
        node = result["data"]["node"]
        if (result.get("errors") or node["id"] != node_id or not positive(node["databaseId"])
                or node["databaseId"] != comment["id"] or node["url"] != comment["html_url"]
                or node["body"] != comment["body"]):
            raise ValueError
        edited = node["lastEditedAt"] is not None or node["editor"] is not None
    except (MDFError, ValueError, KeyError, TypeError, AttributeError) as exc:
        raise MDFError("无法确认 IG 评论完整性", code="comment_integrity_unverified") from exc
    if edited:
        raise MDFError("IG 评论有编辑记录", code="comment_edited")


def result_comment(forge, number, statuses):
    status = statuses.get(CONTEXT)
    if status is None:
        raise MDFError("缺少 verified-merge status；刚合并可用 pr-watch 复查", code="verified_merge_status_missing")
    if status["context"] != CONTEXT or not bot(status.get("creator")):
        raise MDFError("verified-merge 签发者不可信", code="untrusted_status_creator")
    if status["state"] == "pending":
        raise MDFError("等待 verified-merge", code="ci_pending")
    if status["state"] != "success":
        raise MDFError("verified-merge 未通过", code="ci_failed")
    host, project = forge.identity["host"], forge.identity["project"]
    prefix = rf"https://(?i:{re.escape(host + '/' + project)})/pull/{number}#issuecomment-"
    match = re.fullmatch(prefix + r"([1-9][0-9]*)", status.get("target_url") or "")
    if not match:
        raise MDFError("verified-merge 未指向本 PR 结果评论", code="invalid_comment_url")
    comment = forge.api(f"repos/{project}/issues/comments/{match[1]}")
    api = "https://api.github.com" if host.casefold() == "github.com" else f"https://{host}/api/v3"
    issue = f"{api}/repos/{project}/issues/{number}"
    if (not positive(comment["id"]) or str(comment["id"]) != match[1]
            or not re.fullmatch(prefix + match[1], comment["html_url"])
            or comment["issue_url"].casefold() != issue.casefold()
            or not bot(comment.get("user")) or (comment.get("performed_via_github_app") or {}).get("slug") != "integration-gate"):
        raise MDFError("IG 评论身份或归属不符", code="untrusted_comment")
    if (timestamp(comment["created_at"]) != timestamp(comment["updated_at"])
            or timestamp(comment["created_at"]) > timestamp(status["created_at"])):
        raise MDFError("IG 评论时间不符或已编辑", code="comment_edited")
    check_integrity(forge, comment)
    return comment


def parse_result(body, project, repo_id, audit):
    lines = body.splitlines()
    if "ig-candidate-tree:" not in body:
        raise MDFError("IG 评论缺少候选 tree", code="candidate_tree_missing")
    tree = re.fullmatch(r"<!-- ig-candidate-tree:v1:([0-9a-f]{40}) -->", lines[1]) if len(lines) > 1 else None
    if (not tree or body.count("ig-candidate-tree:") != 1 or body.count("ig-result:") != 1
            or not re.fullmatch(r"<!-- ig-result:v1:[0-9a-f]{64} -->", lines[0])):
        raise MDFError("IG 评论标记重复、错位或无效", code="invalid_candidate_header")
    if tree[1] != audit["tree_m"]:
        raise MDFError("合并结果与已验证候选 tree 不同", code="candidate_tree_mismatch")
    header = [line for line in lines[2:] if line]
    run = re.fullmatch(r"\*\*Run:\*\* `([1-9][0-9]*)` · \*\*Attempt:\*\* `([1-9][0-9]*)`", header[3]) if len(header) > 3 else None
    if not run or header[:8] != [
        "## Integration Gate command results", "**Conclusion:** `success`",
        f"**Repository:** `{project}` (ID {repo_id})", header[3], f"**PR:** #{audit['pull_id']}",
        f"**H:** `{audit['S']}` · **B:** `{audit['T']}`",
        "| Required job | Status | Reason | Native log |", "| --- | --- | --- | --- |",
    ]:
        raise MDFError("IG 结果未唯一绑定本仓、PR 与双亲", code="candidate_identity_mismatch")
    commands = set()
    for line in header[8:]:
        row = re.fullmatch(r"\| `([a-z][a-z0-9_-]{0,63})` \| `success` \| .+ \| .+ \|", line)
        if not row or row[1] in commands:
            raise MDFError("IG 必需 job 列表无效", code="invalid_command_jobs")
        commands.add(row[1])
    if not commands:
        raise MDFError("IG 必需 job 列表缺失", code="invalid_command_jobs")
    return int(run[1]), int(run[2]), commands


def dispatch(run, head, target):
    return (run["head_sha"] == head and run.get("event") == "workflow_dispatch"
            and (run.get("actor") or {}).get("login") == BOT
            and (run.get("path") or "").partition("@")[0] == WORKFLOW and run.get("head_branch") == target)


def candidate(forge, raw, audit, status_rows):
    repo = raw["head"]["repo"]
    project, repo_id = repo["full_name"], repo["id"]
    if (not positive(raw["number"]) or not positive(repo_id) or not positive(raw["base"]["repo"]["id"]) or raw["base"]["repo"]["id"] != repo_id
            or raw["base"]["repo"]["full_name"] != project or project.casefold() != forge.identity["project"].casefold()
            or raw.get("merged") is not True or not bot(raw.get("merged_by"))):
        raise MDFError("无法核实同仓 IG 合并身份", code="pull_state_changed")
    timestamp(raw["merged_at"])
    statuses = latest_statuses(status_rows)
    comment = result_comment(forge, audit["pull_id"], statuses)
    run_id, attempt, commands = parse_result(comment["body"], project, repo_id, audit)
    run = forge.api(f"repos/{forge.identity['project']}/actions/runs/{run_id}")
    if (not positive(run["id"]) or run["id"] != run_id or not positive(run["repository"]["id"])
            or run["repository"]["id"] != repo_id or run["repository"]["full_name"] != project
            or not dispatch(run, audit["T"], audit["target"]) or not positive(run["run_attempt"])):
        raise MDFError("IG dispatch 身份不符", code="dispatch_identity_mismatch")
    if run["run_attempt"] < attempt:
        raise MDFError("未取得评论对应的 attempt", code="dispatch_attempt_stale")
    if run["status"] != "completed":
        raise MDFError("等待最新 dispatch", code="ci_pending", details={"id": run_id, "attempt": run["run_attempt"]})
    if run["conclusion"] != "success":
        raise MDFError("最新 dispatch 未通过", code="ci_failed")
    if run["run_attempt"] != attempt:
        raise MDFError("最新 dispatch 缺少对应评论", code="dispatch_attempt_stale")
    return {"run": run, "commands": commands, "statuses": statuses, "comment": comment}
