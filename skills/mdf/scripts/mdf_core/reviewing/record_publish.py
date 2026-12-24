"""Record 多文件发布、逻辑生效点与崩溃恢复。

锁顺序严格单向：finish_lock (mdf/.finish.lock) -> clear_lock (flock mdf 目录)。
读者采用读前恢复 + 读后复核（防读写交错），不重入已持有的 finish_lock。
恢复日志中的所有写入目标均由当前仓库 common dir、已核身份与 op_id 推导核对，绝不信任外部路径作为写入授权。
"""
import json
import re
import shutil
from contextlib import nullcontext
from contextvars import ContextVar
from pathlib import Path
from tempfile import NamedTemporaryFile

from mdf_core.foundation.errors import MDFError
from mdf_core.lifecycle.delivery_state import digest, read_json
from mdf_core.workspace.gitutil import git_common_dir, git_is_clean, git_root
from .report import require
from .worktree import sha

_PUBLISHING = ContextVar("record_publishing", default=False)
_RECOVERING = ContextVar("record_recovering", default=False)
_RECOVERY_VIEW = ContextVar("record_recovery_view", default=None)
_HEX64 = re.compile(r"[0-9a-f]{64}")


def journal_path(repo):
    return git_common_dir(repo).resolve() / "mdf" / "review-record-journal.json"


def stage_dir(repo, op_id):
    return git_common_dir(repo).resolve() / "mdf" / "review-record-stage" / op_id


def done_marker_path(repo, op_id):
    return git_common_dir(repo).resolve() / "mdf" / "review-record-done" / f"{op_id}.json"


def recovery_clear_override(repo):
    view = _RECOVERY_VIEW.get()
    if view is not None and view["common"] == git_common_dir(repo).resolve():
        return True, view["clear_expected"]
    return False, None


def recovery_unarchived_chain(path):
    view = _RECOVERY_VIEW.get()
    if view is not None and view["archived_chain"] == str(path):
        return True
    return False


def _atomic_json(path, value):
    require(not path.is_symlink(), f"Record 状态路径不得为 symlink: {path}")
    path.parent.mkdir(parents=True, exist_ok=True)
    with NamedTemporaryFile("w", dir=path.parent, encoding="utf-8", delete=False) as stream:
        temp = Path(stream.name)
        try:
            stream.write(json.dumps(value, ensure_ascii=False, indent=2, sort_keys=True) + "\n")
            stream.flush()
            stream.close()
            temp.replace(path)
        finally:
            temp.unlink(missing_ok=True)


def _stat_pair(path):
    info = path.lstat()
    return [info.st_dev, info.st_ino]


def _file_snapshot(path):
    if path.is_symlink():
        raise MDFError(f"Record 目标路径不得为 symlink: {path}", code="invalid_review_report")
    if not path.exists():
        return False, None, None, None
    require(path.is_file(), f"Record 目标路径须为普通文件: {path}")
    value = read_json(path)
    return True, value, digest(value), _stat_pair(path)


def build_pointer(repo, data, head, run_dir):
    from .attempt import identity
    from .history import receipt_digest
    from .local_context import destination

    root = destination(repo, run_dir)
    checksum, last, record = receipt_digest(root)
    initial = read_json(root / "plan.json")
    return dict(
        **identity(repo, data),
        head=head,
        root=str(root),
        last=str(last),
        plan_sha256=initial["plan_sha256"],
        last_plan_sha256=record["plan_sha256"],
        receipts_sha256=checksum,
    )


