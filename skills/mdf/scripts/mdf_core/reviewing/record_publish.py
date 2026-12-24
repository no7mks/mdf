"""Record 多文件发布、逻辑生效点与崩溃恢复。

锁顺序严格单向：finish_lock (mdf/.finish.lock) -> clear_lock (flock mdf 目录)。
读者采用读前恢复 + 读后复核（防读写交错），不重入已持有的 finish_lock。
所有写入目标均由当前仓库 common dir、已核身份与 op_id 推导核对，绝不信任外部路径作为写入授权。
"""
import json
import os
import re
import secrets
import shutil
import stat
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


def _json_equal(left, right):
    """区分 JSON true/false 与 1/0 的严格等价比较。"""
    if isinstance(left, bool) or isinstance(right, bool):
        return type(left) is type(right) and left == right
    if isinstance(left, dict) and isinstance(right, dict):
        return left.keys() == right.keys() and all(_json_equal(left[k], right[k]) for k in left)
    if isinstance(left, list) and isinstance(right, list):
        return len(left) == len(right) and all(_json_equal(a, b) for a, b in zip(left, right))
    return left == right


def _under_common(repo, *parts):
    return git_common_dir(repo).resolve().joinpath(*parts)


def journal_path(repo):
    return _under_common(repo, "mdf", "review-record-journal.json")


def stage_dir(repo, op_id):
    return _under_common(repo, "mdf", "review-record-stage", op_id)


def done_marker_path(repo, op_id):
    return _under_common(repo, "mdf", "review-record-done", f"{op_id}.json")


def recovery_clear_override(repo):
    view = _RECOVERY_VIEW.get()
    if view is not None and view["common"] == git_common_dir(repo).resolve():
        return True, view["clear_expected"]
    return False, None


def recovery_pointer_override(repo, path):
    view = _RECOVERY_VIEW.get()
    if view is not None and view["common"] == git_common_dir(repo).resolve():
        canonical = _under_common(repo, "mdf", "review-runs", Path(path).name)
        if view["pointer_path"] == str(canonical):
            return True, view["pointer_expected"]
    return False, None


def recovery_unarchived_chain(path):
    view = _RECOVERY_VIEW.get()
    if view is not None and view["archived_chain"] is not None:
        target = Path(path)
        expected = Path(view["archived_chain"])
        if target.name == expected.name and target.parent.name == expected.parent.name and str(target.parent.resolve() / target.name) == str(expected):
            return True
    return False


def _serialize_json(value):
    return json.dumps(value, ensure_ascii=False, indent=2, sort_keys=True) + "\n"


def _write_private_json(path, value):
    """以私有权限（0600）原子落盘恢复日志、完成标记与暂存文件。"""
    require(not path.is_symlink(), f"Record 状态路径不得为 symlink: {path}")
    path.parent.mkdir(parents=True, exist_ok=True)
    with NamedTemporaryFile("w", dir=path.parent, encoding="utf-8", delete=False) as stream:
        temp = Path(stream.name)
        try:
            stream.write(_serialize_json(value))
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
    """按原创建语义发布业务 JSON；exclusive=True 使用内核原子不覆盖 link。"""
    require(not path.is_symlink(), f"Record 目标路径不得为 symlink: {path}")
    path.parent.mkdir(parents=True, exist_ok=True)
    existing_mode = None
    if not exclusive and path.exists():
        info = path.lstat()
        require(not stat.S_ISLNK(info.st_mode) and stat.S_ISREG(info.st_mode), f"Record 目标路径须为普通文件: {path}")
        existing_mode = stat.S_IMODE(info.st_mode)
    fd, temp = _open_business_temp(path.parent, tag)
    try:
        with os.fdopen(fd, "w", encoding="utf-8") as stream:
            stream.write(_serialize_json(value))
            stream.flush()
        if existing_mode is not None:
            temp_mode = stat.S_IMODE(temp.lstat().st_mode)
            if temp_mode & ~existing_mode:
                os.chmod(str(temp), temp_mode & existing_mode)
        if exclusive:
            try:
                os.link(str(temp), str(path))
            except FileExistsError:
                return False
            return True
        os.replace(str(temp), str(path))
        return True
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


