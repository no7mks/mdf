"""PR 合入只由本轮抓取的目标历史证明。"""
import os
import re

from mdf_core.foundation.errors import MDFError
from mdf_core.foundation.waiting import run_probe
from mdf_core.workspace.gitutil import sibling_worktree, worktree_map
from mdf_core.workspace.merge_policy import git, local_head, sha


def graph(repo, *args, check=True):
    result = run_probe(["git", "--no-replace-objects", "-c", "core.commitGraph=false", *args], cwd=repo,
                       env={**os.environ, "GIT_GRAFT_FILE": os.devnull, "GIT_NO_LAZY_FETCH": "1"},
                       capture_output=True, text=True, errors="replace", check=False)
    if check and result.returncode:
        raise MDFError("无法遍历真实历史，请补齐对象后重试", code="incomplete_history", details=result.stderr)
    return result


def commit(repo, oid):
    return (isinstance(oid, str) and re.fullmatch("[a-f0-9]{40}", oid)
            and graph(repo, "cat-file", "-t", oid, check=False).stdout.strip() == "commit")


def refresh(repo, target):
    ref = f"refs/remotes/origin/{target}"
    result = git(repo, "fetch", "--porcelain", "--verbose", "--no-tags", "--no-prune", "--no-write-fetch-head",
                 "--no-recurse-submodules", "--refmap=", "origin", f"+refs/heads/{target}:{ref}")
    tips = [line.split()[-2] for line in result.stdout.splitlines() if line.split() and line.split()[-1] == ref]
    if len(tips) != 1 or tips[0] != sha(repo, ref) or not commit(repo, tips[0]):
        raise MDFError("无法固定本轮远端 target", code="pull_state_changed")
    return tips[0]


def obtain(repo, pull, github):
    head = pull["head"]
    prefix = "pull" if github else "merge-requests"
    for ref in (f"refs/heads/{pull['source']}", f"refs/{prefix}/{pull['id']}/head"):
        if commit(repo, head):
            break
        git(repo, "fetch", "--refmap=", "--no-prune", "--no-tags", "--no-write-fetch-head", "--no-recurse-submodules",
            "origin", ref, check=False)


def path(repo, older, newer):
    result = graph(repo, "merge-base", "--is-ancestor", older, newer, check=False)
    if result.returncode not in (0, 1):
        raise MDFError("历史不完整，请补齐对象后重试", code="incomplete_history", details=result.stderr)
    return result.returncode == 0


def contains(repo, head, tip):
    present = commit(repo, head)
    if present and path(repo, head, tip):
        return True
    # rev-list 遍历所有父边。只查表观根的真实 parent，区分浅边界和真正的根。
    rows = graph(repo, "rev-list", "--parents", "--missing=print", tip).stdout.splitlines()
    if not rows or any(row.startswith("?") for row in rows):
        raise MDFError("目标缺少历史对象，补齐后重试", code="incomplete_history")
    for root in (row for row in rows if " " not in row):
        headers = graph(repo, "cat-file", "commit", root).stdout.partition("\n\n")[0]
        if "\nparent " in headers and not (present and root != head and path(repo, root, head)):
            raise MDFError("目标的浅边界无法排除 head，请加深历史后重试", code="incomplete_history")
    return False


def merge_metadata(repo, pull, tip):
    merge = pull.get("merge_commit")
    head = pull["head"]
    if pull["state"] == "merged" and merge != head and commit(repo, merge):
        try:
            parents = graph(repo, "show", "-s", "--format=%P", merge).stdout.split()
            if len(parents) >= 2 and path(repo, head, merge) and path(repo, merge, tip):
                return merge
        except MDFError:
            pass
    return None


def require_merge(repo, state, *, release=False):
    merge = state["merge_commit"]
    parents = graph(repo, "show", "-s", "--format=%P", merge).stdout.split() if merge else []
    if (len(parents) != 2 or parents[1] != state["head"]
            or merge not in graph(repo, "rev-list", "--first-parent", state["target_tip"]).stdout.split()):
        raise MDFError("后续操作需要第一父链上的原 PR 双亲 merge", code="invalid_pull_merge")
    if release:
        if not path(repo, parents[0], parents[1]):
            raise MDFError("发布前目标未合回 source", code="target_not_integrated")
        if graph(repo, "diff", "--quiet", parents[1], merge, check=False).returncode:
            raise MDFError("发布合并树与原 source 不同", code="invalid_pull_merge")
    return merge


