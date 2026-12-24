"""Record 发布日志格式、路径推导、目标分类、暂存校验与读一致性快照。"""
from contextlib import contextmanager
from contextvars import ContextVar
import json
from pathlib import Path
import re
import shutil
import stat

from mdf_core.foundation.errors import MDFError
from mdf_core.lifecycle.delivery_state import digest, read_json
from mdf_core.workspace.gitutil import git_common_dir
from .evidence import json_equal
from .report import require

_RECOVERY_VIEW = ContextVar("record_recovery_view", default=None)
_HEX64 = re.compile(r"[0-9a-f]{64}")


def under_common(repo, *parts):
    return git_common_dir(repo).resolve().joinpath(*parts)


def journal_path(repo):
    return under_common(repo, "mdf", "review-record-journal.json")


def stage_dir(repo, op_id):
    return under_common(repo, "mdf", "review-record-stage", op_id)


def done_marker_path(repo, op_id):
    return under_common(repo, "mdf", "review-record-done", f"{op_id}.json")


@contextmanager
def recovery_view(view):
    token = _RECOVERY_VIEW.set(view)
    try:
        yield
    finally:
        _RECOVERY_VIEW.reset(token)


def recovery_clear_override(repo):
    view = _RECOVERY_VIEW.get()
    if view is not None and view["common"] == git_common_dir(repo).resolve():
        from mdf_core.workspace import clear_commits
        # 两轮各自确认已经生效的真实值，再向计划重放提供提交前的值。
        require(clear_commits._load_unlocked(repo, "code_review") == view["clear_target"], "Record 复核期间 clear_commit 已变化")
        return True, view["clear_expected"]
    return False, None


def recovery_pointer_override(repo, path):
    view = _RECOVERY_VIEW.get()
    if view is not None and view["common"] == git_common_dir(repo).resolve():
        canonical = under_common(repo, "mdf", "review-runs", Path(path).name)
        if view["pointer_path"] == str(canonical):
            return True, view["pointer_expected"]
    return False, None


def recovery_unarchived_chain(path):
    view = _RECOVERY_VIEW.get()
    if view is not None and view["archived_chain"] is not None:
        target = Path(path)
        expected = Path(view["archived_chain"])
        if (target.name == expected.name and target.parent.name == expected.parent.name
                and str(target.parent.resolve() / target.name) == str(expected)):
            return True
    return False


def serialize_json(value):
    return json.dumps(value, ensure_ascii=False, indent=2, sort_keys=True) + "\n"


def stat_pair(path):
    info = path.lstat()
    return [info.st_dev, info.st_ino]


def file_snapshot(path):
    if path.is_symlink():
        raise MDFError(f"Record 目标路径不得为 symlink: {path}", code="invalid_review_report")
    if not path.exists():
        return False, None, None, None
    require(path.is_file(), f"Record 目标路径须为普通文件: {path}")
    value = read_json(path)
    return True, value, digest(value), stat_pair(path)


def valid_chain_shape(value, ident, root_sha, *, expected_archived=None, allow_archived=True):
    """校验 Recheck 链的精确字段集合、身份、根摘要、links 摘要与严格布尔 archived。"""
    if not isinstance(value, dict) or set(value) != {"identity", "root_sha256", "links", "links_sha256", "archived"}:
        return False
    archived = value.get("archived")
    if type(archived) is not bool:
        return False
    if expected_archived is not None and archived is not expected_archived:
        return False
    if archived and not allow_archived:
        return False
    links = value.get("links")
    if not isinstance(links, list):
        return False
    return (
        json_equal(value.get("identity"), ident)
        and value.get("root_sha256") == root_sha
        and value.get("links_sha256") == digest(links)
    )


def valid_empty_chain(value, ident, root_sha, *, allow_archived):
    return (
        valid_chain_shape(value, ident, root_sha, allow_archived=allow_archived)
        and value.get("links") == []
        and value.get("links_sha256") == digest([])
    )


def _rmdir_if_empty(folder):
    try:
        folder.rmdir()
    except OSError:
        pass


def cleanup_artifacts(journal, marker, staged, *, target_dirs=(), op_id=None):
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


def compute_op_id(ident, repo_str, left, head, root_str, expected_clear, pointer, targets):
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


def valid_identity(ident):
    return (
        isinstance(ident, dict)
        and set(ident) == {"branch", "instance", "start"}
        and all(isinstance(ident[k], str) and ident[k].strip() for k in ("branch", "instance", "start"))
    )


def canonical_paths(repo, body):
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