def _plan_targets(repo, data, pointer, previous_pointer):
    from .history import pointer_file
    from .rechecks import chain_path, empty_chain

    targets = []
    ptr_path = pointer_file(repo, data)
    ptr_exists, ptr_val, ptr_sha, ptr_stat = _file_snapshot(ptr_path)
    require(ptr_val == previous_pointer, "实例指针已变化，保留现场")

    new_key = digest(pointer)
    new_chain_file = chain_path(repo, data, new_key)
    old_chain_file = chain_path(repo, data, digest(previous_pointer)) if previous_pointer else None
    same_chain = old_chain_file is not None and old_chain_file == new_chain_file

    if old_chain_file is not None and old_chain_file.exists():
        old_exists, old_val, old_sha, old_stat = _file_snapshot(old_chain_file)
        if old_exists:
            archived_val = dict(old_val, archived=True)
            targets.append(dict(
                role="old_chain",
                path=str(old_chain_file),
                expected_exists=True,
                expected_sha256=old_sha,
                expected_stat=old_stat,
                target_sha256=digest(archived_val),
                staged="old_chain.json",
                target=archived_val,
            ))

    if not same_chain:
        new_exists, new_val, new_sha, new_stat = _file_snapshot(new_chain_file)
        empty = empty_chain(repo, data, new_key)
        if new_exists:
            require(new_val == empty or new_val.get("links") == [], "完整根 Recheck 清单已存在且不符")
            new_target = new_val
        else:
            new_target = empty
        targets.append(dict(
            role="new_chain",
            path=str(new_chain_file),
            expected_exists=new_exists,
            expected_sha256=new_sha,
            expected_stat=new_stat,
            target_sha256=digest(new_target),
            staged="new_chain.json",
            target=new_target,
        ))
    elif old_chain_file is not None and not old_chain_file.exists():
        empty = empty_chain(repo, data, new_key)
        targets.append(dict(
            role="new_chain",
            path=str(new_chain_file),
            expected_exists=False,
            expected_sha256=None,
            expected_stat=None,
            target_sha256=digest(empty),
            staged="new_chain.json",
            target=empty,
        ))

    targets.append(dict(
        role="pointer",
        path=str(ptr_path),
        expected_exists=ptr_exists,
        expected_sha256=ptr_sha,
        expected_stat=ptr_stat,
        target_sha256=digest(pointer),
        staged="pointer.json",
        target=pointer,
    ))
    return targets


def _cleanup_artifacts(journal, marker, staged):
    journal.unlink(missing_ok=True)
    if marker is not None:
        marker.unlink(missing_ok=True)
    if staged is not None and staged.exists() and not staged.is_symlink():
        shutil.rmtree(staged, ignore_errors=True)


def _compute_op_id(ident, repo_str, left, head, root_str, expected_clear, pointer, targets):
    return digest([
        ident,
        repo_str,
        left,
        head,
        root_str,
        expected_clear,
        pointer,
        [t["target_sha256"] for t in targets],
    ])


def _valid_identity(ident):
    return (
        isinstance(ident, dict)
        and set(ident) == {"branch", "instance", "start"}
        and all(isinstance(ident[k], str) and ident[k].strip() for k in ("branch", "instance", "start"))
    )


def _canonical_paths(repo, body):
    common = git_common_dir(repo).resolve()
    ident = body["identity"]
    id_hash = digest(ident)
    op_id = body["op_id"]
    ptr_target = next(t["target"] for t in body["targets"] if t["role"] == "pointer")
    rechecks_dir = common / "mdf" / "review-rechecks" / id_hash
    return dict(
        common=common,
        clear_path=common / "mdf" / "clear-commits.json",
        marker_path=done_marker_path(repo, op_id),
        stage_path=stage_dir(repo, op_id),
        pointer_path=common / "mdf" / "review-runs" / f"{id_hash}.json",
        rechecks_dir=rechecks_dir,
        new_chain_path=rechecks_dir / f"{digest(ptr_target)}.json",
    )


