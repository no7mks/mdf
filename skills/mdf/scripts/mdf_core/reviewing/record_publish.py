"""Record 多文件发布、逻辑生效点、锁内原件终检、读一致性与崩溃恢复执行层。

锁顺序严格单向：finish_lock (mdf/.finish.lock) -> clear_lock (flock mdf 目录)。
读者采用整组一致性快照（读前恢复 + 读中监测 + 读后全集比对），不重入已持有的 finish_lock。
所有写入目标均由当前仓库 common dir、已核身份与真实原件推导核对，绝不信任外部路径或自述日志授权。
"""
from contextlib import nullcontext
from contextvars import ContextVar
import json
import os
from pathlib import Path
import secrets
import stat
from tempfile import NamedTemporaryFile

from mdf_core.foundation.errors import MDFError
from mdf_core.lifecycle.delivery_state import digest, read_json
from mdf_core.workspace.gitutil import git_common_dir, git_is_clean
from .evidence import current_session, json_equal
from .record_journal import (
    canonical_paths,
    classify_commit,
    classify_target,
    cleanup_artifacts,
    compute_op_id as _compute_op_id,
    consistency_token,
    done_marker_path,
    file_snapshot,
    journal_owned_by,
    journal_path,
    load_valid_journal,
    raw_clear_code_review,
    recovery_clear_override,
    recovery_pointer_override,
    recovery_unarchived_chain,
    serialize_json,
    stage_dir,
    under_common,
    valid_chain_shape,
    valid_empty_chain,
    verify_clear_lock_journal,
    verify_staged_files,
    verify_target_ancestors,
)
from .record_verify import (
    build_pointer,
    intent_matches,
    is_already_recorded,
    verify_final_published_state,
    verify_idempotent_record,
    verify_intent_evidence,
    verify_originals_checked,
    verify_pointer_matches_receipts,
)
from .report import require
from .worktree import sha

__all__ = [
    "_compute_op_id", "build_pointer", "done_marker_path", "is_already_recorded",
    "journal_path", "publish_record", "read_consistent", "reconcile_pending",
    "recovery_clear_override", "recovery_pointer_override", "recovery_unarchived_chain",
    "stage_dir", "verify_clear_lock_journal", "verify_idempotent_record",
]

_PUBLISHING = ContextVar("record_publishing", default=False)
_RECOVERING = ContextVar("record_recovering", default=False)
_READ_SCOPE = ContextVar("record_read_scope", default=None)
_REPLACE_GUARD = ContextVar("record_replace_guard", default=None)


class _ConsistentReadRetry(Exception):
    pass


def _write_private_json(path, value):
    """以私有权限（0600）原子落盘恢复日志、完成标记与暂存文件。"""
    require(not path.is_symlink(), f"Record 状态路径不得为 symlink: {path}")
    path.parent.mkdir(parents=True, exist_ok=True)
    with NamedTemporaryFile("w", dir=path.parent, encoding="utf-8", delete=False) as stream:
        temp = Path(stream.name)
        try:
            stream.write(serialize_json(value))
            stream.flush()
            stream.close()
            temp.replace(path)
        finally:
            temp.unlink(missing_ok=True)


def _open_business_temp(parent, tag):
    """按进程当前 umask 创建业务文件临时体（不改全局 umask、不硬编码权限）。"""
    for _ in range(32):
        candidate = parent / f".record-{tag}-{secrets.token_hex(6)}.tmp"
        try:
            fd = os.open(str(candidate), os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, 0o666)
            return fd, candidate
        except FileExistsError:
            continue
    raise MDFError(f"无法创建临时文件: {parent}", code="invalid_review_report")