def _target_entry(role, path, exists, exp_sha, exp_stat, target):
    return dict(
        role=role, path=str(path), expected_exists=exists, expected_sha256=exp_sha,
        expected_stat=exp_stat, target_sha256=digest(target), staged=f"{role}.json", target=target,
    )


def _valid_empty_chain(value, ident, root_sha, *, allow_archived):
    if not isinstance(value, dict) or set(value) != {"identity", "root_sha256", "links", "links_sha256", "archived"}:
        return False
    archived = value.get("archived")
    if type(archived) is not bool or (archived and not allow_archived):
        return False
    return (
        _json_equal(value.get("identity"), ident)
        and value.get("root_sha256") == root_sha
        and value.get("links") == []
        and value.get("links_sha256") == digest([])
    )


def _plan_targets(repo, data, pointer, previous_pointer):
    from .attempt import identity
    from .rechecks import empty_chain

    targets = []
    ident = identity(repo, data)
    id_hash = digest(ident)
    ptr_path = _under_common(repo, "mdf", "review-runs", f"{id_hash}.json")
    ptr_exists, ptr_val, ptr_sha, ptr_stat = _file_snapshot(ptr_path)
    require(_json_equal(ptr_val, previous_pointer), "实例指针已变化，保留现场")

    new_key = digest(pointer)
    rechecks_dir = _under_common(repo, "mdf", "review-rechecks", id_hash)
    new_chain_file = rechecks_dir / f"{new_key}.json"
    old_chain_file = rechecks_dir / f"{digest(previous_pointer)}.json" if previous_pointer else None
    require(old_chain_file is None or old_chain_file != new_chain_file, "新旧指针相同，拒绝覆盖")

    if old_chain_file is not None and (old_chain_file.exists() or old_chain_file.is_symlink()):
        old_exists, old_val, old_sha, old_stat = _file_snapshot(old_chain_file)
        if old_exists:
            targets.append(_target_entry("old_chain", old_chain_file, True, old_sha, old_stat, dict(old_val, archived=True)))

    new_exists, new_val, new_sha, new_stat = _file_snapshot(new_chain_file)
    empty = empty_chain(repo, data, new_key)
    if new_exists:
        require(_valid_empty_chain(new_val, ident, new_key, allow_archived=True), "完整根 Recheck 清单已存在且不符")
    targets.append(_target_entry("new_chain", new_chain_file, new_exists, new_sha, new_stat, empty))
    targets.append(_target_entry("pointer", ptr_path, ptr_exists, ptr_sha, ptr_stat, pointer))
    return targets


def _rmdir_if_empty(folder):
    try:
        folder.rmdir()
    except OSError:
        pass


def _cleanup_artifacts(journal, marker, staged, *, target_dirs=(), op_id=None):
    if journal is not None:
        journal.unlink(missing_ok=True)
    if marker is not None:
        marker.unlink(missing_ok=True)
        _rmdir_if_empty(marker.parent)
    if staged is not None:
        if staged.exists() and not staged.is_symlink():
            shutil.rmtree(staged, ignore_errors=True)
        _rmdir_if_empty(staged.parent)
    if op_id:
        prefix = f".record-{op_id[:16]}-"
        for folder in set(target_dirs):
            if folder.is_dir() and not folder.is_symlink():
                for item in folder.glob(f"{prefix}*.tmp"):
                    if not item.is_symlink() and item.is_file():
                        item.unlink(missing_ok=True)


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
                or not isinstance(item.get("expected_exists"), bool)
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
            or type(clear_info.get("same_value")) is not bool
            or clear_info.get("same_value") != (clear_info.get("expected") == clear_info.get("target"))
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


def verify_clear_lock_journal(repo, owner_op_id):
    """在 clear_lock 内只读核对 journal 归属；绝不反向获取 finish_lock。"""
    jpath = journal_path(repo)
    present = jpath.exists() or jpath.is_symlink()
    if owner_op_id is None:
        return "reconcile" if present else "ok"
    if not present:
        raise MDFError("Record 恢复日志在提交前消失，已保留现场", code="invalid_review_report")
    body, _, _ = _load_valid_journal(repo, jpath)
    require(body["op_id"] == owner_op_id, "Record 恢复日志归属不符，已保留现场")
    return "ok"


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
            and checksum == item["target_sha256"] and _json_equal(value, item["target"]) and stat_pair == item["expected_stat"]):
        return "UNCHANGED"
    if checksum == item["target_sha256"] and _json_equal(value, item["target"]):
        return "TARGET"
    if item["expected_exists"] and checksum == item["expected_sha256"] and stat_pair == item["expected_stat"]:
        return "EXPECTED"
    return "OTHER"


