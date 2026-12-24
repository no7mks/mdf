"""用平台 PR/MR 与 Git refs 执行提交、合并核验与清理。"""
from contextlib import contextmanager
from contextvars import ContextVar
import json
import re

from mdf_core.foundation.waiting import file_lock
from mdf_core.foundation.errors import MDFError, emit
from mdf_core.integrations.forge import Forge, origin, require_same
from mdf_core.lifecycle.pull_history import inspect_pull, refresh, require_merge, contains
from mdf_core.lifecycle.roster import resolve_roster, role_branches
from mdf_core.workspace.gitutil import (
    branch_details, current_branch, ensure_clean, git_in_progress_head, primary_worktree, sibling_worktree, worktree_map,
)
from mdf_core.workspace.merge_policy import git, local_head, sha
from mdf_core.workspace.pm import require_pm_diff, require_pm_merge, rework_branch


def preflight(repo, source):
    """沿用交付材料检查；由外层 intent 完成审查、验证及 fact。"""
    if current_branch(repo) != source:
        raise MDFError("首次提交或更新 PR/MR 必须在源 worktree 执行", code="stage_branch")
    from mdf_core.inspection.validate_records import require_fixed_outcomes
    kind = branch_details(source, repo=repo)["kind"]
    from mdf_core.workspace.workflow_policy import is_github_flow
    if is_github_flow(repo) and kind in {"release", "hotfix"}:
        from mdf_core.lifecycle.release_publish import require_published_source
        from mdf_core.lifecycle.delivery_state import locate
        _, data = locate(repo)
        version = branch_details(source, repo=repo)["version"] or data.get("version")
        require_published_source(repo, version, "HEAD", source=source)
    require_fixed_outcomes(repo, source)
    if kind == "adhoc":
        from mdf_core.lifecycle.adhoc_context import require_source
        require_source(repo, source)
        from mdf_core.lifecycle.adhoc import completion
        roster = completion(repo, source)
    else:
        roster = resolve_roster(repo, source, kind)
    trees = worktree_map(repo)
    for name in role_branches(source, roster):
        if name in trees or not git(repo, "show-ref", "--verify", "--quiet", f"refs/heads/{name}", check=False).returncode:
            raise MDFError("角色分支尚未集成", code="roles_pending")
    if kind == "feature":
        from mdf_core.lifecycle.manual import feature_completion
        feature_completion(repo, source, allow_candidate=True)
    ensure_clean(repo)


def sync_local(repo, branch, *, integrate_develop=False, tip=None):
    """默认同名 ff；close-out 可将远端集成到本地 develop，保留未共享工作。"""
    remote = f"refs/remotes/origin/{branch}"
    target = f"refs/heads/{branch}"
    remote_head = sha(repo, remote)
    if tip and tip != remote_head:
        raise MDFError("同步前远端 target 已变化", code="pull_state_changed")
    occupant = worktree_map(repo).get(branch)
    if occupant:
        ensure_clean(occupant)
    local = git(repo, "rev-parse", "--verify", target, check=False)
    if local.returncode:
        git(repo, "branch", branch, remote_head)
        return
    local_head = local.stdout.strip()
    if local_head == remote_head:
        return
    if integrate_develop and branch == "develop":
        if contains(repo, remote_head, local_head):
            return
        if not contains(repo, local_head, remote_head):
            if occupant is None:
                occupant = sibling_worktree(repo, branch)
                occupant.parent.mkdir(parents=True, exist_ok=True)
                git(repo, "worktree", "add", str(occupant), branch)
            ensure_clean(occupant)
            result = git(occupant, "merge", "--no-ff", "-m",
                         "chore(closeout): 集成远端 develop 并保留本地工作", remote_head, check=False)
            if result.returncode:
                raise MDFError("本地 develop 集成失败，保留现场；解决并验证后续办 close-out",
                               code="merge_conflict" if git_in_progress_head(occupant) else "command_failed",
                               details={"worktree": str(occupant), "base": local_head,
                                        "remote_head": remote_head, "error": result.stderr.strip()})
            return
    if not contains(repo, local_head, remote_head):
        raise MDFError(f"本地 {branch} 与远端分歧，保留现场", code="upstream_diverged")
    if occupant:
        ensure_clean(occupant)
        git(occupant, "merge", "--ff-only", remote_head)
    else:
        git(repo, "update-ref", target, remote_head, local_head)