def _write_business_json(path, value, *, exclusive=False, tag="pub"):
    """按原创建语义发布业务 JSON；exclusive=True 用原子 link，替换前复核旧目标防覆盖并发赢家。"""
    target = Path(path)
    require(not target.is_symlink(), f"Record 目标路径不得为 symlink: {target}")
    target.parent.mkdir(parents=True, exist_ok=True)
    existing_mode = None
    existing_stat = None
    if not exclusive and target.exists():
        info = target.lstat()
        require(not stat.S_ISLNK(info.st_mode) and stat.S_ISREG(info.st_mode), f"Record 目标路径须为普通文件: {target}")
        existing_mode = stat.S_IMODE(info.st_mode)
        existing_stat = [info.st_dev, info.st_ino]
    fd, temp = _open_business_temp(target.parent, tag)
    try:
        with os.fdopen(fd, "w", encoding="utf-8") as stream:
            stream.write(serialize_json(value))
            stream.flush()
        if existing_mode is not None:
            temp_mode = stat.S_IMODE(temp.lstat().st_mode)
            if temp_mode & ~existing_mode:
                os.chmod(str(temp), temp_mode & existing_mode)
        if exclusive:
            try:
                os.link(str(temp), str(target))
            except FileExistsError:
                return False
            return True
        if target.is_symlink():
            return False
        guard = _REPLACE_GUARD.get()
        if guard is not None and target == guard[0]:
            if classify_target(target, guard[1]) != "EXPECTED":
                return False
        elif existing_stat is not None:
            if not target.exists():
                return False
            cur_info = target.lstat()
            if not stat.S_ISREG(cur_info.st_mode) or [cur_info.st_dev, cur_info.st_ino] != existing_stat:
                return False
        os.replace(str(temp), str(target))
        return True
    finally:
        temp.unlink(missing_ok=True)


def _target_entry(role, path, exists, exp_sha, exp_stat, target):
    return dict(
        role=role, path=str(path), expected_exists=exists, expected_sha256=exp_sha,
        expected_stat=exp_stat, target_sha256=digest(target), staged=f"{role}.json", target=target,
    )


def _plan_targets(repo, data, pointer, previous_pointer):
    from .attempt import identity
    from .rechecks import empty_chain

    targets = []
    ident = identity(repo, data)
    id_hash = digest(ident)
    ptr_path = under_common(repo, "mdf", "review-runs", f"{id_hash}.json")
    ptr_exists, ptr_val, ptr_sha, ptr_stat = file_snapshot(ptr_path)
    require(json_equal(ptr_val, previous_pointer), "实例指针已变化，保留现场")

    new_key = digest(pointer)
    rechecks_dir = under_common(repo, "mdf", "review-rechecks", id_hash)
    new_chain_file = rechecks_dir / f"{new_key}.json"
    old_chain_file = rechecks_dir / f"{digest(previous_pointer)}.json" if previous_pointer else None
    require(old_chain_file is None or old_chain_file != new_chain_file, "新旧指针相同，拒绝覆盖")

    if old_chain_file is not None and (old_chain_file.exists() or old_chain_file.is_symlink()):
        old_exists, old_val, old_sha, old_stat = file_snapshot(old_chain_file)
        if old_exists:
            require(
                valid_chain_shape(old_val, ident, digest(previous_pointer), expected_archived=False),
                "旧链状态异常，保留现场",
            )
            targets.append(_target_entry("old_chain", old_chain_file, True, old_sha, old_stat, dict(old_val, archived=True)))

    new_exists, new_val, new_sha, new_stat = file_snapshot(new_chain_file)
    empty = empty_chain(repo, data, new_key)
    if new_exists:
        require(valid_empty_chain(new_val, ident, new_key, allow_archived=True), "完整根 Recheck 清单已存在且不符")
    targets.append(_target_entry("new_chain", new_chain_file, new_exists, new_sha, new_stat, empty))
    targets.append(_target_entry("pointer", ptr_path, ptr_exists, ptr_sha, ptr_stat, pointer))
    return targets