def _verify_staged_files(body, paths):
    """在任何业务写入前只读核验全部暂存体：缺失、路径错、symlink、多余项或内容损坏一律拒绝。"""
    staged_root = paths["stage_path"]
    if staged_root.is_symlink() or not staged_root.exists() or not staged_root.is_dir():
        raise MDFError("Record 暂存目录缺失或非法，已保留现场", code="invalid_review_report")
    entries = sorted(staged_root.iterdir())
    if any(p.is_symlink() or not p.is_file() for p in entries):
        raise MDFError("Record 暂存文件非法，已保留现场", code="invalid_review_report")
    expected_names = sorted(item["staged"] for item in body["targets"])
    if [p.name for p in entries] != expected_names:
        raise MDFError("Record 暂存文件集合不符，已保留现场", code="invalid_review_report")
    for item in body["targets"]:
        staged_file = staged_root / item["staged"]
        try:
            staged_val = read_json(staged_file)
        except MDFError as exc:
            raise MDFError("Record 暂存文件损坏，已保留现场", code="invalid_review_report") from exc
        require(
            _json_equal(staged_val, item["target"]) and digest(staged_val) == item["target_sha256"],
            "Record 暂存文件损坏，已保留现场",
        )


def _verify_target_ancestors(paths, resolved_targets):
    """在任何创建目录或写文件前核验全部目标及其上级目录均非 symlink/非目录。"""
    mdf_root = paths["common"] / "mdf"
    for target in resolved_targets.values():
        require(not target.is_symlink(), f"Record 目标路径不得为 symlink: {target}")
        cursor = target.parent
        while True:
            require(not cursor.is_symlink(), f"Record 目标父目录不得为 symlink: {cursor}")
            if cursor.exists():
                require(cursor.is_dir(), f"Record 目标父路径须为目录: {cursor}")
            if cursor == mdf_root or cursor == cursor.parent:
                break
            cursor = cursor.parent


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
    return "VALID" if _json_equal(content, expected_marker) else "CORRUPT"


def _classify_commit(repo, body, paths):
    """结合 clear 当前值与本操作独立完成标记判定是否越过逻辑生效点。"""
    from mdf_core.workspace import clear_commits

    if paths["clear_path"].is_symlink():
        return False, "OTHER"
    clear_info = body["clear"]
    cur_clear = clear_commits._load_unlocked(repo, "code_review")
    same_value = bool(clear_info.get("same_value"))
    expected = clear_info.get("expected")
    target = clear_info.get("target")
    marker = _marker_status(paths["marker_path"], body)

    if marker == "CORRUPT":
        return False, "OTHER"
    if same_value:
        if cur_clear != target:
            return False, "OTHER"
        return (True, "TARGET") if marker == "VALID" else (False, "EXPECTED")
    if cur_clear == target:
        return (True, "TARGET") if marker == "VALID" else (False, "OTHER")
    if cur_clear == expected:
        return False, "EXPECTED"
    return False, "OTHER"


def _intent_matches(body, intent):
    if not intent:
        return False
    return (
        body.get("repo") == intent["repo"]
        and _json_equal(body.get("identity"), intent["identity"])
        and body.get("left") == intent["left"]
        and body.get("head") == intent["head"]
        and body.get("initial_base") == intent["initial_base"]
        and body.get("run_dir") == intent["run_dir"]
    )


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