def remote_source_head(repo, source):
    ref = f"refs/heads/{source}"
    rows = git(repo, "ls-remote", "--refs", "origin", ref).stdout.splitlines()
    if not rows:
        return None
    if len(rows) != 1 or len(rows[0].split()) != 2 or rows[0].split()[1] != ref:
        raise MDFError("远端 source 查询结果不明确，保留现场", code="remote_cleanup_uncertain")
    value = rows[0].split()[0]
    if not re.fullmatch("[0-9a-f]{40}", value):
        raise MDFError("远端 source 结果无效", code="remote_cleanup_uncertain")
    return value


def cleanup_remote(repo, source, head):
    """源提交须与平台已合并的 head 一致，删除时使用精确 lease。"""
    remote = remote_source_head(repo, source)
    if remote is None:
        return False
    if remote != head:
        raise MDFError("远端 source 已变化，保留分支", code="pull_state_changed")
    ref = f"refs/heads/{source}"
    result = git(repo, "push", "--no-follow-tags", f"--force-with-lease={ref}:{head}",
                 "origin", f":{ref}", check=False)
    remaining = remote_source_head(repo, source)
    if remaining not in (None, head):
        raise MDFError("远端 source 在删除期间变化，保留现场", code="pull_state_changed")
    if remaining is not None:
        raise MDFError("远端 source 删除未确认，保留现场", code="remote_cleanup_uncertain",
                       details={"error": result.stderr.strip()})
    return True


def cleanup(repo, state):
    primary = primary_worktree(repo)
    source = state["source"]
    occupant = worktree_map(repo).get(source)
    if occupant is not None:
        ensure_clean(occupant)
        if local_head(repo, source) != state["head"]:
            raise MDFError("源分支已变化，不能清理", code="pull_state_changed")
        git(occupant, "checkout", "--detach", state["head"])
        state["retained_worktree"] = str(occupant)
        state.setdefault("completed_actions", []).append("detached")
    present = git(repo, "show-ref", "--verify", "--quiet", f"refs/heads/{source}", check=False)
    if not present.returncode:
        if local_head(repo, source) != state["head"]:
            raise MDFError("源分支已变化，不能删除", code="pull_state_changed")
        if source in worktree_map(repo):
            raise MDFError("源分支已被其他 worktree 占用，保留现场", code="pull_state_changed")
        deleted = git(primary, "update-ref", "-d", f"refs/heads/{source}", state["head"], check=False)
        if deleted.returncode:
            raise MDFError("源分支删除时已变化或被锁定，保留现场", code="pull_state_changed")
        state.setdefault("completed_actions", []).append("local_deleted")
    remaining = git(repo, "show-ref", "--verify", "--quiet", f"refs/heads/{source}", check=False)
    if remaining.returncode == 0:
        raise MDFError("源分支已被重新创建，保留 ref 和配置", code="pull_state_changed")
    if remaining.returncode != 1:
        raise MDFError("无法核验源分支删除结果，保留现场", code="command_failed")
    section = git(primary, "config", "--local", "--get-regexp", rf"^branch\.{re.escape(source)}\.", check=False)
    if section.returncode == 0:
        git(primary, "config", "--local", "--remove-section", f"branch.{source}")
    elif section.returncode != 1:
        raise MDFError("无法读取已删除分支的配置，保留现场", code="command_failed")


def confirm_pull(pull, source, target, head):
    if pull["source"] != source or pull["target"] != target or pull["head"] != head:
        raise MDFError("PR/MR 的来源、目标或源提交已变化", code="pull_state_changed")


def check_source(repo, state):
    """发布或清理前核对源现场，不先产生 tag 或回合副作用。"""
    occupant = worktree_map(repo).get(state["source"])
    if occupant is not None:
        ensure_clean(occupant)
    current = git(repo, "rev-parse", "--verify", f"refs/heads/{state['source']}", check=False)
    if not current.returncode and current.stdout.strip() != state["head"]:
        raise MDFError("已合并 PR/MR 之外仍有源提交，保留现场", code="pull_state_changed")


_HELD_FINISH_LOCKS = ContextVar("held_finish_locks", default=frozenset())


def holding_finish_lock(repo) -> bool:
    from mdf_core.workspace.gitutil import git_common_dir
    return git_common_dir(repo).resolve() in _HELD_FINISH_LOCKS.get()


