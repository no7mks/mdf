"""单次观察会话的真实边义务核验、A/B 证据比对与提交前关键原件清单复核。"""
from __future__ import annotations

from copy import deepcopy
from dataclasses import dataclass
import hashlib
from pathlib import Path
import stat
from typing import Any

from mdf_core.foundation.errors import MDFError
from mdf_core.lifecycle.delivery_state import digest, read_json
from mdf_core.workspace.gitutil import git_common_dir, git_is_clean
from .schema import fail

FileStamp = tuple[int, int, int, int, int | None, str]

EDGE_OBLIGATIONS: dict[str, tuple[str, ...]] = {
    "entry": ("live_head", "live_clean_or_snapshot", "live_delivery", "live_clear", "git_attributes"),
    "full_root": ("plan_file", "shard_files", "receipt_files", "adjudications_or_absent", "git_facts"),
    "recheck_link": ("chain_file", "recheck_marker", "receipt_files", "git_facts"),
    "repair": ("direct_parent", "plan_file", "shard_files", "receipt_files", "repair_window"),
    "recovery_binding": ("journal_prefix", "external_log", "parent_stamp", "window_commits"),
    "preserved_switch": ("stop_proof", "archive_inventory", "switch_rule_diff", "preserved_chain"),
    "preserved_leaf": ("plan_file", "shard_files", "partial_receipts", "unadjudicated_tail", "git_facts"),
    "integration_bound": ("active_attempt_or_historical", "frozen_snapshot", "git_facts"),
    "redispatch_target": (
        "existing_plan", "existing_shards", "existing_boundary_or_absent",
        "existing_reports", "no_successors", "live_preconditions", "git_facts",
    ),
}


def require(condition: Any, message: str) -> None:
    if not condition:
        fail("$", message)


def json_equal(left: Any, right: Any) -> bool:
    """区分 JSON true/false 与 1/0 的严格等价比较。"""
    if isinstance(left, bool) or isinstance(right, bool):
        return type(left) is type(right) and left == right
    if isinstance(left, dict) and isinstance(right, dict):
        return left.keys() == right.keys() and all(json_equal(left[k], right[k]) for k in left)
    if isinstance(left, (list, tuple)) and isinstance(right, (list, tuple)):
        return type(left) is type(right) and len(left) == len(right) and all(json_equal(a, b) for a, b in zip(left, right))
    return left == right


def file_stat_key(target: Path, *, include_mtime: bool = True) -> tuple[int, int, int, int, int | None]:
    """零字节读取的文件元数据指纹，用于 O(1) 变更探测。"""
    try:
        info = target.lstat()
    except OSError as exc:
        raise MDFError(f"无法读取记录: {target.name}", code="invalid_delivery") from exc
    require(not stat.S_ISLNK(info.st_mode) and stat.S_ISREG(info.st_mode), f"{target} 不是普通文件")
    return (info.st_dev, info.st_ino, info.st_mode, info.st_size, info.st_mtime_ns if include_mtime else None)


def file_stamp(target: Path, *, include_mtime: bool = True) -> FileStamp:
    meta = file_stat_key(target, include_mtime=include_mtime)
    try:
        raw_hash = hashlib.sha256(target.read_bytes()).hexdigest()
    except OSError as exc:
        raise MDFError(f"无法读取记录: {target.name}", code="invalid_delivery") from exc
    return (*meta, raw_hash)


@dataclass(frozen=True)
class EdgeCheck:
    edge_type: str
    node_id: str
    parent_id: str | None
    coords: tuple[tuple[str, Any], ...] = ()


@dataclass(frozen=True)
class OriginalCheck:
    """按 Pass B 真实业务消费顺序记录的受约束原件复核项，保留业务首错与结构化 details。"""
    kind: str
    path: str
    expected: Any
    meta: tuple[tuple[str, Any], ...] = ()