def _load_valid_journal(repo, jpath):
    if jpath.is_symlink() or not jpath.is_file():
        raise MDFError(f"Record 恢复日志非法，已保留现场: {jpath}", code="invalid_review_report")
    try:
        raw = read_json(jpath)
    except MDFError as exc:
        raise MDFError(f"Record 恢复日志损坏，已保留现场: {jpath}", code="invalid_review_report") from exc
    body = raw.get("body")
    if (not isinstance(body, dict) or raw.get("sha256") != digest(body)
            or body.get("version") != 1
            or not isinstance(body.get("op_id"), str) or not _HEX64.fullmatch(body["op_id"])
            or not _valid_identity(body.get("identity"))
            or not isinstance(body.get("clear"), dict)
            or not isinstance(body.get("targets"), list) or not body["targets"]
            or not isinstance(body.get("repo"), str) or not isinstance(body.get("run_dir"), str)):
        raise MDFError(f"Record 恢复日志损坏或摘要不符，已保留现场: {jpath}", code="invalid_review_report")

    roles = [t.get("role") for t in body["targets"] if isinstance(t, dict)]
    if len(roles) != len(body["targets"]) or roles.count("pointer") != 1 or len(set(roles)) != len(roles):
        raise MDFError("Record 恢复日志目标角色非法，已保留现场", code="invalid_review_report")
    if not set(roles) <= {"old_chain", "new_chain", "pointer"}:
        raise MDFError("Record 恢复日志包含非法角色，已保留现场", code="invalid_review_report")

    for item in body["targets"]:
        if (not isinstance(item.get("path"), str)
                or not isinstance(item.get("target"), dict)
                or item.get("target_sha256") != digest(item["target"])
                or item.get("staged") != f"{item['role']}.json"):
            raise MDFError("Record 恢复日志目标条目损坏，已保留现场", code="invalid_review_report")

    ptr_item = next(t for t in body["targets"] if t["role"] == "pointer")
    expected_op = _compute_op_id(
        body["identity"], body["repo"], body.get("left"), body.get("head"),
        body["run_dir"], body["clear"].get("expected"), ptr_item["target"], body["targets"],
    )
    if body["op_id"] != expected_op:
        raise MDFError("Record 恢复日志操作编号不符，已保留现场", code="invalid_review_report")

    paths = _canonical_paths(repo, body)
    clear_info = body["clear"]
    if (clear_info.get("key") != "code_review"
            or clear_info.get("path") != str(paths["clear_path"])
            or clear_info.get("target") != body.get("head")
            or bool(clear_info.get("same_value")) != (clear_info.get("expected") == clear_info.get("target"))
            or body.get("done_marker") != str(paths["marker_path"])
            or body.get("stage_dir") != str(paths["stage_path"])):
        raise MDFError("Record 恢复日志受保护路径不符，已保留现场", code="invalid_review_report")

    resolved_targets = {}
    for item in body["targets"]:
        role = item["role"]
        target_path = Path(item["path"])
        if target_path.is_symlink():
            raise MDFError("Record 恢复目标不得为 symlink，已保留现场", code="invalid_review_report")
        if role == "pointer":
            if item["path"] != str(paths["pointer_path"]):
                raise MDFError("Record 恢复日志指针路径越界，已保留现场", code="invalid_review_report")
            resolved_targets[role] = paths["pointer_path"]
        elif role == "new_chain":
            if item["path"] != str(paths["new_chain_path"]):
                raise MDFError("Record 恢复日志新链路径越界，已保留现场", code="invalid_review_report")
            resolved_targets[role] = paths["new_chain_path"]
        else:
            if (target_path.parent != paths["rechecks_dir"]
                    or not _HEX64.fullmatch(target_path.stem) or target_path.suffix != ".json"):
                raise MDFError("Record 恢复日志旧链路径越界，已保留现场", code="invalid_review_report")
            resolved_targets[role] = paths["rechecks_dir"] / target_path.name
    return body, paths, resolved_targets


def _classify_target(path, item):
    if path.is_symlink():
        return "OTHER"
    if not path.exists():
        return "EXPECTED" if not item["expected_exists"] else "OTHER"
    if not path.is_file():
        return "OTHER"
    try:
        value = read_json(path)
        stat_pair = _stat_pair(path)
    except (MDFError, OSError):
        return "OTHER"
    checksum = digest(value)
    if (item["expected_exists"] and item["expected_sha256"] == item["target_sha256"]
            and checksum == item["target_sha256"] and value == item["target"] and stat_pair == item["expected_stat"]):
        return "UNCHANGED"
    if checksum == item["target_sha256"] and value == item["target"]:
        return "TARGET"
    if item["expected_exists"] and checksum == item["expected_sha256"] and stat_pair == item["expected_stat"]:
        return "EXPECTED"
    return "OTHER"