def _apply_targets_checked(repo, body, paths, resolved_targets):
    """全量只读预检后再逐项重核全组与目标并发布；首次用 link，替换前带 _REPLACE_GUARD 复核。"""
    verify_staged_files(body, paths)
    verify_target_ancestors(paths, resolved_targets)
    pre_committed, pre_clear = classify_commit(repo, body, paths)
    require(pre_committed and pre_clear == "TARGET", "Record 提交点状态变化，已保留现场")
    pre_states = {item["role"]: classify_target(resolved_targets[item["role"]], item) for item in body["targets"]}
    require(all(state != "OTHER" for state in pre_states.values()), "检测到并发赢家或未完成的 Record 混合状态，已保留现场，禁止自动续写")

    tag = body["op_id"][:16]
    for item in body["targets"]:
        role = item["role"]
        target_path = resolved_targets[role]
        committed, clear_state = classify_commit(repo, body, paths)
        require(committed and clear_state == "TARGET", "Record 提交点状态变化，已保留现场")
        all_states = {t["role"]: classify_target(resolved_targets[t["role"]], t) for t in body["targets"]}
        require(all(state != "OTHER" for state in all_states.values()), "检测到并发赢家或未完成的 Record 混合状态，已保留现场，禁止自动续写")
        cur_state = all_states[role]
        if cur_state in ("TARGET", "UNCHANGED"):
            continue
        if cur_state != "EXPECTED":
            raise MDFError("检测到并发赢家或未完成的 Record 混合状态，已保留现场，禁止自动续写", code="invalid_review_report")
        exclusive = not item["expected_exists"]
        guard_token = _REPLACE_GUARD.set((target_path, item))
        try:
            published = _write_business_json(target_path, item["target"], exclusive=exclusive, tag=tag)
        finally:
            _REPLACE_GUARD.reset(guard_token)
        if not published:
            after_state = classify_target(target_path, item)
            if after_state not in ("TARGET", "UNCHANGED"):
                raise MDFError("检测到并发赢家或未完成的 Record 混合状态，已保留现场，禁止自动续写", code="invalid_review_report")


def _reconcile_locked(repo, match_intent):
    jpath = journal_path(repo)
    if not jpath.exists() and not jpath.is_symlink():
        return False
    body, paths, resolved_targets = load_valid_journal(repo, jpath)
    marker = paths["marker_path"]
    staged = paths["stage_path"]
    committed, clear_state = classify_commit(repo, body, paths)
    states = {item["role"]: classify_target(resolved_targets[item["role"]], item) for item in body["targets"]}
    all_expected = all(state in ("EXPECTED", "UNCHANGED") for state in states.values())
    any_other = clear_state == "OTHER" or any(state == "OTHER" for state in states.values())

    if any_other:
        raise MDFError("检测到并发赢家或未完成的 Record 混合状态，已保留现场，禁止自动续写", code="invalid_review_report")

    verify_staged_files(body, paths)
    verify_target_ancestors(paths, resolved_targets)

    if not committed:
        if all_expected and clear_state == "EXPECTED":
            cleanup_artifacts(jpath, marker, staged)
            return False
        raise MDFError("检测到未生效 Record 的异常部分写入，已保留现场", code="invalid_review_report")

    outcome = verify_intent_evidence(repo, body, paths, resolved_targets, states)
    intent_repo = Path(body["repo"])
    re_body, re_paths, re_targets = load_valid_journal(repo, jpath)
    require(json_equal(re_body, body), "Record 恢复期间日志变化，已保留现场")
    re_committed, re_clear = classify_commit(repo, body, re_paths)
    re_states = {item["role"]: classify_target(re_targets[item["role"]], item) for item in body["targets"]}
    require(re_committed and re_clear == "TARGET" and re_states == states, "Record 恢复期间状态变化，已保留现场")
    verify_originals_checked(intent_repo, outcome, committed=True)

    _apply_targets_checked(repo, body, re_paths, re_targets)
    verify_final_published_state(
        intent_repo, body, re_paths, re_targets, outcome, summary_written=False, label="Record 恢复",
    )
    cleanup_artifacts(jpath, marker, staged, target_dirs=[p.parent for p in re_targets.values()], op_id=body["op_id"])
    return intent_matches(body, match_intent)


def reconcile_pending(repo, *, holding_finish_lock=None, match_intent=None):
    """检查并恢复未完成的 Record 多文件发布；不重入已持有的 finish_lock。"""
    if _PUBLISHING.get() or _RECOVERING.get():
        return False
    jpath = journal_path(repo)
    if not jpath.exists() and not jpath.is_symlink():
        return False
    from mdf_core.lifecycle.pull_finish import finish_lock, holding_finish_lock as is_holding

    already_locked = holding_finish_lock if holding_finish_lock is not None else is_holding(repo)
    token = _RECOVERING.set(True)
    try:
        with nullcontext() if already_locked else finish_lock(repo):
            return _reconcile_locked(repo, match_intent)
    finally:
        _RECOVERING.reset(token)


