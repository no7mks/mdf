"""同步远端同名工作分支，并固定同步增量验收的 commit。"""
from mdf_core.foundation.errors import MDFError, emit
from mdf_core.lifecycle.delivery_state import locate, read_json, safe, write_json
from mdf_core.lifecycle.objectives import check_commit, git_text, mark, parse_items, prerequisite, read_text, recorded, retry_index, unique, write_change
from mdf_core.workspace.gitutil import current_branch, ensure_clean, repo_path, require_git_root
from mdf_core.workspace.merge_policy import ancestor, git, sha
from mdf_core.workspace.squash import common_dir
from mdf_core.reviewing import attempt


def state_path(repo, source):
    return common_dir(repo) / "mdf/catch-up" / (source + ".json")


def pending_attempt(repo, source):
    path = state_path(repo, source)
    return path.is_file() and not read_json(path).get("completed_head")


_FROZEN = ("completed_head", "review_snapshot", "review_binding", "superseded",
           "merge_input", "snapshot_sha256", "review_remote")


def recoverable_pending(state):
    """首次冻结失败且尚未同步时留下的 pending，不能锁住过期 base。"""
    return (bool(state.get("base")) and "remote" in state and "previous_review" not in state
            and not state.get("review_bound") and not any(state.get(key) for key in _FROZEN))


def recover_unfrozen_pending(repo, path):
    if not path.is_file():
        return
    state = read_json(path)
    if recoverable_pending(state) and ancestor(repo, state["base"], "HEAD"):
        path.unlink()


def restore_pending(path, previous):
    if previous is None:
        path.unlink(missing_ok=True)
    else:
        path.write_bytes(previous)


def require_completed_attempt(repo, source):
    if pending_attempt(repo, source):
        raise MDFError("本轮 catch-up 尚未完成增量验收，先续办 catch-up", code="catchup_required",
                       details={"next_intent": "catch-up"})


def reopen_attempt(repo, source, base):
    """保留未验收增量左端；失败记录不得被已勾的 checklist 掩盖。"""
    path = state_path(repo, source)
    state = read_json(path) if path.is_file() else {}
    if state.get("completed_head"):
        state = {"base": state["completed_head"], "previous_review": attempt.previous(state)}
    state["base"] = state.get("base") or base
    state.pop("summary", None)
    write_json(path, state)
    from mdf_core.lifecycle.consolidation import mark_pending
    mark_pending(repo, source)


def remote_head(repo, source):
    if git(repo, "config", "--get", "remote.origin.url", check=False).returncode:
        return None
    rows = git(repo, "ls-remote", "--heads", "origin", f"refs/heads/{source}").stdout.split()
    return rows[0] if rows else None


def require_synced(repo, source):
    path = state_path(repo, source)
    state = read_json(path) if path.is_file() else {}
    remote = remote_head(repo, source)
    if (not state.get("completed_head") or not ancestor(repo, state["completed_head"], "HEAD") or state.get("remote") != remote):
        raise MDFError("远端同名工作分支 或本地待发布内容已变化，先完成 catch-up", code="catchup_required",
                       details={"next_intent": "catch-up", "remote": remote})
    if remote and not ancestor(repo, remote, "HEAD"):
        raise MDFError("待发布 commit 未包含远端同名工作分支", code="catchup_required")
    return remote


def command_catchup(args):
    from mdf_core.lifecycle.pull_finish import finish_lock
    repo = repo_path(args.repo)
    require_git_root(repo)
    with finish_lock(repo):
        result = catchup(repo, complete=args.complete, reviewed_head=args.reviewed_head, summary=args.summary)
    emit({"ok": True, "operation": "catch-up", **result})