def _marker_status(marker_path, body):
    if marker_path.is_symlink():
        return "CORRUPT"
    if not marker_path.exists():
        return "ABSENT"
    if not marker_path.is_file():
        return "CORRUPT"
    try:
        content = read_json(marker_path)
    except MDFError:
        return "CORRUPT"
    expected_marker = dict(
        op_id=body["op_id"],
        head=body["head"],
        clear_expected=body["clear"]["expected"],
        sha256=digest([body["op_id"], body["head"], body["clear"]["expected"]]),
    )
    return "VALID" if content == expected_marker else "CORRUPT"


def _classify_commit(repo, body, marker_path):
    """结合 clear 当前值与本操作独立完成标记判定是否越过逻辑生效点。

    即使并发赢家恰好将 clear 写为与本操作相同的 target，本操作缺少合法完成标记时绝不视为已提交。
    """
    from mdf_core.workspace import clear_commits

    clear_info = body["clear"]
    cur_clear = clear_commits._load_unlocked(repo, "code_review")
    same_value = bool(clear_info.get("same_value"))
    expected = clear_info.get("expected")
    target = clear_info.get("target")
    marker = _marker_status(marker_path, body)

    if marker == "CORRUPT":
        return False, "OTHER"
    if same_value:
        if cur_clear != target:
            return False, "OTHER"
        if marker == "VALID":
            return True, "TARGET"
        return False, "EXPECTED"
    if cur_clear == target:
        if marker == "VALID":
            return True, "TARGET"
        return False, "OTHER"
    if cur_clear == expected:
        return False, "EXPECTED"
    return False, "OTHER"


def _intent_matches(body, intent):
    if not intent:
        return False
    return (
        body.get("repo") == intent["repo"]
        and body.get("identity") == intent["identity"]
        and body.get("left") == intent["left"]
        and body.get("head") == intent["head"]
        and body.get("initial_base") == intent["initial_base"]
        and body.get("run_dir") == intent["run_dir"]
    )