@dataclass(frozen=True)
class OriginalManifest:
    """由 Pass B 导出的不可变关键原件清单，供提交前锁内复核，不暴露会话对象。"""
    head: str
    delivery: dict[str, Any] | None
    files: tuple[tuple[str, FileStamp], ...]
    dirs: tuple[tuple[str, tuple[int, int, int | None]], ...]
    dir_members: tuple[tuple[tuple[str, str], tuple[str, ...]], ...]
    logs: tuple[tuple[tuple[str, str, str], str], ...]
    journal_prefixes: tuple[tuple[tuple[str, str, str], tuple[int, str]], ...]
    absent_bindings: tuple[tuple[str, str, str], ...]
    absences: tuple[tuple[str, str], ...]
    pointer_states: tuple[tuple[str, FileStamp | None], ...] = ()
    chain_states: tuple[tuple[str, FileStamp | None], ...] = ()
    clear_states: tuple[tuple[str, str | None], ...] = ()
    checks: tuple[OriginalCheck, ...] = ()


def _all_members_recorded(session: Any, folder: Path, pattern: str) -> bool:
    names = session._dir_members.get((str(folder), pattern))
    return names is not None and all(str(folder / name) in session._files for name in names)


def _has_layer_git_facts(session: Any, left: Any, head: Any, *, dirty: bool = False, need_ancestor: bool = False) -> bool:
    if not (isinstance(left, str) and left and isinstance(head, str) and head):
        return False
    repo_abs = session.repo_abs
    facts = session._facts
    if ("fixed.tree_rlz", repo_abs, "no-replace", left) not in facts:
        return False
    if ("fixed.tree_rlz", repo_abs, "no-replace", head) not in facts:
        return False
    if not dirty:
        if ("fixed.changed_paths", repo_abs, "no-replace:diff", left, head) not in facts:
            return False
        if ("fixed.source_modules", repo_abs, "no-replace", head) not in facts:
            return False
    if need_ancestor and ("fixed.ancestor", repo_abs, "replace", left, head) not in facts:
        return False
    return True