def read_consistent(repo, reader):
    """整组只读快照一致性：读前恢复、读中监测与读后全集快照比对，避免暴露并发新旧混合态。"""
    if _PUBLISHING.get() or _RECOVERING.get():
        return reader()
    common = git_common_dir(repo).resolve()
    jpath = journal_path(repo)
    session = current_session(repo)
    scope = _READ_SCOPE.get()
    if scope is not None and scope[0] == common:
        if jpath.exists() or jpath.is_symlink():
            raise _ConsistentReadRetry()
        value = reader()
        if jpath.exists() or jpath.is_symlink():
            raise _ConsistentReadRetry()
        if session is None and raw_clear_code_review(repo) != scope[1][0]:
            raise _ConsistentReadRetry()
        return value

    for _ in range(5):
        reconcile_pending(repo)
        if jpath.exists() or jpath.is_symlink():
            continue
        before = consistency_token(repo)
        token = _READ_SCOPE.set((common, before))
        try:
            value = reader()
        except _ConsistentReadRetry:
            if session is not None:
                raise MDFError("审查计划或快照漂移", code="invalid_review_report")
            continue
        except MDFError:
            if session is None and (jpath.exists() or jpath.is_symlink() or consistency_token(repo) != before):
                continue
            raise
        finally:
            _READ_SCOPE.reset(token)
        if jpath.exists() or jpath.is_symlink():
            if session is not None:
                raise MDFError("审查计划或快照漂移", code="invalid_review_report")
            continue
        after = consistency_token(repo)
        if after == before:
            return value
        if session is not None:
            if after[1:] == before[1:]:
                return value
            raise MDFError("审查计划或快照漂移", code="invalid_review_report")
    raise MDFError("Record 发布持续进行中，请稍后重试", code="finish_busy")


def _write_summary_exclusive(path, value):
    """原子不覆盖写入末层边界汇总，拒绝覆盖并发赢家。"""
    require(not path.is_symlink(), "输出文件不得为 symlink")
    with NamedTemporaryFile("w", dir=path.parent, encoding="utf-8", delete=False) as stream:
        temp = Path(stream.name)
        try:
            json.dump(value, stream, ensure_ascii=False)
            stream.flush()
            stream.close()
            try:
                os.link(str(temp), str(path))
            except FileExistsError as exc:
                raise MDFError("末层边界汇总已被并发写入，拒绝覆盖赢家", code="invalid_review_report") from exc
        finally:
            temp.unlink(missing_ok=True)


def _write_pending_summary(repo, data, pending_summary, head, expected_clear, expected_pointer, pre_check):
    from mdf_core.workspace import clear_commits
    from .history import pointer_file
    from .verdicts import inputs, revisions

    require(git_is_clean(repo) and sha(repo, "HEAD") == head, "写入末层汇总前现场变化")
    if clear_commits._load_unlocked(repo, "code_review") != expected_clear:
        return False
    ptr_file = pointer_file(repo, data)
    cur_ptr = read_json(ptr_file) if ptr_file.is_file() else None
    require(json_equal(cur_ptr, expected_pointer), "写入末层汇总前实例指针变化")
    summary_path, sealed_body = pending_summary
    layer, reports = summary_path.parent.parent, summary_path.parent
    require(not summary_path.exists() and not summary_path.is_symlink(), "末层边界汇总已存在或非法")
    # Pass B 已用拟写汇总验证完整裁定。写前比对原件，写后以实际汇总复核同一组输入。
    rows = revisions(layer)
    pre_check()
    before_members = {p.stem for p in reports.glob("*.json")}
    require("boundary" not in before_members, "末层边界汇总已被并发写入，拒绝覆盖赢家")
    _write_summary_exclusive(summary_path, sealed_body)
    require(json_equal(read_json(summary_path), sealed_body), "末层边界汇总落盘不完整")
    require({p.stem for p in reports.glob("*.json")} == before_members | {"boundary"}, "末层回执集合在汇总后变化")
    require(json_equal(revisions(layer), rows), "末层裁定在汇总后变化")
    if rows:
        require(json_equal(inputs(layer), rows[-1]["receipts"]), "末层裁定输入在汇总后变化")
    require(git_is_clean(repo) and sha(repo, "HEAD") == head, "写入末层汇总后现场变化")
    return clear_commits._load_unlocked(repo, "code_review") == expected_clear


def _verify_precommit_targets(body, paths, resolved_targets):
    verify_staged_files(body, paths)
    verify_target_ancestors(paths, resolved_targets)
    for item in body["targets"]:
        state = classify_target(resolved_targets[item["role"]], item)
        require(state in ("EXPECTED", "UNCHANGED"), f"发布前 {item['role']} 状态变化，已保留现场")