def _verify_chain_and_pointer(repo, data, *, left, head, initial_base, run_dir, expected_clear,
                              expected_pointer, target_pointer, archived_override, label):
    """共享真实取证核心：委托两轮共享归约核对左端点、覆盖门、重算指针与现场。"""
    from .attempt import identity
    from .local_context import verify_record_chain
    from .prepare import delivery_of, left_endpoint, rule_changes

    base = expected_pointer["head"] if expected_pointer else expected_clear
    if base and left == base and not rule_changes(repo, base, head, False):
        allowed = True
    else:
        allowed = left == left_endpoint(repo, None, data, initial_base)
    require(allowed, f"{label}左端点或规则不再有效，已保留现场")

    ident = identity(repo, data)
    view = dict(
        common=git_common_dir(repo).resolve(),
        clear_expected=expected_clear,
        pointer_path=str(_under_common(repo, "mdf", "review-runs", f"{digest(ident)}.json")),
        pointer_expected=expected_pointer,
        archived_chain=str(archived_override) if archived_override else None,
    )
    token = _RECOVERY_VIEW.set(view)
    try:
        verify_record_chain(repo, left, head, expected_pointer, run_dir, aggregate_leaf=False)
    finally:
        _RECOVERY_VIEW.reset(token)

    fresh_pointer = build_pointer(repo, data, head, run_dir)
    require(_json_equal(fresh_pointer, target_pointer), f"{label}指针与当前回执原件不符，已保留现场")
    require(
        git_is_clean(repo) and sha(repo, "HEAD") == head and _json_equal(identity(repo, delivery_of(repo)), identity(repo, data)),
        f"{label}复核后现场已变化，已保留现场",
    )
    return fresh_pointer


def _verify_intent_evidence(repo, body, paths, resolved_targets, states):
    """无论目标已写多少项，均按真实原件、直接父、外部日志与链状态完整复验。"""
    from .attempt import identity
    from .local_context import destination
    from .prepare import delivery_of
    from .rechecks import empty_chain

    intent_repo = Path(body["repo"])
    require(intent_repo.is_dir() and not intent_repo.is_symlink(), "Record 恢复原 worktree 缺失，已保留现场")
    require(git_root(intent_repo) == intent_repo.resolve(), "Record 恢复原路径不是有效 Git 根，已保留现场")
    require(git_common_dir(intent_repo).resolve() == paths["common"], "Record 恢复原 worktree 不属于同一仓库，已保留现场")
    require(git_is_clean(intent_repo), "Record 恢复期间 worktree 非 clean，已保留现场")
    head = body["head"]
    left = body["left"]
    require(sha(intent_repo, "HEAD") == head, "Record 恢复期间 HEAD 已变化，已保留现场")
    data = delivery_of(intent_repo)
    require(data and _json_equal(identity(intent_repo, data), body["identity"]), "Record 恢复交付身份不符，已保留现场")
    raw_run = Path(body["run_dir"])
    require(not raw_run.is_symlink(), "Record 恢复 run_dir 不得为 symlink，已保留现场")
    run_root = destination(intent_repo, body["run_dir"])
    require(str(run_root) == body["run_dir"], "Record 恢复 run_dir 位置不符，已保留现场")

    ptr_item = next(t for t in body["targets"] if t["role"] == "pointer")
    old_chain_item = next((t for t in body["targets"] if t["role"] == "old_chain"), None)
    new_chain_item = next((t for t in body["targets"] if t["role"] == "new_chain"), None)
    ptr_path = resolved_targets["pointer"]

    if not ptr_item["expected_exists"]:
        expected_pointer = None
    elif states["pointer"] == "EXPECTED":
        expected_pointer = read_json(ptr_path)
        require(digest(expected_pointer) == ptr_item["expected_sha256"], "Record 恢复旧指针摘要不符，已保留现场")
    elif states["pointer"] == "TARGET":
        saved_plan = read_json(run_root / "plan.json")
        expected_pointer = _raw_parent_pointer(saved_plan.get("parent"))
        require(
            isinstance(expected_pointer, dict) and digest(expected_pointer) == ptr_item["expected_sha256"],
            "Record 恢复原父指针与预期不符，已保留现场",
        )
    else:
        expected_pointer = read_json(ptr_path)

    archived_override = None
    id_hash = digest(body["identity"])
    rechecks_dir = _under_common(intent_repo, "mdf", "review-rechecks", id_hash)
    if expected_pointer is not None:
        expected_old = rechecks_dir / f"{digest(expected_pointer)}.json"
        if old_chain_item is not None:
            require(resolved_targets["old_chain"] == expected_old, "Record 恢复旧链与旧指针不符，已保留现场")
            if states["old_chain"] == "TARGET":
                cur_old = read_json(expected_old)
                require(
                    _json_equal(cur_old, old_chain_item["target"])
                    and cur_old.get("archived") is True
                    and _json_equal(cur_old.get("identity"), body["identity"])
                    and cur_old.get("root_sha256") == digest(expected_pointer),
                    "旧链归档状态异常，已保留现场",
                )
                unarchived = dict(cur_old, archived=False)
                require(digest(unarchived) == old_chain_item["expected_sha256"], "旧链内容已变化，已保留现场")
                archived_override = str(expected_old)
        else:
            require(not expected_old.exists() and not expected_old.is_symlink(), "Record 恢复遗漏已有旧链，已保留现场")
    else:
        require(old_chain_item is None, "Record 恢复旧链缺少预期旧指针，已保留现场")

    fresh_pointer = _verify_chain_and_pointer(
        intent_repo,
        data,
        left=left,
        head=head,
        initial_base=body.get("initial_base"),
        run_dir=body["run_dir"],
        expected_clear=body["clear"]["expected"],
        expected_pointer=expected_pointer,
        target_pointer=ptr_item["target"],
        archived_override=archived_override,
        label="Record 恢复",
    )

    require(new_chain_item is not None, "Record 恢复缺少新链目标，已保留现场")
    new_key = digest(fresh_pointer)
    expected_new = rechecks_dir / f"{new_key}.json"
    expected_empty = empty_chain(intent_repo, data, new_key)
    require(resolved_targets["new_chain"] == expected_new, "Record 恢复新链路径不符，已保留现场")
    require(old_chain_item is None or resolved_targets["old_chain"] != expected_new, "Record 恢复新旧链冲突，已保留现场")
    require(
        _valid_empty_chain(new_chain_item["target"], body["identity"], new_key, allow_archived=False)
        and _json_equal(new_chain_item["target"], expected_empty),
        "Record 恢复新链内容不符，已保留现场",
    )
    if new_chain_item["expected_exists"]:
        allowed_pre = {digest(expected_empty), digest(dict(expected_empty, archived=True))}
        require(new_chain_item["expected_sha256"] in allowed_pre, "Record 恢复已有新链旧摘要不符，已保留现场")
        if states["new_chain"] == "EXPECTED":
            cur_new = read_json(resolved_targets["new_chain"])
            require(
                _valid_empty_chain(cur_new, body["identity"], new_key, allow_archived=True)
                and digest(cur_new) == new_chain_item["expected_sha256"],
                "Record 恢复已有新链内容不符，已保留现场",
            )