def _verify_intent_evidence(repo, body, paths, resolved_targets, states):
    from .attempt import identity
    from .local_context import coverage_gate, destination
    from .prepare import delivery_of, left_endpoint, rule_changes
    from .rechecks import chain_path, empty_chain

    intent_repo = Path(body["repo"])
    require(intent_repo.is_dir() and not intent_repo.is_symlink(), "Record 恢复原 worktree 缺失，已保留现场")
    require(git_root(intent_repo) == intent_repo.resolve(), "Record 恢复原路径不是有效 Git 根，已保留现场")
    require(git_common_dir(intent_repo).resolve() == paths["common"], "Record 恢复原 worktree 不属于同一仓库，已保留现场")
    require(git_is_clean(intent_repo), "Record 恢复期间 worktree 非 clean，已保留现场")
    head = body["head"]
    left = body["left"]
    require(sha(intent_repo, "HEAD") == head, "Record 恢复期间 HEAD 已变化，已保留现场")
    data = delivery_of(intent_repo)
    require(data and identity(intent_repo, data) == body["identity"], "Record 恢复交付身份不符，已保留现场")
    run_root = destination(intent_repo, body["run_dir"])
    require(str(run_root) == body["run_dir"], "Record 恢复 run_dir 位置不符，已保留现场")

    ptr_item = next(t for t in body["targets"] if t["role"] == "pointer")
    old_chain_item = next((t for t in body["targets"] if t["role"] == "old_chain"), None)
    new_chain_item = next((t for t in body["targets"] if t["role"] == "new_chain"), None)
    ptr_path = resolved_targets["pointer"]

    expected_pointer = read_json(ptr_path) if ptr_item["expected_exists"] and states["pointer"] == "EXPECTED" else None
    if ptr_item["expected_exists"] and expected_pointer is None:
        raise MDFError("Record 恢复缺少预期旧指针，已保留现场", code="invalid_review_report")
    if old_chain_item is not None:
        require(expected_pointer is not None, "Record 恢复旧链缺少预期旧指针，已保留现场")
        expected_old_chain = chain_path(intent_repo, data, digest(expected_pointer))
        require(resolved_targets["old_chain"] == expected_old_chain, "Record 恢复旧链与旧指针不符，已保留现场")

    expected_clear = body["clear"]["expected"]
    base = expected_pointer["head"] if expected_pointer else expected_clear
    if base and left == base and not rule_changes(intent_repo, base, head, False):
        allowed = True
    else:
        normal = left_endpoint(intent_repo, None, data, body.get("initial_base"))
        allowed = left == normal
    require(allowed, "Record 恢复左端点或规则不再有效，已保留现场")

    archived_override = None
    if old_chain_item is not None and states["old_chain"] == "TARGET":
        old_path = resolved_targets["old_chain"]
        cur_old = read_json(old_path)
        require(cur_old == old_chain_item["target"] and cur_old.get("archived") is True, "旧链归档状态异常，已保留现场")
        unarchived = dict(cur_old, archived=False)
        require(digest(unarchived) == old_chain_item["expected_sha256"], "旧链内容已变化，已保留现场")
        archived_override = str(old_path)

    view = dict(
        common=paths["common"],
        clear_expected=expected_clear,
        archived_chain=archived_override,
    )
    token = _RECOVERY_VIEW.set(view)
    try:
        reason = coverage_gate(intent_repo, left, head, expected_pointer, body["run_dir"])
        require(reason is None, f"Record 恢复证据复核失败 ({reason})，已保留现场")
    finally:
        _RECOVERY_VIEW.reset(token)

    fresh_pointer = build_pointer(intent_repo, data, head, body["run_dir"])
    require(fresh_pointer == ptr_item["target"], "Record 恢复重算指针与原意图不符，已保留现场")
    if new_chain_item is not None:
        expected_chain = empty_chain(intent_repo, data, digest(fresh_pointer))
        new_path = chain_path(intent_repo, data, digest(fresh_pointer))
        require(resolved_targets["new_chain"] == new_path, "Record 恢复新链路径不符，已保留现场")
        if new_chain_item["expected_exists"]:
            require(new_chain_item["target"].get("links") == [], "Record 恢复新链非空，已保留现场")
        else:
            require(new_chain_item["target"] == expected_chain, "Record 恢复新链内容不符，已保留现场")
    require(git_is_clean(intent_repo) and sha(intent_repo, "HEAD") == head, "Record 恢复复核后现场已变化，已保留现场")


def _apply_targets(body, paths, resolved_targets, states):
    staged_root = paths["stage_path"]
    for item in body["targets"]:
        role = item["role"]
        if states[role] in ("TARGET", "UNCHANGED"):
            continue
        staged_file = staged_root / item["staged"]
        if staged_file.is_file() and not staged_file.is_symlink():
            staged_val = read_json(staged_file)
            require(staged_val == item["target"] and digest(staged_val) == item["target_sha256"],
                    "Record 暂存文件损坏，已保留现场")
        _atomic_json(resolved_targets[role], item["target"])