def missing_for_edge(session: Any, edge: EdgeCheck) -> list[str]:
    """按具体节点路径、端点与读取视图核对本轮真实落表记录，严禁无关层串用或空声明。"""
    coords = dict(edge.coords)
    kind = edge.edge_type
    repo_abs = session.repo_abs
    facts = session._facts
    missing: list[str] = []

    if kind == "entry":
        attrs = str(git_common_dir(session.repo) / "info" / "attributes")
        head_key = ("live.head", repo_abs, "no-replace")
        expected_head = coords.get("head")
        if head_key not in facts or (expected_head and session._values.get(head_key) != expected_head):
            missing.append("live_head")
        if ("live.clean", repo_abs) not in facts and ("live.snapshot", repo_abs) not in facts:
            missing.append("live_clean_or_snapshot")
        deliv = facts.get(("live.delivery", repo_abs))
        if deliv is None or (deliv.present and not any(k[:2] == ("live.identity", repo_abs) for k in facts)):
            missing.append("live_delivery")
        if ("live.clear", repo_abs, "code_review") not in facts or "code_review" not in session._clear_states:
            missing.append("live_clear")
        if attrs not in session._files and ("git_attributes_absent", attrs) not in session._absences:
            missing.append("git_attributes")
    elif kind in ("full_root", "repair"):
        folder = Path(edge.node_id)
        left, head, dirty = coords.get("left"), coords.get("head"), bool(coords.get("dirty"))
        if kind == "repair" and (not edge.parent_id or str(Path(edge.parent_id) / "plan.json") not in session._files):
            missing.append("direct_parent")
        if str(folder / "plan.json") not in session._files or str(folder) not in session._dirs:
            missing.append("plan_file")
        if not _all_members_recorded(session, folder, "shard-*.json"):
            missing.append("shard_files")
        if not _all_members_recorded(session, folder / "reports", "*.json") or (str(folder), "boundary-*.json") not in session._dir_members:
            missing.append("receipt_files")
        if kind == "full_root":
            vfile = str(folder / "adjudications.json")
            if vfile not in session._files and ("no_adjudications", vfile) not in session._absences:
                missing.append("adjudications_or_absent")
            if not _has_layer_git_facts(session, left, head, dirty=dirty):
                missing.append("git_facts")
        elif not _has_layer_git_facts(session, left, head, dirty=dirty, need_ancestor=True):
            missing.append("repair_window")
    elif kind == "recovery_binding":
        jpath = str(coords.get("journal_path", ""))
        run = str(coords.get("run", ""))
        psha = str(coords.get("parent_plan_sha256", ""))
        if (jpath, run, psha) not in session._journal_prefixes:
            missing.append("journal_prefix")
        log_path = coords.get("log_path")
        if log_path and Path(log_path).is_absolute() and (str(log_path), psha, run) not in session._logs:
            missing.append("external_log")
        if not edge.parent_id or str(Path(edge.parent_id) / "boundary-packet.json") not in session._files:
            missing.append("parent_stamp")
        win_h, win_r = coords.get("window_h"), coords.get("window_r")
        win_commits = coords.get("window_commits") or ()
        if (
            not (isinstance(win_h, str) and isinstance(win_r, str) and win_commits)
            or ("fixed.commits_between", repo_abs, "no-replace:rev-list-parents", win_h, win_r) not in facts
            or not all(("fixed.delta", repo_abs, "no-replace:diff-raw", base, tip) in facts for base, tip in win_commits)
        ):
            missing.append("window_commits")
    elif kind == "preserved_switch":
        source = Path(edge.node_id)
        stop_file = str(coords.get("stop_file", ""))
        tail_raw = str(coords.get("tail_dir", ""))
        old_head, new_head = coords.get("old_head"), coords.get("new_head")
        if not stop_file or stop_file not in session._files:
            missing.append("stop_proof")
        if str(source) not in session._dirs or str(source / "plan.json") not in session._files:
            missing.append("archive_inventory")
        if (
            not (isinstance(old_head, str) and isinstance(new_head, str))
            or ("fixed.ancestor", repo_abs, "replace", old_head, new_head) not in facts
            or ("fixed.ordinary_changes", repo_abs, "no-replace:first-parent", old_head, new_head) not in facts
        ):
            missing.append("switch_rule_diff")
        tail = Path(tail_raw) if tail_raw else None
        chain_dirs = [Path(p) for p in (coords.get("chain_dirs") or ())]
        if (
            tail is None
            or not chain_dirs
            or chain_dirs[0] != source
            or chain_dirs[-1] != tail
            or any(str(d / "plan.json") not in session._files or (str(d / "reports"), "*.json") not in session._dir_members for d in chain_dirs)
            or ("no_repair", str(tail / "repair")) not in session._absences
        ):
            missing.append("preserved_chain")
    elif kind == "preserved_leaf":
        folder = Path(edge.node_id)
        left, head, dirty = coords.get("left"), coords.get("head"), bool(coords.get("dirty"))
        is_repair = bool(coords.get("is_repair"))
        if is_repair and (not edge.parent_id or str(Path(edge.parent_id) / "plan.json") not in session._files):
            missing.append("direct_parent")
        if str(folder / "plan.json") not in session._files or str(folder) not in session._dirs:
            missing.append("plan_file")
        if not _all_members_recorded(session, folder, "shard-*.json"):
            missing.append("shard_files")
        bnames = session._dir_members.get((str(folder), "boundary-*.json"))
        if (
            not _all_members_recorded(session, folder / "reports", "*.json")
            or bnames is None
            or (bnames and not all(str(folder / n) in session._files for n in bnames))
            or (not bnames and ("boundary_packet_absent", str(folder / "boundary-packet.json")) not in session._absences)
        ):
            missing.append("partial_receipts")
        if (
            ("no_adjudications", str(folder / "adjudications.json")) not in session._absences
            or ("no_repair", str(folder / "repair")) not in session._absences
        ):
            missing.append("unadjudicated_tail")
        if not _has_layer_git_facts(session, left, head, dirty=dirty, need_ancestor=is_repair):
            missing.append("git_facts")
    elif kind == "recheck_link":
        folder = Path(edge.node_id)
        cpath = str(coords.get("chain_path", ""))
        left, checked_head = coords.get("left"), coords.get("checked_head")
        if not cpath or session._chain_states.get(cpath) is None:
            missing.append("chain_file")
        if str(folder / "recheck.json") not in session._files:
            missing.append("recheck_marker")
        if not _all_members_recorded(session, folder / "reports", "*.json"):
            missing.append("receipt_files")
        reach_key = ("fixed.reachable", repo_abs, "no-replace:rev-list", ("--no-merges", checked_head, f"^{left}"))
        if not (isinstance(left, str) and isinstance(checked_head, str) and reach_key in facts):
            missing.append("git_facts")
    elif kind == "integration_bound":
        attempt_path = coords.get("attempt_path")
        if not coords.get("historical") and (not attempt_path or str(attempt_path) not in session._files):
            missing.append("active_attempt_or_historical")
        head, branch, slug, start = coords.get("head"), coords.get("branch"), coords.get("slug"), coords.get("start")
        deliv_key = ("fixed.delivery_at", repo_abs, "no-replace", head, branch, slug, start)
        if deliv_key not in facts:
            missing.append("frozen_snapshot")
        ref_oids = coords.get("ref_oids") or ()
        if not all(("fixed.commit", repo_abs, "no-replace", oid) in facts for oid in ref_oids):
            missing.append("git_facts")
    elif kind == "redispatch_target":
        folder = Path(edge.node_id)
        left, head, dirty = coords.get("left"), coords.get("head"), bool(coords.get("dirty"))
        if str(folder / "plan.json") not in session._files or str(folder) not in session._dirs:
            missing.append("existing_plan")
        if not _all_members_recorded(session, folder, "shard-*.json"):
            missing.append("existing_shards")
        bnames = session._dir_members.get((str(folder), "boundary-*.json"))
        if bnames is None or (bnames and not all(str(folder / n) in session._files for n in bnames)) or (
            not bnames and ("boundary_packet_absent", str(folder / "boundary-packet.json")) not in session._absences
        ):
            missing.append("existing_boundary_or_absent")
        if not _all_members_recorded(session, folder / "reports", "*.json"):
            missing.append("existing_reports")
        if ("no_repair", str(folder / "repair")) not in session._absences or ("no_next", str(folder / "next")) not in session._absences:
            missing.append("no_successors")
        if ("live.snapshot", repo_abs) not in facts or ("live.delivery", repo_abs) not in facts:
            missing.append("live_preconditions")
        if not _has_layer_git_facts(session, left, head, dirty=dirty):
            missing.append("git_facts")
    return missing