def publish_record(repo, data, *, left, head, initial_base, run_dir, expected_clear, expected_pointer,
                   pre_summary_check, pending_summary=None, post_summary_check=None, pre_commit_check=None,
                   originals_outcome=None):
    """按末层汇总（如有）-> 暂存 -> clear_lock 内原件与目标终检 -> clear CAS -> 逐项发布 -> 清理前终检顺序提交。"""
    from mdf_core.workspace import clear_commits
    from .attempt import identity
    from .local_context import destination

    if pending_summary is not None:
        if not _write_pending_summary(repo, data, pending_summary, head, expected_clear, expected_pointer,
                                      pre_check=pre_summary_check):
            return False
    else:
        if clear_commits._load_unlocked(repo, "code_review") != expected_clear:
            return False

    ident = identity(repo, data)
    root = destination(repo, run_dir)
    pointer = build_pointer(repo, data, head, run_dir)
    targets = _plan_targets(repo, data, pointer, expected_pointer)
    same_value = expected_clear == head
    op_id = _compute_op_id(ident, str(repo), left, head, str(root), expected_clear, pointer, targets)
    staged = stage_dir(repo, op_id)
    marker = done_marker_path(repo, op_id)
    jpath = journal_path(repo)

    require(not jpath.exists() and not jpath.is_symlink(), "存在未清理的 Record 恢复日志，保留现场")
    common = git_common_dir(repo).resolve()
    body = dict(
        version=1,
        op_id=op_id,
        repo=str(repo),
        identity=ident,
        left=left,
        head=head,
        initial_base=initial_base,
        run_dir=str(root),
        clear=dict(
            path=str(common / "mdf" / "clear-commits.json"),
            key="code_review",
            expected=expected_clear,
            target=head,
            same_value=same_value,
        ),
        done_marker=str(marker),
        stage_dir=str(staged),
        targets=targets,
    )
    paths = canonical_paths(repo, body)
    resolved_targets = {item["role"]: Path(item["path"]) for item in targets}
    verify_target_ancestors(paths, resolved_targets)

    staged.mkdir(parents=True, exist_ok=True)
    for item in targets:
        _write_private_json(staged / item["staged"], item["target"])
    _write_private_json(jpath, dict(body=body, sha256=digest(body)))

    summary_written = pending_summary is not None

    def write_marker():
        _write_private_json(marker, dict(
            op_id=op_id,
            head=head,
            clear_expected=expected_clear,
            sha256=digest([op_id, head, expected_clear]),
        ))

    def check_precommit():
        _verify_precommit_targets(body, paths, resolved_targets)
        if summary_written:
            if post_summary_check is not None:
                post_summary_check()
            elif originals_outcome is not None:
                verify_originals_checked(repo, originals_outcome, summary_written=True)
        else:
            if pre_commit_check is not None:
                pre_commit_check()
            elif originals_outcome is not None:
                verify_originals_checked(repo, originals_outcome, summary_written=False)
        verify_pointer_matches_receipts(root, pointer)

    def check_and_mark():
        check_precommit()
        write_marker()

    token = _PUBLISHING.set(True)
    try:
        if same_value:
            hooks = dict(before_write=check_precommit, after_write=write_marker, journal_op_id=op_id)
        else:
            hooks = dict(before_write=check_and_mark, journal_op_id=op_id)
        try:
            with clear_commits.commit_hooks(**hooks):
                committed = clear_commits.record(repo, "code_review", head, expected=expected_clear)
        except MDFError:
            if not marker.exists() and not marker.is_symlink():
                cleanup_artifacts(jpath if journal_owned_by(repo, jpath, op_id) else None, marker, staged)
            raise
        if not committed:
            cleanup_artifacts(jpath, marker, staged)
            return False
        if not marker.is_file():
            check_and_mark()
        _apply_targets_checked(repo, body, paths, resolved_targets)
        verify_final_published_state(
            repo, body, paths, resolved_targets, originals_outcome, summary_written=summary_written, label="Record 发布",
        )
        cleanup_artifacts(jpath, marker, staged, target_dirs=[p.parent for p in resolved_targets.values()], op_id=op_id)
        return True
    finally:
        _PUBLISHING.reset(token)