def _reconcile_locked(repo, match_intent):
    jpath = journal_path(repo)
    if not jpath.exists() and not jpath.is_symlink():
        return False
    body, paths, resolved_targets = _load_valid_journal(repo, jpath)
    marker = paths["marker_path"]
    staged = paths["stage_path"]
    committed, clear_state = _classify_commit(repo, body, marker)
    states = {item["role"]: _classify_target(resolved_targets[item["role"]], item) for item in body["targets"]}
    all_expected = all(state in ("EXPECTED", "UNCHANGED") for state in states.values())
    all_target = all(state in ("TARGET", "UNCHANGED") for state in states.values())
    any_other = clear_state == "OTHER" or any(state == "OTHER" for state in states.values())

    if any_other:
        raise MDFError("检测到并发赢家或未完成的 Record 混合状态，已保留现场，禁止自动续写", code="invalid_review_report")

    if not committed:
        if all_expected and clear_state == "EXPECTED":
            _cleanup_artifacts(jpath, marker, staged)
            return False
        raise MDFError("检测到未生效 Record 的异常部分写入，已保留现场", code="invalid_review_report")

    if all_target:
        _cleanup_artifacts(jpath, marker, staged)
        return _intent_matches(body, match_intent)

    _verify_intent_evidence(repo, body, paths, resolved_targets, states)
    re_committed, re_clear = _classify_commit(repo, body, marker)
    re_states = {item["role"]: _classify_target(resolved_targets[item["role"]], item) for item in body["targets"]}
    require(re_committed and re_clear == "TARGET" and re_states == states, "Record 恢复期间状态变化，已保留现场")
    _apply_targets(body, paths, resolved_targets, states)
    _cleanup_artifacts(jpath, marker, staged)
    return _intent_matches(body, match_intent)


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
    """读前恢复并读后复核日志未出现，防止读写交错暴露新旧混合状态。"""
    if _PUBLISHING.get() or _RECOVERING.get():
        return reader()
    for _ in range(4):
        reconcile_pending(repo)
        value = reader()
        jpath = journal_path(repo)
        if not jpath.exists() and not jpath.is_symlink():
            return value
    raise MDFError("Record 发布持续进行中，请稍后重试", code="finish_busy")


def _write_pending_summary(repo, data, pending_summary, head, expected_clear, expected_pointer, pre_check=None):
    from mdf_core.workspace import clear_commits
    from .history import pointer_file
    from .local_context import write
    from .verdicts import revisions

    require(git_is_clean(repo) and sha(repo, "HEAD") == head, "写入末层汇总前现场变化")
    if clear_commits._load_unlocked(repo, "code_review") != expected_clear:
        return False
    ptr_file = pointer_file(repo, data)
    cur_ptr = read_json(ptr_file) if ptr_file.is_file() else None
    require(cur_ptr == expected_pointer, "写入末层汇总前实例指针变化")
    summary_path, sealed_body = pending_summary
    layer = summary_path.parent.parent
    reports = summary_path.parent
    require(not summary_path.exists() and not summary_path.is_symlink(), "末层边界汇总已存在或非法")
    require(revisions(layer) == [], "末层裁定在汇总前变化")
    if pre_check is not None:
        pre_check()
    before_members = {p.stem for p in reports.glob("*.json")}
    require("boundary" not in before_members, "末层边界汇总已被并发写入，拒绝覆盖赢家")
    write(summary_path, sealed_body)
    require(read_json(summary_path) == sealed_body, "末层边界汇总落盘不完整")
    require({p.stem for p in reports.glob("*.json")} == before_members | {"boundary"}, "末层回执集合在汇总后变化")
    require(revisions(layer) == [], "末层裁定在汇总后变化")
    require(git_is_clean(repo) and sha(repo, "HEAD") == head, "写入末层汇总后现场变化")
    return True


def is_already_recorded(repo, data, *, left, head, run_dir, expected_clear, pointer):
    """检查本次 Record 是否已由前次恢复完整落盘，用于崩溃后的安全幂等重试。"""
    if not pointer or expected_clear != head:
        return False
    from .local_context import destination
    from .rechecks import load_chain

    root = destination(repo, run_dir)
    if pointer.get("root") != str(root) or pointer.get("head") != head:
        return False
    plan_file = root / "plan.json"
    if not plan_file.is_file() or plan_file.is_symlink():
        return False
    saved = read_json(plan_file)
    if saved.get("left") != left or saved.get("plan_sha256") != pointer.get("plan_sha256"):
        return False
    chain = load_chain(repo, data, pointer, archived=False)
    return not chain.get("archived") and chain.get("links") == []


def _raw_parent_pointer(parent):
    if not parent or "link" not in parent:
        return parent
    return dict(
        branch=parent["branch"],
        instance=parent["instance"],
        start=parent["start"],
        head=parent["head"],
        root=parent["origin_root"],
        last=parent["origin_last"],
        plan_sha256=parent["plan_sha256"],
        last_plan_sha256=parent["origin_last_plan_sha256"],
        receipts_sha256=parent["origin_receipts_sha256"],
    )