def anchor(repo, source, head):
    from mdf_core.lifecycle.pull_finish import retained_owner
    local = local_head(repo, source)
    if local:
        if local == head or (commit(repo, head) and path(repo, head, local)):
            return "local"
        raise MDFError("本地 source 与平台 head 分叉或倒退", code="pull_state_changed")
    return "local" if retained_owner(repo, source, head) else "platform"


def missing_anchor(repo, source):
    from mdf_core.lifecycle.pull_finish import remote_source_head
    details = {"delivery_succeeded": None, "completed": False}
    try:
        remote = remote_source_head(repo, source)
        local = local_head(repo, source)
        if not (remote or local or worktree_map(repo).get(source) or sibling_worktree(repo, source).exists()):
            details.update(nothing_to_clean=True, remote_exists=False, local_exists=False)
    except MDFError:
        pass
    raise MDFError("缺少本地 source 锚点，未执行清理", code="missing_source_anchor", details=details)


def inspect_pull(repo, pull, source, target, *, expected=None, explicit=False, watch=False, recovery=False):
    from mdf_core.lifecycle.pull_finish import confirm_pull, require_feature_identity
    from mdf_core.workspace.gitutil import branch_details
    from mdf_core.workspace.workflow_policy import permanent_trunks
    from mdf_core.lifecycle.roster import parse_role_branch
    head = pull["head"]
    confirm_pull(pull, source, target, expected or head)
    from mdf_core.workspace.gitutil import valid_branch_name
    if not valid_branch_name(source) or not valid_branch_name(target) or not re.fullmatch("[a-f0-9]{40}", head) or source == target or parse_role_branch(source):
        raise MDFError("无效的 PR head 或 source", code="pull_state_changed")
    tip = refresh(repo, target)
    if source in {"master", "main", "develop", "planning", *permanent_trunks(repo), *permanent_trunks(repo, tip)}:
        raise MDFError("常驻分支不能作为 PR source", code="stage_branch")
    obtain(repo, pull, "squash_commit" not in pull)
    proof = "explicit" if explicit else anchor(repo, source, head)
    reached = contains(repo, head, tip)
    if reached and proof == "platform" and not recovery:
        missing_anchor(repo, source)
    from mdf_core.workspace.workflow_switch import SWITCH_BRANCH, valid_switch_source
    from mdf_core.workspace.contract_switch import CONTRACT_BRANCH, valid_contract_source
    special = source in {SWITCH_BRANCH, CONTRACT_BRANCH}
    sync = None
    if source.startswith("codex/") and not special:
        sync = re.fullmatch(r"codex/sync/" + re.escape(target) + r"-([a-f0-9]{40})-([a-f0-9]{40})", source)
        if not sync:
            raise MDFError("内部 source 不符", code="stage_branch")
    if source.startswith(("qa/", "dev/", "support/", "pm/rework/")):
        raise MDFError("内部工作分支不能独立续办", code="stage_branch")
    # 完整图已经排除 H。仅终态否定可免读缺失的对象，不能据此认领或更新交付。
    if reached or pull["state"] == "open" or commit(repo, head):
        if special:
            check = valid_switch_source if source == SWITCH_BRANCH else valid_contract_source
            parents = graph(repo, "show", "-s", "--format=%P", head).stdout.split()
            if len(parents) != 1 or not check(repo, parents[0], head, target):
                raise MDFError("专用切换 PR 与目标不匹配", code="pull_state_changed")
        elif sync and not path(repo, sync[1], head):
            raise MDFError("内部 source 不符", code="stage_branch")
        if source.startswith("fast/") and not commit(repo, head):
            raise MDFError("无法核实 fast 的交付身份", code="invalid_delivery")
        kind = branch_details(source, repo=repo, ref=head, policy_ref=tip)["kind"]
        if kind == "feature":
            require_feature_identity(repo, source, head)
    if not reached and pull["state"] == "merged" and not watch:
        raise MDFError("远端 target 不含本次 PR head", code="head_not_in_target", details={"head": head, "target_tip": tip})
    return dict(source=source, target=target, head=head, head_source=proof, target_tip=tip, pull_id=pull["id"],
                platform_state=pull["state"], status="merged" if reached else "unmerged", delivery_succeeded=reached,
                merge_commit=merge_metadata(repo, pull, tip) if reached else None)