@contextmanager
def finish_lock(repo):
    """锁住同一 Git common dir 的 PR 收口；进程退出时由 OS 自动释放。"""
    from mdf_core.workspace.squash import common_dir
    common = common_dir(repo).resolve()
    path = common / "mdf/.finish.lock"
    with file_lock(path, "另一个 PR、sync 或 pm 操作正在使用此仓库，请稍后重试", "finish_busy"):
        token = _HELD_FINISH_LOCKS.set(_HELD_FINISH_LOCKS.get() | {common})
        try:
            yield
        finally:
            _HELD_FINISH_LOCKS.reset(token)


def require_feature_identity(repo, source, ref):
    """从固定 source commit 校验 feature 身份；恢复不依赖本地分支或 worktree。"""
    slug = branch_details(source, repo=repo)["slug"]
    record = git(repo, "show", f"{ref}:changes/unreleased/{slug}/delivery.json", check=False)
    if record.returncode:
        raise MDFError("feature 交付记录缺失", code="invalid_delivery")
    try:
        data = json.loads(record.stdout)
    except ValueError as exc:
        raise MDFError("feature 交付记录无效", code="invalid_delivery") from exc
    if not isinstance(data, dict) or data.get("branch") != source or data.get("slug") != slug:
        raise MDFError("feature 交付身份不匹配", code="invalid_delivery")


def lookup_pull(repo, forge, source, *, number=None):
    from mdf_core.workspace.workflow_policy import target_for
    head = local_head(repo, source)
    if number is not None and (type(number) is not int or number <= 0):
        raise MDFError("--pull 需要正整数 ID", code="invalid_arguments")
    if number is not None:
        pull = forge.get(number)
        if pull["id"] != number or pull["source"] != source:
            raise MDFError("PR 身份不匹配", code="pull_state_changed")
    else:
        details = branch_details(source)
        exact = head if details["kind"] == "hotfix" and details["version"] is None else None
        pull = forge.find(source, None, head=exact)
    if pull is None:
        return None, target_for(repo, source) if head is not None else None
    ref = pull["head"]
    from mdf_core.workspace.workflow_switch import SWITCH_BRANCH
    from mdf_core.workspace.contract_switch import CONTRACT_BRANCH
    if source in {SWITCH_BRANCH, CONTRACT_BRANCH}:
        # 变更请求的目标由 H 处的专用切换契约复核，不能从当前工作区推断。
        target = pull["target"]
    elif source.startswith("codex/sync/"):
        from mdf_core.workspace.workflow_policy import sync_trunks
        target = pull["target"]
        if target not in sync_trunks(repo) or target == "planning":
            raise MDFError("sync 目标不属于当前计划", code="pull_state_changed")
    else:
        target = target_for(repo, source, ref=ref)
    if pull["source"] != source or pull["target"] != target:
        raise MDFError("PR 的 source 或 target 不符", code="pull_state_changed")
    return pull, target


def finish(repo, source, settings, *, phase="close-out", number=None):
    with finish_lock(repo):
        _finish(repo, source, settings, phase=phase, number=number)