def load_valid_journal(repo, jpath):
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
            or not valid_identity(body.get("identity"))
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
                or type(item.get("expected_exists")) is not bool
                or item.get("target_sha256") != digest(item["target"])
                or item.get("staged") != f"{item['role']}.json"):
            raise MDFError("Record 恢复日志目标条目损坏，已保留现场", code="invalid_review_report")

    ptr_item = next(t for t in body["targets"] if t["role"] == "pointer")
    expected_op = compute_op_id(
        body["identity"], body["repo"], body.get("left"), body.get("head"),
        body["run_dir"], body["clear"].get("expected"), ptr_item["target"], body["targets"],
    )
    if body["op_id"] != expected_op:
        raise MDFError("Record 恢复日志操作编号不符，已保留现场", code="invalid_review_report")

    paths = canonical_paths(repo, body)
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
    body, _, _ = load_valid_journal(repo, jpath)
    require(body["op_id"] == owner_op_id, "Record 恢复日志归属不符，已保留现场")
    return "ok"


def journal_owned_by(repo, jpath, op_id):
    try:
        body, _, _ = load_valid_journal(repo, jpath)
    except MDFError:
        return False
    return body["op_id"] == op_id


def classify_target(path, item):
    if path.is_symlink():
        return "OTHER"
    if not path.exists():
        return "EXPECTED" if not item["expected_exists"] else "OTHER"
    if not path.is_file():
        return "OTHER"
    try:
        value = read_json(path)
        sp = stat_pair(path)
    except (MDFError, OSError):
        return "OTHER"
    checksum = digest(value)
    if (item["expected_exists"] and item["expected_sha256"] == item["target_sha256"]
            and checksum == item["target_sha256"] and json_equal(value, item["target"]) and sp == item["expected_stat"]):
        return "UNCHANGED"
    if checksum == item["target_sha256"] and json_equal(value, item["target"]):
        return "TARGET"
    if item["expected_exists"] and checksum == item["expected_sha256"] and sp == item["expected_stat"]:
        return "EXPECTED"
    return "OTHER"


def verify_staged_files(body, paths):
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
            json_equal(staged_val, item["target"]) and digest(staged_val) == item["target_sha256"],
            "Record 暂存文件损坏，已保留现场",
        )


def verify_target_ancestors(paths, resolved_targets):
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


def marker_status(marker_path, body):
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
    return "VALID" if json_equal(content, expected_marker) else "CORRUPT"


def classify_commit(repo, body, paths):
    """结合 clear 当前值与本操作独立完成标记判定是否越过逻辑生效点。"""
    from mdf_core.workspace import clear_commits

    if paths["clear_path"].is_symlink():
        return False, "OTHER"
    clear_info = body["clear"]
    cur_clear = clear_commits._load_unlocked(repo, "code_review")
    same_value = bool(clear_info.get("same_value"))
    expected = clear_info.get("expected")
    target = clear_info.get("target")
    marker = marker_status(paths["marker_path"], body)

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


def raw_clear_code_review(repo):
    """零 Git 子进程读取 clear-commits.json 中的 code_review 原值，供整组读一致性快照使用。"""
    path = under_common(repo, "mdf", "clear-commits.json")
    if path.is_symlink():
        return ("symlink",)
    if not path.exists():
        return None
    try:
        raw = json.loads(path.read_text(encoding="utf-8"))
    except (OSError, ValueError):
        return ("corrupt",)
    if not isinstance(raw, dict):
        return ("corrupt",)
    val = raw.get("code_review")
    return val if isinstance(val, str) else None


def _dir_tree_stamp(folder):
    if folder.is_symlink():
        return ("symlink",)
    if not folder.exists():
        return None
    if not folder.is_dir():
        return ("not_dir",)
    items = []
    try:
        entries = sorted(folder.iterdir())
    except FileNotFoundError:
        return ("gone",)
    for entry in entries:
        try:
            info = entry.lstat()
        except FileNotFoundError:
            items.append((entry.name, "gone"))
            continue
        if stat.S_ISLNK(info.st_mode):
            items.append((entry.name, "symlink", info.st_dev, info.st_ino, info.st_mtime_ns))
        elif stat.S_ISDIR(info.st_mode):
            items.append((entry.name, "dir", _dir_tree_stamp(entry)))
        else:
            items.append((entry.name, info.st_dev, info.st_ino, info.st_mode, info.st_size, info.st_mtime_ns))
    return tuple(items)


def consistency_token(repo):
    """捕获同一 common dir 下 Record 发布状态（clear/runs/rechecks）的轻量原子观测令牌。"""
    return (
        raw_clear_code_review(repo),
        _dir_tree_stamp(under_common(repo, "mdf", "review-runs")),
        _dir_tree_stamp(under_common(repo, "mdf", "review-rechecks")),
    )