def catchup(repo, *, complete=False, reviewed_head=None, summary=None):
    from mdf_core.lifecycle.incremental_plan import build_plan, plan_integration_review
    source = current_branch(repo)
    from mdf_core.workspace.gitutil import branch_details, git_in_progress_head
    if git_in_progress_head(repo):
        raise MDFError("先完成进行中的 Git 合并再续办 catch-up", code="unfinished_merge")
    details = branch_details(source, repo=repo)
    if not details["supported"]:
        raise MDFError("catch-up 需要工作分支", code="unsupported_branch")
    version = details.get("version")
    root, data = locate(repo)
    if data["branch"] != source:
        raise MDFError("该阶段须在交付 owner 工作分支执行", code="stage_branch")
    version = version or data.get("version")
    objectives = safe(repo, root / "objectives.md")
    relative = objectives.relative_to(repo).as_posix()
    text = read_text(objectives)
    if complete and not recorded(repo, relative, text):
        text = git_text(repo, f"HEAD:{relative}", checkout=True)
    items = parse_items(text)
    item = prerequisite(items, "catch-up")
    consolidate = unique(items, "consolidate", required=False) if item["checked"] and not complete else None
    path = state_path(repo, source)
    if complete:
        recover_unfrozen_pending(repo, path)
    if complete and not path.is_file():
        raise MDFError("先执行 catch-up 取得增量验收计划", code="catchup_required")
    if complete:
        require_completion_worktree(repo, objectives, text, completion_text(text, item, sha(repo, "HEAD")))
    else:
        ensure_clean(repo)
        recover_unfrozen_pending(repo, path)
    previous = path.read_bytes() if path.is_file() else None
    synced = False
    state = read_json(path) if path.is_file() else {"base": sha(repo, "HEAD")}
    if state.get("completed_head"):
        state["base"] = state["completed_head"]
    remote = remote_head(repo, source)
    if remote:
        git(repo, "fetch", "--no-tags", "origin", f"refs/heads/{source}")
        remote = sha(repo, "FETCH_HEAD")
    head = sha(repo, "HEAD")
    if complete:
        if not summary or not summary.strip() or reviewed_head != head:
            raise MDFError("完成同步须提供当前 reviewed-head 与增量验收 summary", code="sync_review_required")
        if remote and not ancestor(repo, remote, head):
            raise MDFError("远端同名工作分支 再次前进，重新执行 catch-up 并补检", code="catchup_required")
    else:
        # 同步前先证明基线及计划有效；尚未改动现场的失败不得撤销已有验收。
        # 同步后仍重建计划，且以下写入的 pending 保护保留到增量验收完成。
        build_plan(repo, root, data, explicit_base=state["base"])
        if version:
            from mdf_core.lifecycle.release_publish import publication_record, publication_record_path
            publication = publication_record(repo, source, version)
            if publication and not publication["published"]:
                remote_tag = git(repo, "ls-remote", "origin", f"refs/tags/v{version}").stdout.strip()
                if not remote_tag:
                    if publication.get("owned_tag") and publication.get("tag_oid"):
                        git(repo, "update-ref", "-d", f"refs/tags/v{version}", publication["tag_oid"])
                    publication_record_path(repo, source, version).unlink()
        from mdf_core.lifecycle.consolidation import mark_pending
        mark_pending(repo, source)
        if state.get("completed_head"):
            state = {"base": state["base"], "previous_review": attempt.previous(state)}
        state["remote"] = remote
        write_json(path, state)
        if item["checked"] and not (consolidate and consolidate["checked"]):
            reopened = mark(text, item, False)
            write_change(objectives, text, reopened)
            git(repo, "add", "--", relative)
            git(repo, "commit", "-m", "docs(release): 重新核对远端同步")
            check_commit(repo, relative, reopened)
        synced = False
        if remote and not ancestor(repo, remote, "HEAD"):
            attempt.begin(repo, path, state, remote, sha(repo, "HEAD"))
            synced = True
            merged = git(repo, "merge", "--no-edit", "--ff", "-m", "chore(release): 同步远端同名分支", remote, check=False)
            if merged.returncode:
                raise MDFError("远端同名工作分支 合并失败；解决冲突并提交后续办 catch-up", code="merge_conflict",
                               details={"base": state["base"], "remote": remote})
        root, data = locate(repo)
    review_head = head if complete else sha(repo, "HEAD")
    refs = attempt.inputs(repo, data, state, review_head)
    try:
        plan = build_plan(repo, root, data, explicit_base=state["base"], explicit_head=review_head, ref_oids=refs)
        snap = None if complete else attempt.freeze_attempt(repo, path, "catch-up", state, data, plan, refs)
        plan_integration_review(repo, plan, data, snap)
    except Exception:
        current = read_json(path) if path.is_file() else {}
        if (not complete and not synced and not current.get("review_snapshot")
                and not current.get("merge_input")):
            restore_pending(path, previous)
        raise
    if complete:
        if sha(repo, "HEAD") != head or plan["head"] != head:
            raise MDFError("验收计划期间 HEAD 变化，重新核对增量后完成 catch-up", code="sync_review_required")
        require_completion_worktree(repo, objectives, text, completion_text(text, item, head))
        if state.get("completed_head") == head and state.get("remote") == remote and item["checked"]:
            ensure_clean(repo)
            return {"completed": True, "remote": remote, "plan": plan, "head": head, "next_intent": "consolidate"}
        desired = completion_text(text, item, head)

        def check_worktree():
            require_completion_worktree(repo, objectives, text, desired)

        attempt.complete_bound(repo, path, state, head, remote, retry_check=check_worktree)
        check_worktree()
        if desired != text:
            write_change(objectives, text, desired)
            git(repo, "add", "--", str(objectives.relative_to(repo)))
            git(repo, "commit", "-m", "docs(release): 完成远端同步与增量验收")
        completed = sha(repo, "HEAD")
        if desired != text:
            parents = git(repo, "show", "-s", "--format=%P", completed).stdout.split()
            changed = set(git(repo, "diff", "--name-only", head, completed).stdout.splitlines())
            if parents != [head] or changed != {relative} or not recorded(repo, relative, desired, completed):
                raise MDFError("同步记录提交夹带未验收变化，保留现场重新验收", code="sync_review_required")
        elif completed != head:
            raise MDFError("验收完成前 HEAD 变化", code="sync_review_required")
        ensure_clean(repo)
        state.update(completed_head=completed, remote=remote, summary=summary)
        write_json(path, state)
    return {"completed": complete, "remote": remote, "plan": plan,
            "head": sha(repo, "HEAD"), "next_intent": "consolidate" if complete else "catch-up"}


def completion_text(text, item, head):
    import re
    baseline_pattern = re.compile(r"(?m)^[ \t]*(?:- )?catch-up 基线：[0-9a-f]{40}")
    desired = mark(text, item)
    baseline = f"catch-up 基线：{head}"
    if baseline_pattern.search(desired):
        return baseline_pattern.sub(baseline, desired)
    newline = "\r\n" if "\r\n" in desired else "\n"
    return desired + (newline if desired.endswith("\n") else newline * 2) + baseline + newline


def require_completion_worktree(repo, path, original, desired):
    from mdf_core.lifecycle.stage_route import _dirty_names
    dirty = set(_dirty_names(repo))
    if not dirty:
        return
    relative = path.relative_to(repo).as_posix()
    if (dirty != {relative} or path.is_symlink() or read_text(path) != desired
            or git(repo, "diff", "--summary", "HEAD", "--", relative).stdout.strip()
            or not retry_index(repo, relative, original, desired)):
        ensure_clean(repo)