def submit(repo, forge, source, target, pull, *, pm, fixed_head, fast_candidate=None):
    from mdf_core.workspace.squash import require_ready
    head = local_head(repo, source)
    if head is None:
        raise MDFError("未合并的源分支不存在", code="missing_branch")
    if pull and fixed_head and head != pull["head"]:
        raise MDFError("PR 已创建后 release_head 变化", code="release_head_changed",
                       details={"release_head": pull["head"], "head": head})
    if pull and not contains(repo, pull["head"], head):
        raise MDFError("源分支历史已改写", code="pull_state_changed")
    remote = f"refs/remotes/origin/{target}"
    if pull is None and contains(repo, head, sha(repo, remote)):
        raise MDFError("没有未合入提交；不创建 PR 或删除分支", code="no_pending_commits")
    if fast_candidate is not None:
        if (head != fast_candidate["head"] or sha(repo, remote) != fast_candidate["policy_ref"]
                or not contains(repo, sha(repo, remote), head)):
            raise MDFError("快车道验收后 source 或 target 已变化", code="pull_state_changed")
    elif pm:
        require_pm_diff(repo, remote, head, source)
    elif pull is None or head != pull["head"]:
        preflight(repo, source)
        head = sha(repo, f"refs/heads/{source}")
    if not pm and fast_candidate is None:
        if current_branch(repo) == source:
            from mdf_core.lifecycle.target_integration import require_integrated
            accepted = require_integrated(repo, source, target)
            head = accepted["head"]
        elif not contains(repo, sha(repo, remote), head):
            raise MDFError("在工作分支合回最新 target 并增量验收", code="integration_required")
    require_ready(repo, source)
    if not pm and fast_candidate is None and (pull is None or head != pull["head"]):
        from mdf_core.lifecycle.consolidation import require_strict_candidate
        require_strict_candidate(repo, source, head)
    if local_head(repo, source) != head:
        raise MDFError("源分支在提交期间变化", code="pull_state_changed")
    remote_head = remote_source_head(repo, source)
    if pull and remote_head is None:
        raise MDFError("未合并 PR/MR 的远端 source 不存在", code="pull_state_changed")
    if remote_head and (not contains(repo, remote_head, head) or (pull and not contains(repo, pull["head"], remote_head))):
        raise MDFError("远端 source 与待提交历史不符", code="pull_state_changed")
    if pull:
        fresh = forge.get(pull["id"])
        require_same(pull, fresh)
        before = sha(repo, remote)
        proof = inspect_pull(repo, fresh, source, target)
        if proof["delivery_succeeded"] or fresh["state"] != "open":
            return fresh
        if before != proof["target_tip"]:
            raise MDFError("推送前目标变化，请重新集成", code="pull_state_changed")
    git(repo, "push", "--no-follow-tags", "origin", f"{head}:refs/heads/{source}")
    if pull is None:
        pull = forge.create(source, target, f"chore(delivery): 合入 {source}",
                            "MDF 交付；合并时请保留双亲 merge commit。")
    else:
        pull = forge.get(pull["id"])
    confirm_pull(pull, source, target, head)
    return pull


def retained_owner(repo, source, head, *, work=None):
    work = work or sibling_worktree(repo, source)
    listing = git(repo, "worktree", "list", "--porcelain", "-z").stdout
    for entry in listing.split("\0\0"):
        fields = entry.split("\0")
        if fields[0] == f"worktree {work}" and f"HEAD {head}" in fields and "detached" in fields and work.is_dir():
            return work
    return None