def assert_session_obligations(session: Any) -> None:
    for edge in session._edges:
        missing = missing_for_edge(session, edge)
        if missing:
            raise AssertionError(f"边 {edge.edge_type}({edge.node_id}) 缺少真实取证记录: {missing}")


def build_originals(session: Any, *, head: str, delivery: dict[str, Any] | None) -> OriginalManifest:
    return OriginalManifest(
        head=head,
        delivery=deepcopy(delivery),
        files=tuple(session._files.items()),
        dirs=tuple(session._dirs.items()),
        dir_members=tuple(session._dir_members.items()),
        logs=tuple(session._logs.items()),
        journal_prefixes=tuple(session._journal_prefixes.items()),
        absent_bindings=tuple(sorted(session._absent_bindings)),
        absences=tuple(sorted(session._absences)),
        pointer_states=tuple(session._pointer_states.items()),
        chain_states=tuple(session._chain_states.items()),
        clear_states=tuple(session._clear_states.items()),
        checks=tuple(session._checks),
    )


def require_same_evidence(first: Any, second: Any, *, exact: bool = True, message: str = "审查计划或快照漂移") -> None:
    """比对 A 与 B 两轮独立取证的依赖结构、否定事实、文件/目录/成员/日志/前缀与 Git 事实。"""
    a, b = first.snapshot(), second.snapshot()
    if exact:
        require(json_equal(a, b), message)
        return
    for section in ("facts", "files", "dirs", "dir_members", "logs", "journal_prefixes", "pointer_states", "chain_states", "clear_states"):
        for key, value in b[section].items():
            if key in a[section]:
                require(json_equal(a[section][key], value), message)
    for field_name in ("logs", "journal_prefixes"):
        require(json_equal(a[field_name], b[field_name]) or set(b[field_name].items()) <= set(a[field_name].items()), message)
    for edge in b["edges"]:
        require(edge in a["edges"], message)