def _apply_targets_checked(repo, body, paths, resolved_targets):
    """全量只读预检后再逐项重核并发布；预期不存在的目标用原子不覆盖 link。"""
    _verify_staged_files(body, paths)
    _verify_target_ancestors(paths, resolved_targets)
    pre_committed, pre_clear = _classify_commit(repo, body, paths)
    require(pre_committed and pre_clear == "TARGET", "Record 提交点状态变化，已保留现场")
    pre_states = {item["role"]: _classify_target(resolved_targets[item["role"]], item) for item in body["targets"]}
    require(all(state != "OTHER" for state in pre_states.values()), "检测到并发赢家或未完成的 Record 混合状态，已保留现场，禁止自动续写")

    tag = body["op_id"][:16]
    for item in body["targets"]:
        role = item["role"]
        target_path = resolved_targets[role]
        committed, clear_state = _classify_commit(repo, body, paths)
        require(committed and clear_state == "TARGET", "Record 提交点状态变化，已保留现场")
        cur_state = _classify_target(target_path, item)
        if cur_state in ("TARGET", "UNCHANGED"):
            continue
        if cur_state != "EXPECTED":
            raise MDFError("检测到并发赢家或未完成的 Record 混合状态，已保留现场，禁止自动续写", code="invalid_review_report")
        exclusive = not item["expected_exists"]
        published = _write_business_json(target_path, item["target"], exclusive=exclusive, tag=tag)
        if not published:
            after_state = _classify_target(target_path, item)
            if after_state not in ("TARGET", "UNCHANGED"):
                raise MDFError("检测到并发赢家或未完成的 Record 混合状态，已保留现场，禁止自动续写", code="invalid_review_report")