def _finish(repo, source, settings, *, phase, number, before_cleanup=None, fast_candidate=None):
    from mdf_core.workspace.workflow_policy import is_github_flow, trunk_branch
    from mdf_core.workspace.changelog_sync import sync_version
    from mdf_core.workspace.reconcile_channel import is_reconcile
    from mdf_core.lifecycle.pull_cleanup import check_site, materials
    from mdf_core.lifecycle.release_publish import require_published_source, published_head
    from mdf_core.lifecycle.pull_publish import backmerge
    github, trunk = is_github_flow(repo), trunk_branch(repo)
    dedicated = source.startswith("codex/")
    if source.startswith(("pm/rework/", "dev/", "qa/")) or (dedicated and phase != "pr"):
        raise MDFError("内部通道不能独立收口", code="unsupported_branch")
    identity = origin(repo, settings["provider"])
    forge = Forge(repo, identity)
    pull, target = lookup_pull(repo, forge, source, number=number)
    if not target:
        raise MDFError("缺少对应 PR/MR", code="pr_not_merged" if phase == "close-out" else "missing_branch")
    proof = inspect_pull(repo, pull, source, target, recovery=phase == "close-out") if pull else None
    if proof and not proof["delivery_succeeded"] and pull["state"] == "closed":
        if phase == "close-out":
            raise MDFError("PR/MR 尚未合入", code="pr_not_merged")
        emit({**proof, "ok": True, "operation": "pr", "mode": "pr", "completed": False,
              "status": "closed_without_merge", "pull_request": pull, "remote_deleted": False, "pushed": False})
        return
    details = branch_details(source, repo=repo, ref=pull["head"] if pull else None, policy_ref=proof["target_tip"] if proof else None)
    kind = details["kind"]
    pm = kind == "pm"
    sync_pm = pm and sync_version(source)
    reconcile_pm = pm and is_reconcile(source)
    publishes = kind in {"release", "hotfix"} and (github or target == trunk)

    def pm_site():
        if pm and not sync_pm and not reconcile_pm:
            if repo != primary_worktree(repo) or current_branch(repo) != trunk or source in worktree_map(repo):
                raise MDFError("pm 的 PR 与 close-out 须在主 trunk worktree 执行", code="not_on_trunk")
            if local_head(repo, rework_branch(source)) is not None:
                raise MDFError("先完成 pm finish-rework，再续办原 PR", code="pm_rework_pending")

    if not proof or not proof["delivery_succeeded"]:
        if dedicated:
            raise MDFError("内部通道由原流程准备与提交", code="unsupported_branch")
        if phase == "close-out":
            raise MDFError("PR/MR 尚未合入", code="pr_not_merged")
        if not pull or pull["state"] == "open":
            ensure_clean(repo)
            pm_site()
            if sync_pm:
                ensure_clean(worktree_map(repo).get(source) or repo)
            if not pull:
                refresh(repo, target)
            if kind == "fast" and fast_candidate is None:
                raise MDFError("请先完成 fast-lane finish", code="fast_lane_required")
            pull = submit(repo, forge, source, target, pull, pm=pm, fixed_head=False, fast_candidate=fast_candidate)
            proof = inspect_pull(repo, pull, source, target)
        if not proof["delivery_succeeded"]:
            status = "waiting_for_merge" if pull["state"] == "open" else "closed_without_merge"
            emit({"ok": True, "operation": "pr", "mode": "pr", "source": source, "completed": False,
                  "status": status, "pull_request": pull, "merge_commit": None, "remote_deleted": False, "pushed": True})
            return
    head, tip, merged = proof["head"], proof["target_tip"], proof["merge_commit"]
    if phase == "pr":
        emit({**proof, "ok": True, "operation": "pr", "mode": "pr", "completed": True, "pull_request": pull,
              "preserve_new_work": local_head(repo, source) not in (None, head),
              "next_intent": "publish" if publishes and not github else "close-out"})
        return
    state = {**proof, "completed": False, "completed_actions": [], "retained_worktree": None,
             "remaining_actions": ["sync", "remote_cleanup", "local_cleanup"], "repo_id": pull["repo_id"]}
    if proof["head_source"] == "platform" and kind not in {"pm", "feature", "bugfix", "release", "hotfix"}:
        from mdf_core.lifecycle.pull_history import missing_anchor
        missing_anchor(repo, source)
    actions = state["completed_actions"]
    stage = "preflight"

    def recheck(*, deleted=False):
        nonlocal pull
        fresh = forge.get(pull["id"])
        require_same(pull, fresh)
        auto_closed = deleted and pull["state"] == "open" and fresh["state"] == "closed"
        changed = fresh["state"] != pull["state"] or fresh.get("merge_commit") != pull.get("merge_commit")
        if refresh(repo, target) != tip or (changed and not auto_closed):
            raise MDFError("远端目标或 PR 状态变化，请重新核验", code="pull_state_changed")
        if origin(repo, settings["provider"]) != identity:
            raise MDFError("origin 已改变", code="pull_state_changed")
        if check_site(repo, state, kind):
            raise MDFError("清理期间 source 锚点消失", code="pull_state_changed")
        if auto_closed:
            if state["remote_exists"] or not contains(repo, head, tip):
                raise MDFError("删除后无法确认原交付", code="pull_state_changed")
            pull = fresh
            state["platform_state"] = fresh["state"]

    try:
        pm_site()
        done = check_site(repo, state, kind)
        if sync_pm and before_cleanup is not None and not state["local_exists"] and state["remote_exists"]:
            raise MDFError("补账分支已在本地清理，远端 source 重新出现", code="pull_state_changed")
        if not state["local_exists"] and not state["remote_exists"] and state["retained_worktree"]:
            config = git(repo, "config", "--local", "--get-regexp", rf"^branch\.{re.escape(source)}\.", check=False)
            if config.returncode not in (0, 1):
                raise MDFError("无法核对剩余分支配置", code="command_failed")
            done = config.returncode == 1
        if before_cleanup is not None:
            from mdf_core.reconciliation.finish import check_clean
            check_clean(repo, state)
        if pm:
            stage = "pm_audit"
            require_merge(repo, state)
            require_pm_merge(repo, f"{merged}^1", head, merged, source)
        if kind in {"adhoc", "fast"}:
            stage = "materials"
            materials(repo, state)
        version = details["version"]
        if publishes:
            stage = "publish"
            if version is None:
                from mdf_core.lifecycle.hotfix_version import source_version
                version = source_version(repo, source, ref=head)
            endpoint = require_published_source(repo, version, head, source=source) if github else require_merge(repo, state, release=True)
            if published_head(repo, version) != endpoint:
                raise MDFError("final tag 与发布 commit 不符", code="tag_conflict")
            state["tag"] = f"v{version}"
        back = not github and (publishes or reconcile_pm)
        targets = [target] + (["develop"] if back else [])
        stage = "sync"
        for branch in targets:
            if work := worktree_map(repo).get(branch):
                ensure_clean(work)
        if back:
            stage = "backmerge"
            from mdf_core.lifecycle.publish import find_merge
            dev_tip = refresh(repo, "develop")
            label = source.removeprefix("pm/") if reconcile_pm else version
            branch = "codex/backmerge/" + label
            owner = worktree_map(repo).get(branch)
            if owner and owner != sibling_worktree(repo, branch):
                raise MDFError("回合 worktree 与预期路径不符", code="pull_state_changed")
            if not state["remote_exists"] and not state["local_exists"] and not find_merge(repo, dev_tip, merged):
                raise MDFError("source 已清理，远端 develop 缺少回合证据", code="pull_state_changed")
            if done and not contains(repo, merged, sha(repo, "refs/heads/develop")):
                raise MDFError("仍需回合", code="backmerge_pending")
        if done:
            if not contains(repo, merged if pm or (publishes and not github) else head, sha(repo, f"refs/heads/{target}")):
                raise MDFError("本地目标缺少合入证据", code="pull_state_changed")
            if before_cleanup is not None:
                # refs 已清理，reconcile 在移除保留的 worktree 前仍需保存复核结果。
                before_cleanup(repo, dict(state, completed=True, remaining_actions=[]))
        else:
            stage = "sync"
            recheck()
            before = local_head(repo, target)
            sync_local(repo, target, integrate_develop=True, tip=tip)
            if before != local_head(repo, target):
                actions.append("synced")
            state["remaining_actions"].remove("sync")
            if back:
                stage = "backmerge"
                recheck()
                require_merge(repo, state, release=publishes)
                ready = backmerge(repo, state, label, published_version=version if publishes else None)
                if not ready:
                    emit({"ok": True, "operation": "finish-gitflow", "mode": "pr", "completed": False,
                          "status": "pending_backmerge" if reconcile_pm else "published_pending_backmerge",
                          "backmerge": state.get("backmerge"), "tag": state.get("tag"), "merge_commit": merged,
                          "pull_request": pull, "source": source, "remote_deleted": False, "delivery": state})
                    return
                if reconcile_pm and state.get("backmerge") and not contains(repo, state["backmerge"]["head"], refresh(repo, "develop")):
                    raise MDFError("回合存在未共享提交", code="backmerge_pending")
            stage = "remote_cleanup"
            recheck()
            if before_cleanup is not None:
                before_cleanup(repo, state)
            state["remote_exists"] = None
            if cleanup_remote(repo, source, head):
                actions.append("remote_deleted")
            state["remote_exists"] = False
            state["remaining_actions"].remove("remote_cleanup")
            stage = "local_cleanup"
            recheck(deleted="remote_deleted" in actions)
            if state["remote_exists"]:
                raise MDFError("远端 source 已重建", code="pull_state_changed")
            cleanup(repo, state)
            state["local_exists"] = False
    except MDFError as exc:
        if pm and proof["head_source"] == "platform" and stage in {"preflight", "pm_audit"}:
            state["delivery_succeeded"] = None
        if exc.code == "missing_source_anchor":
            raise
        raise MDFError(str(exc), code=exc.code, details={**state, "blocked_stage": stage, "cause": exc.details}) from exc
    state.update(remaining_actions=[], completed=True)
    emit({"ok": True, "operation": "finish-gitflow", "mode": "pr", "source": source, "delivery": state,
          "completed": True, "status": "completed", "pull_request": pull, "completed_actions": actions,
          "merge_commit": merged, "backmerge": state.get("backmerge"), "tag": state.get("tag"), "targets": targets,
          "remote_deleted": True, "remote_exists": False, "local_exists": False, "deleted": source, "pushed": True,
          "retained_worktree": state["retained_worktree"], "primary_worktree": str(primary_worktree(repo))})
