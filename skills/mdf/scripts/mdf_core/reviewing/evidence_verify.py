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

EDGE_OBLIGATIONS: dict[str, tuple[str, ...]] = {
    "entry": ("live_head", "live_clean_or_snapshot", "live_delivery", "git_attributes"),
    "full_root": ("plan_file", "shard_files", "receipt_files", "adjudications_or_absent", "git_facts"),
    "recheck_link": ("chain_file", "recheck_marker", "receipt_files", "git_facts"),
    "repair": ("direct_parent", "plan_file", "shard_files", "receipt_files", "repair_window"),
    "recovery_binding": ("journal_prefix", "external_log", "parent_stamp", "window_commits"),
    "preserved_switch": ("stop_proof", "archive_inventory", "switch_rule_diff", "preserved_chain"),
    "integration_bound": ("active_attempt_or_historical", "frozen_snapshot", "git_facts"),
    "redispatch_target": (
        "existing_plan", "existing_shards", "existing_boundary_or_absent",
        "existing_reports", "no_successors", "live_preconditions",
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


def file_stamp(target: Path, *, include_mtime: bool = True) -> tuple[int, int, int, int | None, str]:
    try:
        info = target.lstat()
    except OSError as exc:
        raise MDFError(f"无法读取记录: {target.name}", code="invalid_delivery") from exc
    require(not stat.S_ISLNK(info.st_mode) and stat.S_ISREG(info.st_mode), f"{target} 不是普通文件")
    try:
        raw_hash = hashlib.sha256(target.read_bytes()).hexdigest()
    except OSError as exc:
        raise MDFError(f"无法读取记录: {target.name}", code="invalid_delivery") from exc
    return (info.st_dev, info.st_ino, info.st_mode, info.st_mtime_ns if include_mtime else None, raw_hash)


@dataclass(frozen=True)
class EdgeCheck:
    edge_type: str
    node_id: str
    parent_id: str | None
    coords: tuple[tuple[str, Any], ...] = ()


@dataclass(frozen=True)
class OriginalManifest:
    """由 Pass B 导出的不可变关键原件清单，供提交前锁内复核，不暴露会话对象。"""
    head: str
    delivery: dict[str, Any] | None
    files: tuple[tuple[str, tuple[int, int, int, int | None, str]], ...]
    dirs: tuple[tuple[str, tuple[int, int, int | None]], ...]
    dir_members: tuple[tuple[tuple[str, str], tuple[str, ...]], ...]
    logs: tuple[tuple[tuple[str, str, str], str], ...]
    journal_prefixes: tuple[tuple[tuple[str, str, str], tuple[int, str]], ...]
    absent_bindings: tuple[tuple[str, str, str], ...]
    absences: tuple[tuple[str, str], ...]
    pointer_states: tuple[tuple[str, tuple[int, int, int, int | None, str] | None], ...] = ()
    chain_states: tuple[tuple[str, tuple[int, int, int, int | None, str] | None], ...] = ()


def _has_fact_prefix(session: Any, prefix: str) -> bool:
    return any(k[0].startswith(prefix) for k in session._facts)


def _all_members_recorded(session: Any, folder: Path, pattern: str) -> bool:
    names = session._dir_members.get((str(folder), pattern))
    return names is not None and all(str(folder / name) in session._files for name in names)


def missing_for_edge(session: Any, edge: EdgeCheck) -> list[str]:
    """核对本轮该节点实际落表的文件、成员、日志、前缀、缺席与 Git 读取，绝不接受空声明。"""
    coords = dict(edge.coords)
    kind = edge.edge_type
    missing: list[str] = []
    if kind == "entry":
        attrs = str(git_common_dir(session.repo) / "info" / "attributes")
        if not any(k[:2] == ("live.head", session.repo_abs) for k in session._facts):
            missing.append("live_head")
        if ("live.clean", session.repo_abs) not in session._facts and ("live.snapshot", session.repo_abs) not in session._facts:
            missing.append("live_clean_or_snapshot")
        deliv = session._facts.get(("live.delivery", session.repo_abs))
        if deliv is None or (deliv.present and not any(k[:2] == ("live.identity", session.repo_abs) for k in session._facts)):
            missing.append("live_delivery")
        if attrs not in session._files and ("git_attributes_absent", attrs) not in session._absences:
            missing.append("git_attributes")
    elif kind in ("full_root", "repair"):
        folder = Path(edge.node_id)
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
            if not _has_fact_prefix(session, "fixed."):
                missing.append("git_facts")
        elif not (_has_fact_prefix(session, "fixed.changed_paths") or _has_fact_prefix(session, "fixed.commits_between")):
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
        if not (_has_fact_prefix(session, "fixed.commits_between") and _has_fact_prefix(session, "fixed.delta")):
            missing.append("window_commits")
    elif kind == "preserved_switch":
        source = Path(edge.node_id)
        stop_file = str(coords.get("stop_file", ""))
        if not stop_file or stop_file not in session._files:
            missing.append("stop_proof")
        if str(source) not in session._dirs or str(source / "plan.json") not in session._files:
            missing.append("archive_inventory")
        if not (_has_fact_prefix(session, "fixed.ordinary_changes") or _has_fact_prefix(session, "fixed.policy_file")):
            missing.append("switch_rule_diff")
        if (str(source / "reports"), "*.json") not in session._dir_members or not any(k == "no_repair" for k, _ in session._absences):
            missing.append("preserved_chain")
    elif kind == "recheck_link":
        folder = Path(edge.node_id)
        if not any(stamp is not None for stamp in session._chain_states.values()):
            missing.append("chain_file")
        if str(folder / "recheck.json") not in session._files:
            missing.append("recheck_marker")
        if (str(folder / "reports"), "*.json") not in session._dir_members:
            missing.append("receipt_files")
        if not _has_fact_prefix(session, "fixed."):
            missing.append("git_facts")
    elif kind == "integration_bound":
        has_attempt = any("integration_bound" in cs for key, cs in session._consumers.items() if key[0] == "file")
        if not coords.get("historical") and not has_attempt:
            missing.append("active_attempt_or_historical")
        if not _has_fact_prefix(session, "fixed.delivery_at"):
            missing.append("frozen_snapshot")
        if not _has_fact_prefix(session, "fixed."):
            missing.append("git_facts")
    elif kind == "redispatch_target":
        folder = Path(edge.node_id)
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
        if ("live.snapshot", session.repo_abs) not in session._facts or ("live.delivery", session.repo_abs) not in session._facts:
            missing.append("live_preconditions")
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
        files=tuple(sorted(session._files.items())),
        dirs=tuple(sorted(session._dirs.items())),
        dir_members=tuple(sorted(session._dir_members.items())),
        logs=tuple(sorted(session._logs.items())),
        journal_prefixes=tuple(sorted(session._journal_prefixes.items())),
        absent_bindings=tuple(sorted(session._absent_bindings)),
        absences=tuple(sorted(session._absences)),
        pointer_states=tuple(sorted(session._pointer_states.items())),
        chain_states=tuple(sorted(session._chain_states.items())),
    )


def require_same_evidence(first: Any, second: Any, *, exact: bool = True, message: str = "审查计划或快照漂移") -> None:
    """比对 A 与 B 两轮独立取证的依赖结构、否定事实、文件/目录/成员/日志/前缀与 Git 事实。"""
    a, b = first.snapshot(), second.snapshot()
    if exact:
        require(json_equal(a, b), message)
        return
    for section in ("facts", "files", "dirs", "dir_members", "logs", "journal_prefixes", "pointer_states", "chain_states"):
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
    message: str = "提交前关键原件已变化",
) -> None:
    """在提交前（或写入 pending_summary 后）核对真实磁盘与活态 Git 仍与 Pass B 一致。"""
    from .attempt import identity
    from .evidence import pause_session
    from .prepare import delivery_of
    from .recovery import load as load_journal
    from .recovery_events import replay as replay_journal
    from .worktree import sha

    repo_dir = Path(repo).resolve()
    with pause_session():
        require(git_is_clean(repo_dir) and sha(repo_dir, "HEAD") == originals.head, message)
        data = delivery_of(repo_dir)
        require(json_equal(identity(repo_dir, data) if data else None, originals.delivery), message)

    summary_path = Path(pending_summary[0]) if pending_summary is not None else None
    summary_body = pending_summary[1] if pending_summary is not None else None
    summary_parent = str(summary_path.parent) if summary_path is not None else None

    for raw_path, expected in (*originals.pointer_states, *originals.chain_states):
        target = Path(raw_path)
        require(not target.is_symlink(), message)
        if expected is None:
            require(not target.exists(), message)
        else:
            require(file_stamp(target, include_mtime=expected[3] is not None) == expected, message)

    for raw_path, expected in originals.files:
        require(file_stamp(Path(raw_path), include_mtime=expected[3] is not None) == expected, message)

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

    for (raw_log, _, _), expected_hash in originals.logs:
        target = Path(raw_log)
        require(target.is_file() and not target.is_symlink() and hashlib.sha256(target.read_bytes()).hexdigest() == expected_hash,
                f"复现日志缺失或变化 {target}，请恢复原件")

    loaded_journals: dict[str, list[dict]] = {}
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