def _reconcile_locked(repo, match_intent):
    jpath = journal_path(repo)
    if not jpath.exists() and not jpath.is_symlink():
        return False
    body, paths, resolved_targets = _load_valid_journal(repo, jpath)
    marker = paths["marker_path"]
    staged = paths["stage_path"]
    committed, clear_state = _classify_commit(repo, body, paths)
    states = {item["role"]: _classify_target(resolved_targets[item["role"]], item) for item in body["targets"]}
    all_expected = all(state in ("EXPECTED", "UNCHANGED") for state in states.values())
    any_other = clear_state == "OTHER" or any(state == "OTHER" for state in states.values())

    if any_other:
        raise MDFError("检测到并发赢家或未完成的 Record 混合状态，已保留现场，禁止自动续写", code="invalid_review_report")

    _verify_staged_files(body, paths)
    _verify_target_ancestors(paths, resolved_targets)

    if not committed:
        if all_expected and clear_state == "EXPECTED":
            _cleanup_artifacts(jpath, marker, staged)
            return False
        raise MDFError("检测到未生效 Record 的异常部分写入，已保留现场", code="invalid_review_report")

    _verify_intent_evidence(repo, body, paths, resolved_targets, states)
    re_body, re_paths, re_targets = _load_valid_journal(repo, jpath)
    require(_json_equal(re_body, body), "Record 恢复期间日志变化，已保留现场")
    re_committed, re_clear = _classify_commit(repo, body, re_paths)
    re_states = {item["role"]: _classify_target(re_targets[item["role"]], item) for item in body["targets"]}
    require(re_committed and re_clear == "TARGET" and re_states == states, "Record 恢复期间状态变化，已保留现场")

    _apply_targets_checked(repo, body, re_paths, re_targets)

    final_committed, final_clear = _classify_commit(repo, body, re_paths)
    final_states = {item["role"]: _classify_target(re_targets[item["role"]], item) for item in body["targets"]}
    intent_repo = Path(body["repo"])
    require(
        final_committed
        and final_clear == "TARGET"
        and all(state in ("TARGET", "UNCHANGED") for state in final_states.values())
        and git_is_clean(intent_repo)
        and sha(intent_repo, "HEAD") == body["head"],
        "Record 恢复落盘后状态不一致，已保留现场",
    )
    _cleanup_artifacts(jpath, marker, staged, target_dirs=[p.parent for p in re_targets.values()], op_id=body["op_id"])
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


def _write_pending_summary(repo, data, pending_summary, head, expected_clear, expected_pointer, pre_check=None):
    from mdf_core.workspace import clear_commits
    from .history import pointer_file
    from .verdicts import revisions

    require(git_is_clean(repo) and sha(repo, "HEAD") == head, "写入末层汇总前现场变化")
    if clear_commits._load_unlocked(repo, "code_review") != expected_clear:
        return False
    ptr_file = pointer_file(repo, data)
    cur_ptr = read_json(ptr_file) if ptr_file.is_file() else None
    require(_json_equal(cur_ptr, expected_pointer), "写入末层汇总前实例指针变化")
    summary_path, sealed_body = pending_summary
    layer, reports = summary_path.parent.parent, summary_path.parent
    require(not summary_path.exists() and not summary_path.is_symlink(), "末层边界汇总已存在或非法")
    require(revisions(layer) == [], "末层裁定在汇总前变化")
    if pre_check is not None:
        pre_check()
    before_members = {p.stem for p in reports.glob("*.json")}
    require("boundary" not in before_members, "末层边界汇总已被并发写入，拒绝覆盖赢家")
    _write_summary_exclusive(summary_path, sealed_body)
    require(_json_equal(read_json(summary_path), sealed_body), "末层边界汇总落盘不完整")
    require({p.stem for p in reports.glob("*.json")} == before_members | {"boundary"}, "末层回执集合在汇总后变化")
    require(revisions(layer) == [], "末层裁定在汇总后变化")
    require(git_is_clean(repo) and sha(repo, "HEAD") == head, "写入末层汇总后现场变化")
    return clear_commits._load_unlocked(repo, "code_review") == expected_clear


def is_already_recorded(repo, data, *, left, head, run_dir, expected_clear, pointer):
    """检查本次 Record 是否已由前次恢复完整落盘，用于崩溃后的安全幂等重试。"""
    if not pointer or expected_clear != head:
        return False
    from .local_context import destination
    from .rechecks import chain_path, load_chain

    root = destination(repo, run_dir)
    if pointer.get("root") != str(root) or pointer.get("head") != head:
        return False
    plan_file = root / "plan.json"
    if not plan_file.is_file() or plan_file.is_symlink():
        return False
    saved = read_json(plan_file)
    if saved.get("left") != left or saved.get("plan_sha256") != pointer.get("plan_sha256"):
        return False
    chain_file = chain_path(repo, data, digest(pointer))
    if not chain_file.is_file() or chain_file.is_symlink():
        return False
    chain = load_chain(repo, data, pointer, archived=False)
    return chain.get("archived") is False and chain.get("links") == []