def verify_originals(
    repo: Path | str,
    originals: OriginalManifest,
    *,
    pending_summary: tuple[Path, dict[str, Any]] | None = None,
    summary_written: bool = False,
    require_clean: bool = True,
    message: str = "提交前关键原件已变化",
) -> None:
    """在提交/返回前（或写入 pending_summary 后）从真实磁盘与活态 Git 核对原件仍与 Pass B 一致。"""
    from mdf_core.workspace import clear_commits
    from .attempt import identity
    from .evidence import pause_session
    from .history import receipt_digest
    from .materials import fail as materials_fail
    from .prepare import delivery_of
    from .recovery import load as load_journal
    from .recovery_events import replay as replay_journal
    from .worktree import sha

    repo_dir = Path(repo).resolve()
    with pause_session():
        if require_clean:
            require(git_is_clean(repo_dir), message)
        require(sha(repo_dir, "HEAD") == originals.head, message)
        data = delivery_of(repo_dir)
        require(json_equal(identity(repo_dir, data) if data else None, originals.delivery), message)
        for clear_key, expected_clear in originals.clear_states:
            require(clear_commits.load(repo_dir, clear_key) == expected_clear, message)

    summary_path = Path(pending_summary[0]) if pending_summary is not None else None
    summary_body = pending_summary[1] if pending_summary is not None else None
    summary_parent = str(summary_path.parent) if summary_path is not None else None

    # 按 Pass B 真实业务消费次序复核受约束材料，保留结构化业务首错，不依赖文件名排序。
    loaded_journals: dict[str, list[dict]] = {}
    if originals.checks:
        for check in originals.checks:
            meta = dict(check.meta)
            if check.kind == "material_proof":
                target = Path(check.path)
                expected_sha = check.expected
                receipt_raw = meta.get("receipt_path")
                if receipt_raw is not None:
                    rec_file = Path(receipt_raw)
                    rec_state = read_json(rec_file) if rec_file.is_file() else {}
                    listed = {row["head"]: row["sha256"] for row in rec_state.get("proofs", [])}
                    if meta["commit"] not in listed:
                        materials_fail(
                            "材料区间夹带其他文件", left=meta["left"], head=meta["head"], commit=meta["commit"],
                            reason="missing_proof", next_action=meta["missing_next_action"],
                        )
                    expected_sha = listed[meta["commit"]]
                if not target.is_file() or target.is_symlink():
                    materials_fail(
                        "材料区间夹带其他文件", left=meta["left"], head=meta["head"], commit=meta["commit"],
                        reason="missing_proof", next_action=meta["missing_next_action"],
                    )
                body = read_json(target)
                if digest(body) != expected_sha or digest(body) != check.expected:
                    materials_fail(
                        "材料区间夹带其他文件", left=meta["left"], head=meta["head"], commit=meta["commit"],
                        reason="proof_digest", next_action="恢复原 consolidate 证明原件再重验",
                    )
                stamp = meta.get("stamp")
                if stamp is not None:
                    require(file_stamp(target, include_mtime=stamp[4] is not None) == stamp, message)
            elif check.kind == "external_log":
                target = Path(check.path)
                require(target.is_file() and not target.is_symlink()
                        and hashlib.sha256(target.read_bytes()).hexdigest() == check.expected,
                        f"复现日志缺失或变化 {target}，请恢复原件")
            elif check.kind == "journal_prefix":
                prefix_index, prefix_sha = check.expected
                events = loaded_journals.setdefault(check.path, load_journal(Path(check.path)))
                require(len(events) >= prefix_index and digest(events[:prefix_index]) == prefix_sha, "补审绑定变化，请恢复原件")
            elif check.kind == "absent_binding":
                jpath = Path(check.path)
                if not jpath.exists():
                    continue
                events = loaded_journals.setdefault(check.path, load_journal(jpath))
                for i, row in enumerate(events):
                    if row.get("run") != meta["run"]:
                        continue
                    state = replay_journal(events[: i + 1], jpath)
                    window = state["bindings"][meta["run"]]
                    require(state["cases"][window["request"]]["input"]["plan_sha256"] != meta["parent_plan_sha256"],
                            "补审绑定变化，请恢复原件")
            elif check.kind == "receipt_digest":
                expected_last, expected_sha = check.expected
                with pause_session():
                    checksum, found, _ = receipt_digest(Path(check.path))
                require(str(found) == expected_last and checksum == expected_sha, meta["message"])
            elif check.kind == "bound_file":
                target = Path(check.path)
                require(
                    target.is_file() and not target.is_symlink()
                    and hashlib.sha256(target.read_bytes()).hexdigest() == check.expected,
                    meta["message"],
                )
                stamp = meta.get("stamp")
                if stamp is not None:
                    require(file_stamp(target, include_mtime=stamp[4] is not None) == stamp, message)
    else:
        for (raw_log, _, _), expected_hash in originals.logs:
            target = Path(raw_log)
            require(target.is_file() and not target.is_symlink() and hashlib.sha256(target.read_bytes()).hexdigest() == expected_hash,
                    f"复现日志缺失或变化 {target}，请恢复原件")

        for (raw_journal, _, _), (prefix_index, prefix_sha) in originals.journal_prefixes:
            events = loaded_journals.setdefault(raw_journal, load_journal(Path(raw_journal)))
            require(len(events) >= prefix_index and digest(events[:prefix_index]) == prefix_sha, "补审绑定变化，请恢复原件")

        for raw_journal, run, parent_sha in originals.absent_bindings:
            jpath = Path(raw_journal)
            if not jpath.exists():
                continue
            events = loaded_journals.setdefault(raw_journal, load_journal(jpath))
            for i, row in enumerate(events):
                if row.get("run") != run:
                    continue
                state = replay_journal(events[: i + 1], jpath)
                window = state["bindings"][run]
                require(state["cases"][window["request"]]["input"]["plan_sha256"] != parent_sha, "补审绑定变化，请恢复原件")

    for raw_path, expected in (*originals.pointer_states, *originals.chain_states):
        target = Path(raw_path)
        require(not target.is_symlink(), message)
        if expected is None:
            require(not target.exists(), message)
        else:
            require(file_stamp(target, include_mtime=expected[4] is not None) == expected, message)

    for raw_path, expected in originals.files:
        require(file_stamp(Path(raw_path), include_mtime=expected[4] is not None) == expected, message)

    for raw_path, expected in originals.dirs:
        target = Path(raw_path)
        require(not target.is_symlink() and target.is_dir(), message)
        info = target.lstat()
        require((info.st_dev, info.st_ino) == (expected[0], expected[1]), message)
        if expected[2] is not None and not (summary_written and summary_parent is not None and raw_path == summary_parent):
            require(info.st_mtime_ns == expected[2], message)

    for (raw_dir, pattern), expected_names in originals.dir_members:
        folder = Path(raw_dir)
        require(not folder.is_symlink() and folder.is_dir(), message)
        entries = list(folder.glob(pattern))
        require(not any(p.is_symlink() for p in entries), message)
        actual_names = tuple(sorted(p.name for p in entries))
        if summary_written and summary_path is not None and raw_dir == summary_parent and pattern == "*.json":
            require(actual_names == tuple(sorted((*expected_names, summary_path.name))), message)
            require(not summary_path.is_symlink() and summary_path.is_file() and json_equal(read_json(summary_path), summary_body), message)
        else:
            require(actual_names == expected_names, message)

    for kind, raw_target in originals.absences:
        if summary_written and summary_path is not None and kind == "file_absent" and raw_target == str(summary_path):
            continue
        target = Path(raw_target)
        require(not target.is_symlink() and not target.exists(), message)