def verify_idempotent_record(repo, data, *, left, head, initial_base, run_dir, pointer):
    """幂等重试绝不跳过取证：必须重算整链、回执摘要与现场。"""
    from .local_context import coverage_gate, destination
    from .prepare import left_endpoint, rule_changes
    from .rechecks import chain_key, chain_path

    root = destination(repo, run_dir)
    saved = read_json(root / "plan.json")
    prior_parent = _raw_parent_pointer(saved.get("parent"))
    base = prior_parent["head"] if prior_parent else saved.get("prior_clear")
    if base and left == base and not rule_changes(repo, base, head, False):
        allowed = True
    else:
        allowed = left == left_endpoint(repo, None, data, initial_base)
    require(allowed, "幂等重试左端点或规则不符")
    fresh = build_pointer(repo, data, head, run_dir)
    require(fresh == pointer, "已记录指针与当前回执原件不符")
    archived_override = str(chain_path(repo, data, chain_key(prior_parent))) if prior_parent else None
    view = dict(
        common=git_common_dir(repo).resolve(),
        clear_expected=saved.get("prior_clear"),
        archived_chain=archived_override,
    )
    token = _RECOVERY_VIEW.set(view)
    try:
        reason = coverage_gate(repo, left, head, prior_parent, run_dir)
        require(reason is None, f"幂等重试证据复核失败 ({reason})")
    finally:
        _RECOVERY_VIEW.reset(token)
    require(git_is_clean(repo) and sha(repo, "HEAD") == head, "幂等重试期间现场变化")
    return True


def _verify_precommit_targets(targets):
    for item in targets:
        state = _classify_target(Path(item["path"]), item)
        require(state in ("EXPECTED", "UNCHANGED"), f"发布前 {item['role']} 状态变化，已保留现场")


def publish_record(repo, data, *, left, head, initial_base, run_dir, expected_clear, expected_pointer,
                   pending_summary=None, pre_summary_check=None, post_summary_check=None):
    """按暂存 -> clear 生效点（含独立完成标记）-> 替换链与指针 -> 清理日志顺序提交。"""
    from mdf_core.workspace import clear_commits
    from .attempt import identity
    from .local_context import destination

    if pending_summary is not None:
        if not _write_pending_summary(repo, data, pending_summary, head, expected_clear, expected_pointer,
                                      pre_check=pre_summary_check):
            return False
        if post_summary_check is not None:
            post_summary_check()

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
    staged.mkdir(parents=True, exist_ok=True)
    for item in targets:
        _atomic_json(staged / item["staged"], item["target"])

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
    _atomic_json(jpath, dict(body=body, sha256=digest(body)))

    def write_marker():
        _atomic_json(marker, dict(
            op_id=op_id,
            head=head,
            clear_expected=expected_clear,
            sha256=digest([op_id, head, expected_clear]),
        ))

    def check_and_mark():
        _verify_precommit_targets(targets)
        write_marker()

    token = _PUBLISHING.set(True)
    try:
        if same_value:
            hooks = dict(before_write=lambda: _verify_precommit_targets(targets), after_write=write_marker)
        else:
            hooks = dict(before_write=check_and_mark)
        try:
            with clear_commits.commit_hooks(**hooks):
                committed = clear_commits.record(repo, "code_review", head, expected=expected_clear)
        except MDFError:
            if not marker.exists() and not marker.is_symlink():
                _cleanup_artifacts(jpath, marker, staged)
            raise
        if not committed:
            _cleanup_artifacts(jpath, marker, staged)
            return False
        if not marker.is_file():
            write_marker()
        for item in targets:
            if not (item["expected_exists"] and item["expected_sha256"] == item["target_sha256"]):
                _atomic_json(Path(item["path"]), item["target"])
        _cleanup_artifacts(jpath, marker, staged)
        return True
    finally:
        _PUBLISHING.reset(token)