def verify_idempotent_record(repo, data, *, left, head, initial_base, run_dir, pointer):
    """幂等重试绝不跳过取证：必须重算整链、回执摘要与现场。"""
    from .attempt import identity
    from .local_context import destination
    from .rechecks import chain_key

    root = destination(repo, run_dir)
    saved = read_json(root / "plan.json")
    prior_parent = _raw_parent_pointer(saved.get("parent"))
    archived_override = None
    if prior_parent is not None:
        old_chain = _under_common(repo, "mdf", "review-rechecks", digest(identity(repo, data)), f"{chain_key(prior_parent)}.json")
        if old_chain.exists() or old_chain.is_symlink():
            require(old_chain.is_file() and not old_chain.is_symlink(), "旧链路径非法")
            require(read_json(old_chain).get("archived") is True, "旧链未归档")
            archived_override = str(old_chain)
    _verify_chain_and_pointer(
        repo,
        data,
        left=left,
        head=head,
        initial_base=initial_base,
        run_dir=run_dir,
        expected_clear=saved.get("prior_clear"),
        expected_pointer=prior_parent,
        target_pointer=pointer,
        archived_override=archived_override,
        label="幂等重试",
    )
    return True


def _journal_owned_by(repo, jpath, op_id):
    try:
        body, _, _ = _load_valid_journal(repo, jpath)
    except MDFError:
        return False
    return body["op_id"] == op_id


def _verify_precommit_targets(body, paths, resolved_targets):
    _verify_staged_files(body, paths)
    _verify_target_ancestors(paths, resolved_targets)
    for item in body["targets"]:
        state = _classify_target(resolved_targets[item["role"]], item)
        require(state in ("EXPECTED", "UNCHANGED"), f"发布前 {item['role']} 状态变化，已保留现场")


def publish_record(repo, data, *, left, head, initial_base, run_dir, expected_clear, expected_pointer,
                   pending_summary=None, pre_summary_check=None, post_summary_check=None, pre_commit_check=None):
    """按末层汇总（如有）-> 提交前原件复核 -> 暂存 -> clear CAS -> 逐项重核发布 -> 清理日志顺序提交。"""
    from mdf_core.workspace import clear_commits
    from .attempt import identity
    from .local_context import destination

    if pending_summary is not None:
        if not _write_pending_summary(repo, data, pending_summary, head, expected_clear, expected_pointer,
                                      pre_check=pre_summary_check):
            return False
        if post_summary_check is not None:
            post_summary_check()
    else:
        if clear_commits._load_unlocked(repo, "code_review") != expected_clear:
            return False
        if pre_commit_check is not None:
            pre_commit_check()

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
    paths = _canonical_paths(repo, body)
    resolved_targets = {item["role"]: Path(item["path"]) for item in targets}
    _verify_target_ancestors(paths, resolved_targets)

    staged.mkdir(parents=True, exist_ok=True)
    for item in targets:
        _write_private_json(staged / item["staged"], item["target"])
    _write_private_json(jpath, dict(body=body, sha256=digest(body)))

    def write_marker():
        _write_private_json(marker, dict(
            op_id=op_id,
            head=head,
            clear_expected=expected_clear,
            sha256=digest([op_id, head, expected_clear]),
        ))

    def check_precommit():
        _verify_precommit_targets(body, paths, resolved_targets)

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
                _cleanup_artifacts(jpath if _journal_owned_by(repo, jpath, op_id) else None, marker, staged)
            raise
        if not committed:
            _cleanup_artifacts(jpath, marker, staged)
            return False
        if not marker.is_file():
            check_and_mark()
        _apply_targets_checked(repo, body, paths, resolved_targets)
        _cleanup_artifacts(jpath, marker, staged, target_dirs=[p.parent for p in resolved_targets.values()], op_id=op_id)
        return True
    finally:
        _PUBLISHING.reset(token)
