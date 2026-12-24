"""单次观察阶段（A/B）的独立取证会话与视图隔离事实表。"""
from __future__ import annotations

from collections import defaultdict
from collections.abc import Callable, Iterable
from contextlib import contextmanager
from contextvars import ContextVar
from copy import deepcopy
from dataclasses import dataclass
import hashlib
import os
from pathlib import Path
import re
from typing import Any

from mdf_core.foundation.errors import MDFError
from mdf_core.lifecycle.delivery_state import digest, read_json
from mdf_core.workspace.gitutil import ReviewEnvironment, git_common_dir, review_object_reads
from .evidence_verify import (
    EDGE_OBLIGATIONS,
    EdgeCheck,
    FileStamp,
    OriginalCheck,
    OriginalManifest,
    assert_session_obligations,
    build_originals,
    file_stamp,
    file_stat_key,
    json_equal,
    require,
    require_same_evidence,
    verify_originals,
)

__all__ = [
    "EDGE_OBLIGATIONS", "EdgeCheck", "EvidenceSession", "FactRecord", "OriginalCheck", "OriginalManifest",
    "current_session", "is_oid", "json_equal", "pause_session", "read_recorded_json",
    "require_same_evidence", "validate_before_stamps", "verify_originals",
]

_OID_RE = re.compile(r"^(?:[0-9a-f]{40}|[0-9a-f]{64})$")
_SESSION: ContextVar[EvidenceSession | None] = ContextVar("review_evidence_session", default=None)


def is_oid(value: Any) -> bool:
    return isinstance(value, str) and bool(_OID_RE.fullmatch(value))


@contextmanager
def validate_before_stamps(session: EvidenceSession | None):
    """先核本次读取的业务值。业务通过后仍须核对每个原件的完整指纹。"""
    if session is None:
        yield None
        return
    pending = []
    yield pending
    for target, stamp, consumer in pending:
        session._record_stamp(target, stamp, consumer)


def read_recorded_json(path: Path, session: EvidenceSession | None, *, consumer: str, include_mtime: bool = True,
                       pending_stamps: list[tuple[Path, FileStamp, str]] | None = None) -> dict:
    """同一次业务读取用同一份原始字节解析和登记指纹，后续检查仍独立打开原件。"""
    target = Path(path)
    require(not target.is_symlink(), f"{target} 不得为 symlink")
    if session is None:
        return read_json(target)
    try:
        before = target.lstat()
        raw = target.read_bytes()
    except OSError as exc:
        raise MDFError(f"无法读取记录: {target.name}", code="invalid_delivery") from exc
    value = read_json(target, raw=raw)
    meta = file_stat_key(target, include_mtime=include_mtime)
    require(meta == (before.st_dev, before.st_ino, before.st_mode, len(raw), before.st_mtime_ns if include_mtime else None)
            and before.st_size == len(raw), f"{target} 观察期间内容或属性发生变化")
    stamp = (*meta, hashlib.sha256(raw).hexdigest())
    if pending_stamps is not None and str(target) in session._files:
        pending_stamps.append((target, stamp, consumer))
    else:
        session._record_stamp(target, stamp, consumer)
    return value


@dataclass(frozen=True)
class FactRecord:
    key: tuple[Any, ...]
    source: str
    view: str
    phase: str
    seq: int
    value_digest: str
    present: bool = True
    consumers: tuple[str, ...] = ()


def current_session(repo: Path | str | None = None) -> EvidenceSession | None:
    session = _SESSION.get()
    if session is None or not session.env_snapshot.matches():
        return None
    if repo is not None and os.path.abspath(repo) != session.repo_abs:
        return None
    return session


@contextmanager
def pause_session():
    """在独立二次确认或原件复核路径中暂时隔离外层会话，防止复用到外层事实。"""
    token = _SESSION.set(None)
    try:
        yield
    finally:
        _SESSION.reset(token)


class EvidenceSession:
    """严格限定在单次 CLI 单轮观察（A 或 B）内的独立取证表。严禁跨轮或跨锁复用。"""

    def __init__(self, repo: Path | str, *, phase: str = "A", two_pass: bool = True, staging_parent: Path | None = None,
                 entry_reads: bool = False) -> None:
        self.repo = Path(repo).resolve()
        self.repo_abs = os.path.abspath(self.repo)
        self.phase = phase
        self.two_pass = two_pass
        self._entry_reads = entry_reads
        self._staging_parent = str(Path(staging_parent).resolve()) if staging_parent is not None else None
        self.env_snapshot = ReviewEnvironment()
        self._token = None
        self._reads_cm = None
        self._seq = 0
        self._facts: dict[tuple[Any, ...], FactRecord] = {}
        self._values: dict[tuple[Any, ...], Any] = {}
        self._consumers: dict[tuple[Any, ...], set[str]] = defaultdict(set)
        self._files: dict[str, FileStamp] = {}
        self._dirs: dict[str, tuple[int, int, int | None]] = {}
        self._dir_members: dict[tuple[str, str], tuple[str, ...]] = {}
        self._logs: dict[tuple[str, str, str], str] = {}
        self.journals: dict[Path, Any] = {}
        self.merge_links: dict[str, tuple[str, dict, dict | None]] = {}
        self.merge_candidates: dict[str, tuple[tuple[str, dict], ...]] = {}
        self._journal_prefixes: dict[tuple[str, str, str], tuple[int, str]] = {}
        self._absent_bindings: set[tuple[str, str, str]] = set()
        self._absences: set[tuple[str, str]] = set()
        self._edges: list[EdgeCheck] = []
        self._nodes: dict[tuple[Any, ...], Any] = {}
        self._diff_tree_default: dict[str, dict[str, Any]] = {}
        self._diff_tree_explicit: dict[str, dict[str, Any]] = {}
        self._pointer_states: dict[str, FileStamp | None] = {}
        self._chain_states: dict[str, FileStamp | None] = {}
        self._clear_states: dict[str, str | None] = {}
        self._checks: list[OriginalCheck] = []

    def __enter__(self) -> EvidenceSession:
        self._reads_cm = review_object_reads(fresh=not self._entry_reads)
        self._reads_cm.__enter__()
        self._token = _SESSION.set(self)
        return self

    def __exit__(self, exc_type, exc, tb) -> None:
        if self._token is not None:
            _SESSION.reset(self._token)
            self._token = None
        if self._reads_cm is not None:
            self._reads_cm.__exit__(exc_type, exc, tb)
            self._reads_cm = None

    def invalidate_live(self) -> None:
        """在可见写入或重检点清空活态、文件系统、节点、边与缺席读数。"""
        for key in [k for k in self._values if k[0].startswith("live.")]:
            self._values.pop(key, None)
            self._facts.pop(key, None)
        for store in (self._files, self._dirs, self._dir_members, self._logs, self.journals, self.merge_links, self.merge_candidates, self._journal_prefixes,
                      self._absent_bindings, self._absences, self._nodes, self._edges,
                      self._pointer_states, self._chain_states, self._clear_states, self._checks):
            store.clear()

    def _digest_value(self, value: Any) -> str:
        try:
            return digest(value)
        except TypeError:
            return hashlib.sha256(repr(value).encode("utf-8", errors="replace")).hexdigest()

    def _store(self, key: tuple[Any, ...], source: str, view: str, value: Any, *, present: bool = True,
               consumer: str | None = None, digest_override: str | None = None) -> Any:
        if consumer:
            self._consumers[key].add(consumer)
        self._seq += 1
        self._values[key] = value
        self._facts[key] = FactRecord(
            key=key, source=source, view=view, phase=self.phase, seq=self._seq,
            value_digest=digest_override if digest_override is not None else self._digest_value(value),
            present=present, consumers=tuple(sorted(self._consumers[key])),
        )
        return value

    def _get(self, key: tuple[Any, ...], source: str, view: str, loader: Callable[[], Any], *,
             consumer: str | None = None, copy_fn: Callable[[Any], Any] | None = None,
             digest_fn: Callable[[Any], str] | None = None, present_fn: Callable[[Any], bool] | None = None,
             cache_if: Callable[[Any], bool] | None = None) -> Any:
        if key in self._values:
            if consumer:
                self._consumers[key].add(consumer)
                prior = self._facts[key]
                self._facts[key] = FactRecord(
                    prior.key, prior.source, prior.view, prior.phase, prior.seq,
                    prior.value_digest, prior.present, tuple(sorted(self._consumers[key])),
                )
            cached = self._values[key]
            return copy_fn(cached) if copy_fn is not None else cached
        value = loader()
        if cache_if is None or cache_if(value):
            self._store(
                key, source, view, value,
                present=True if present_fn is None else present_fn(value),
                consumer=consumer,
                digest_override=digest_fn(value) if digest_fn is not None else None,
            )
        return copy_fn(value) if copy_fn is not None else value

    def _fixed(self, key: tuple[Any, ...], view: str, loader: Callable[[], Any], *, oids: Iterable[str],
               consumer: str, source: str = "git", copy_fn=None, digest_fn=None, present_fn=None, cache_if=None) -> Any:
        if not all(is_oid(oid) for oid in oids):
            return loader()
        return self._get(key, source, view, loader, consumer=consumer, copy_fn=copy_fn,
                         digest_fn=digest_fn, present_fn=present_fn, cache_if=cache_if)

    # --- 活态读取（仅同轮共享，严禁跨 A/B） ---

    def live_locate(self, loader: Callable[[], tuple[Path, dict]], *, consumer: str = "entry") -> tuple[Path, dict]:
        return self._get(("live.locate", self.repo_abs), "git+fs", "live", loader, consumer=consumer,
                         copy_fn=lambda p: (p[0], deepcopy(p[1])), digest_fn=lambda p: digest([str(p[0]), p[1]]))

    def live_delivery(self, loader: Callable[[], dict | None], *, consumer: str = "entry") -> dict | None:
        return self._get(("live.delivery", self.repo_abs), "git+fs", "live", loader, consumer=consumer,
                         copy_fn=deepcopy, present_fn=lambda v: v is not None)

    def live_identity(self, data: dict, loader: Callable[[], dict], *, consumer: str = "entry") -> dict:
        key = ("live.identity", self.repo_abs, data["branch"], data["slug"], data["start_commit"])
        return self._get(key, "git", "live:no-replace", loader, consumer=consumer, copy_fn=dict)

    def live_branch(self, loader: Callable[[], str], *, consumer: str = "overhead") -> str:
        return self._get(("live.branch", self.repo_abs), "git", "live:replace", loader, consumer=consumer)

    def live_head(self, view: str, loader: Callable[[], str], *, consumer: str = "entry") -> str:
        return self._get(("live.head", self.repo_abs, view), "git", f"live:{view}", loader, consumer=consumer)

    def live_clean(self, loader: Callable[[], bool], *, consumer: str = "entry") -> bool:
        return self._get(("live.clean", self.repo_abs), "git", "live:no-optional-locks", loader, consumer=consumer)

    def live_snapshot(self, loader: Callable[[], str], *, consumer: str = "entry") -> str:
        return self._get(("live.snapshot", self.repo_abs), "git+fs", "live:no-optional-locks", loader, consumer=consumer)

    def live_clear(self, clear_key: str, loader: Callable[[], str | None], *, consumer: str = "entry") -> str | None:
        value = self._get(("live.clear", self.repo_abs, clear_key), "git+fs", "live:no-replace", loader,
                          consumer=consumer, present_fn=lambda v: v is not None)
        prior = self._clear_states.get(clear_key, ... )
        require(prior is ... or prior == value, f"{clear_key} clear 观察期间发生变化")
        self._clear_states[clear_key] = value
        return value

    # --- 文件、目录、精确成员、外部日志、journal 前缀与否定事实 ---

    def record_file(self, path: Path, *, consumer: str, include_mtime: bool = True) -> FileStamp:
        target = Path(path)
        return self._record_stamp(target, file_stamp(target, include_mtime=include_mtime), consumer)

    def _record_stamp(self, target: Path, stamp: FileStamp, consumer: str) -> FileStamp:
        resolved = str(target)
        prior = self._files.get(resolved)
        require(prior is None or prior == stamp, f"{target} 观察期间内容或属性发生变化")
        self._files[resolved] = stamp
        self._consumers[("file", resolved)].add(consumer)
        return stamp

    def record_dir_identity(self, path: Path, *, consumer: str, include_mtime: bool = True) -> tuple[int, int, int | None] | None:
        target = Path(path)
        require(not target.is_symlink(), f"{target} 不得为 symlink")
        if not target.exists():
            self.record_absence("dir_absent", str(target), consumer=consumer)
            return None
        require(target.is_dir(), f"{target} 须为真实目录")
        info = target.lstat()
        resolved = str(target)
        track_mtime = include_mtime and resolved != self._staging_parent
        ident = (info.st_dev, info.st_ino, info.st_mtime_ns if track_mtime else None)
        prior = self._dirs.get(resolved)
        if prior is not None:
            require(prior[0] == ident[0] and prior[1] == ident[1], f"{target} 目录身份发生变化")
            if prior[2] is not None and ident[2] is not None:
                require(prior[2] == ident[2], f"{target} 目录身份发生变化")
            ident = (ident[0], ident[1], prior[2] if prior[2] is not None else ident[2])
        self._dirs[resolved] = ident
        self._consumers[("dir", resolved)].add(consumer)
        return ident

    def record_dir_members(self, path: Path, pattern: str, names: Iterable[str], *, consumer: str, include_mtime: bool = True) -> tuple[str, ...]:
        target = Path(path)
        self.record_dir_identity(target, consumer=consumer, include_mtime=include_mtime)
        ordered = tuple(sorted(names))
        key = (str(target), pattern)
        prior = self._dir_members.get(key)
        require(prior is None or prior == ordered, f"{target} 目录成员集合发生变化")
        self._dir_members[key] = ordered
        self._consumers[("dir_members", *key)].add(consumer)
        return ordered

    def record_git_attributes(self, *, consumer: str = "git_facts") -> None:
        attrs = git_common_dir(self.repo) / "info" / "attributes"
        require(not attrs.is_symlink(), f"{attrs} 不得为 symlink")
        if attrs.exists():
            self.record_file(attrs, consumer=consumer)
        else:
            self.record_absence("git_attributes_absent", str(attrs), consumer=consumer)

    def set_pointer_state(self, path: Path, stamp: FileStamp | None) -> None:
        key = str(path)
        require(key not in self._pointer_states or self._pointer_states[key] == stamp, "完整交付指针已失效")
        self._pointer_states[key] = stamp

    def set_chain_state(self, path: Path, stamp: FileStamp | None) -> None:
        key = str(path)
        require(key not in self._chain_states or self._chain_states[key] == stamp, "Recheck 链接摘要不符")
        self._chain_states[key] = stamp

    def _record_check(self, item: OriginalCheck) -> None:
        if item not in self._checks:
            self._checks.append(item)

    def record_external_log(self, path: Path, expected_sha256: str, *, parent_plan_sha256: str = "", run: str = "", consumer: str = "recovery_binding") -> str:
        target = Path(path)
        require(target.is_file() and not target.is_symlink() and hashlib.sha256(target.read_bytes()).hexdigest() == expected_sha256,
                f"复现日志缺失或变化 {target}，请恢复原件")
        key = (str(target), parent_plan_sha256, run)
        self._logs[key] = expected_sha256
        self._consumers[("log", *key)].add(consumer)
        self._record_check(OriginalCheck("external_log", str(target), expected_sha256, (("parent_plan_sha256", parent_plan_sha256), ("run", run))))
        return expected_sha256

    def record_journal_prefix(self, path: Path, run: str, parent_plan_sha256: str, prefix_index: int, prefix_sha256: str, *, consumer: str = "recovery_binding") -> None:
        key = (str(path), run, parent_plan_sha256)
        value = (prefix_index, prefix_sha256)
        prior = self._journal_prefixes.get(key)
        require(prior is None or prior == value, "补审绑定变化，请恢复原件")
        self._journal_prefixes[key] = value
        self._consumers[("journal_prefix", *key)].add(consumer)
        self._record_check(OriginalCheck("journal_prefix", str(path), value, (("run", run), ("parent_plan_sha256", parent_plan_sha256))))

    def record_absent_binding(self, path: Path, run: str, parent_plan_sha256: str, *, consumer: str = "recovery_binding") -> None:
        item = (str(path), run, parent_plan_sha256)
        self._absent_bindings.add(item)
        self._consumers[("absent_binding", *item)].add(consumer)
        self._record_check(OriginalCheck("absent_binding", str(path), None, (("run", run), ("parent_plan_sha256", parent_plan_sha256))))

    def record_material_proof(
        self,
        path: Path,
        expected_sha256: str,
        *,
        left: str,
        head: str,
        commit: str,
        missing_next_action: str,
        receipt_path: str | None = None,
        stamp: FileStamp | None = None,
        consumer: str = "material_proof",
    ) -> None:
        self._consumers[("material_proof", str(path), commit)].add(consumer)
        self._record_check(OriginalCheck(
            "material_proof",
            str(path),
            expected_sha256,
            (
                ("left", left),
                ("head", head),
                ("commit", commit),
                ("missing_next_action", missing_next_action),
                ("receipt_path", receipt_path),
                ("stamp", stamp),
            ),
        ))

    def record_receipt_check(
        self,
        root: Path,
        *,
        expected_last: str,
        expected_sha256: str,
        message: str,
        consumer: str = "receipt_files",
    ) -> None:
        self._consumers[("receipt_digest", str(root))].add(consumer)
        self._record_check(OriginalCheck(
            "receipt_digest",
            str(root),
            (str(expected_last), expected_sha256),
            (("message", message),),
        ))

    def record_bound_file(
        self,
        path: Path,
        *,
        expected_sha256: str,
        message: str,
        stamp: FileStamp | None = None,
        consumer: str = "bound_file",
    ) -> None:
        self._consumers[("bound_file", str(path))].add(consumer)
        self._record_check(OriginalCheck(
            "bound_file",
            str(path),
            expected_sha256,
            (("message", message), ("stamp", stamp)),
        ))

    def record_absence(self, kind: str, target: str, *, consumer: str) -> None:
        self._absences.add((kind, target))
        self._consumers[("absence", kind, target)].add(consumer)

    def record_edge(self, edge_type: str, node_id: str, parent_id: str | None = None, **coords: Any) -> EdgeCheck:
        entry = EdgeCheck(edge_type=edge_type, node_id=node_id, parent_id=parent_id, coords=tuple(sorted(coords.items())))
        self._edges.append(entry)
        return entry

    def assert_obligations(self) -> None:
        assert_session_obligations(self)

    def stat_drifted_files(self, folder: Path) -> list[str]:
        """仅对单层直接受影响文件做 O(1) lstat 元数据探测，零字节重读，避免前缀平方读取。"""
        base = str(folder)
        prefix = base + os.sep
        child_prefix = str(folder / "repair") + os.sep
        next_prefix = str(folder / "next") + os.sep
        drifted: list[str] = []
        for raw_path, expected in self._files.items():
            if not (raw_path.startswith(prefix) and not raw_path.startswith(child_prefix) and not raw_path.startswith(next_prefix)):
                continue
            try:
                actual = file_stat_key(Path(raw_path), include_mtime=expected[4] is not None)
            except MDFError:
                drifted.append(raw_path)
                continue
            if actual != expected[:5]:
                drifted.append(raw_path)
        return drifted

    # --- 固定 OID Git 事实（视图严格分离） ---

    def commit_oid(self, ref: str, view: str, loader: Callable[[], str], *, consumer: str = "git") -> str:
        if ref == "HEAD":
            return self.live_head(view, loader, consumer=consumer)
        return self._fixed(("fixed.commit", self.repo_abs, view, ref), view, loader, oids=(ref,), consumer=consumer)

    def is_ancestor(self, older: str, newer: str, view: str, loader: Callable[[], tuple[int, str]], *, consumer: str = "git") -> bool:
        if not (is_oid(older) and is_oid(newer)):
            return loader()[0] == 0
        key = ("fixed.ancestor", self.repo_abs, view, older, newer)
        if key in self._values:
            self._consumers[key].add(consumer)
            return self._values[key]
        rc, stderr = loader()
        result = rc == 0
        if rc in (0, 1) and not stderr:
            self._store(key, "git", view, result, consumer=consumer)
        return result

    def policy_file(self, ref: str, path: str, *, replace: bool, check: bool, loader: Callable[[], tuple[bool, str | None] | None], consumer: str = "rules"):
        view = f"{'replace' if replace else 'no-replace'}:check={int(check)}"
        return self._fixed(("fixed.policy_file", self.repo_abs, view, ref, path), view, loader, oids=(ref,), consumer=consumer,
                           present_fn=lambda item: item is not None, cache_if=lambda item: item is None or (item[0] and item[1] is not None))

    def _cached_manifest(self, ref: str, consumer: str) -> str | None:
        for flag in (1, 0):
            key = ("fixed.policy_file", self.repo_abs, f"replace:check={flag}", ref, ".mdf/manifest.yaml")
            item = self._values.get(key)
            if item is not None and item[0] and item[1] is not None:
                self._consumers[key].add(consumer)
                return item[1]
        return None

    def manifest_show(self, ref: str, loader: Callable[[], str], *, consumer: str = "rules") -> str:
        if not is_oid(ref):
            return loader()
        hit = self._cached_manifest(ref, consumer)
        if hit is not None:
            return hit
        opt_key = ("fixed.manifest_show_opt", self.repo_abs, "replace", ref)
        if isinstance(self._values.get(opt_key), str):
            self._consumers[opt_key].add(consumer)
            return self._values[opt_key]
        return self._get(("fixed.manifest_show", self.repo_abs, "replace", ref), "git", "replace", loader, consumer=consumer)

    def manifest_show_optional(self, ref: str, loader: Callable[[], str | None], *, consumer: str = "rules") -> str | None:
        if not is_oid(ref):
            return loader()
        hit = self._cached_manifest(ref, consumer)
        if hit is not None:
            return hit
        mkey = ("fixed.manifest_show", self.repo_abs, "replace", ref)
        if mkey in self._values:
            self._consumers[mkey].add(consumer)
            return self._values[mkey]
        return self._get(("fixed.manifest_show_opt", self.repo_abs, "replace", ref), "git", "replace", loader,
                         consumer=consumer, present_fn=lambda v: v is not None)

    def tree_entry(self, ref: str, path: str, loader: Callable[[], str], *, consumer: str = "rules") -> str:
        return self._fixed(("fixed.tree_entry", self.repo_abs, "replace", ref, path), "replace", loader, oids=(ref,), consumer=consumer, present_fn=bool)

    def rule_at_tree(self, ref: str, stage: str, path: str, loader: Callable[[], dict], *, consumer: str = "rules") -> dict:
        return self._fixed(("fixed.rule_at_tree", self.repo_abs, "replace", ref, stage, path), "replace", loader, oids=(ref,), consumer=consumer, copy_fn=dict)

    def modules_show(self, ref: str, loader: Callable[[], str], *, consumer: str = "rules") -> str:
        if not is_oid(ref):
            return loader()
        pkey = ("fixed.policy_file", self.repo_abs, "no-replace:check=1", ref, ".mdf/modules.yaml")
        item = self._values.get(pkey)
        if item is not None and item[0] and item[1] is not None:
            self._consumers[pkey].add(consumer)
            return item[1]
        return self._get(("fixed.modules_show", self.repo_abs, "no-replace", ref), "git", "no-replace", loader, consumer=consumer)

    def source_modules(self, ref: str, loader: Callable[[], tuple[Any, str]], *, consumer: str = "rules") -> tuple[Any, str]:
        return self._fixed(("fixed.source_modules", self.repo_abs, "no-replace", ref), "no-replace", loader, oids=(ref,),
                           consumer=consumer, digest_fn=lambda pair: digest(pair[1]))

    def delivery_at(self, ref: str, data: dict, loader: Callable[[], tuple[str, dict]], *, consumer: str = "delivery") -> tuple[str, dict]:
        key = ("fixed.delivery_at", self.repo_abs, "no-replace", ref, data["branch"], data["slug"], data["start_commit"])
        return self._fixed(key, "no-replace", loader, oids=(ref,), consumer=consumer, copy_fn=lambda p: (p[0], deepcopy(p[1])))

    def tree_rlz(self, ref: str, loader: Callable[[], dict], *, consumer: str = "capacity") -> dict:
        return self._fixed(("fixed.tree_rlz", self.repo_abs, "no-replace", ref), "no-replace", loader, oids=(ref,), consumer=consumer, copy_fn=deepcopy)

    def tree_full(self, ref: str, loader: Callable[[], dict[str, str]], *, consumer: str = "measure") -> dict[str, str]:
        # measure 已确认 repo 为根。原始全树的 -rlz 比 -r -z --full-tree 多 size 列。
        tree_key = ("fixed.tree_rlz", self.repo_abs, "no-replace", ref)

        def files():
            if tree_key not in self._values:
                return loader()
            self._consumers[tree_key].add(consumer)
            return {path: row["oid"] for path, row in self._values[tree_key].items() if row["mode"] in ("100644", "100755")}

        return self._fixed(("fixed.tree_full", self.repo_abs, "no-replace", ref), "no-replace", files, oids=(ref,), consumer=consumer, copy_fn=dict)

    def blob_text(self, ref: str, path: str, loader: Callable[[], str], *, consumer: str = "measure") -> str:
        return self._fixed(("fixed.blob_text", self.repo_abs, "no-replace", ref, path), "no-replace", loader, oids=(ref,), consumer=consumer)

    def blob_line_counts(self, ref: str, oids: tuple[str, ...], loader: Callable[[], dict[str, int]], *, consumer: str = "measure") -> dict[str, int]:
        return self._fixed(("fixed.blob_line_counts", self.repo_abs, "no-replace:batch", ref, oids), "no-replace:batch", loader,
                           oids=(ref, *oids), consumer=consumer, copy_fn=dict)

    def changed_paths(self, left: str, head: str, loader: Callable[[], set[str]], *, consumer: str = "diff") -> set[str]:
        return self._fixed(("fixed.changed_paths", self.repo_abs, "no-replace:diff", left, head), "no-replace:diff", loader,
                           oids=(left, head), consumer=consumer, copy_fn=set, digest_fn=lambda s: digest(sorted(s)))

    def changes_net(self, left: str, head: str, loader: Callable[[], dict], *, consumer: str = "recheck") -> dict:
        return self._fixed(("fixed.changes_net", self.repo_abs, "no-replace:raw", left, head), "no-replace:raw", loader,
                           oids=(left, head), consumer=consumer, copy_fn=deepcopy)

    def delta(self, base: str, commit: str, loader: Callable[[], str], *, consumer: str = "recovery") -> str:
        return self._fixed(("fixed.delta", self.repo_abs, "no-replace:diff-raw", base, commit), "no-replace:diff-raw", loader,
                           oids=(base, commit), consumer=consumer)

    def collect_diff(self, left: str, head: str, paths: Iterable[str], loader: Callable[[], tuple[dict, dict]], *, consumer: str = "capacity") -> tuple[dict, defaultdict]:
        ordered = tuple(sorted(set(paths)))
        key = ("fixed.collect_diff", self.repo_abs, "no-replace:numstat-patch", left, head, ordered)
        return self._fixed(key, "no-replace:numstat-patch", lambda: (lambda r, p: (r, dict(p)))(*loader()),
                           oids=(left, head), consumer=consumer, copy_fn=lambda pair: (deepcopy(pair[0]), defaultdict(str, pair[1])))

    def selected_diff(self, base: str, tip: str, selected: Iterable[str], loader: Callable[[], str], *, consumer: str = "rules") -> str:
        ordered = tuple(sorted(set(selected)))
        key = ("fixed.selected_diff", self.repo_abs, "no-replace:selected-diff", base, tip, ordered)
        return self._fixed(key, "no-replace:selected-diff", loader, oids=(base, tip), consumer=consumer)

    def commits_between(self, left: str, head: str, loader: Callable[[], list[list[str]]], *, consumer: str = "materials") -> list[list[str]]:
        return self._fixed(("fixed.commits_between", self.repo_abs, "no-replace:rev-list-parents", left, head),
                           "no-replace:rev-list-parents", loader, oids=(left, head), consumer=consumer,
                           copy_fn=lambda rows: [list(item) for item in rows])

    def ordinary_changes(self, left: str, head: str, loader: Callable[[], list[tuple[str, str, dict]]], *, consumer: str = "rules") -> list[tuple[str, str, dict]]:
        return self._fixed(("fixed.ordinary_changes", self.repo_abs, "no-replace:first-parent", left, head),
                           "no-replace:first-parent", loader, oids=(left, head), consumer=consumer, copy_fn=deepcopy)

    def diff_tree_default(self, commits: Iterable[str], loader: Callable[[set[str]], dict[str, dict]], *, consumer: str = "git_evidence") -> defaultdict:
        requested = sorted(set(commits))
        if not requested or not all(is_oid(c) for c in requested):
            return loader(set(requested))
        missing = {c for c in requested if c not in self._diff_tree_default}
        if missing:
            fetched = loader(missing)
            for c in missing:
                entry = deepcopy(dict(fetched.get(c, {})))
                self._diff_tree_default[c] = entry
                self._store(("fixed.diff_tree_default", self.repo_abs, "no-replace:stdin-default", c), "git", "no-replace:stdin-default", entry, consumer=consumer)
        result = defaultdict(dict)
        for c in requested:
            self._consumers[("fixed.diff_tree_default", self.repo_abs, "no-replace:stdin-default", c)].add(consumer)
            if self._diff_tree_default[c]:
                result[c] = deepcopy(self._diff_tree_default[c])
        return result

    def diff_tree_explicit(self, pairs: Iterable[str], loader: Callable[[set[str]], dict[str, dict]], *, consumer: str = "git_evidence") -> defaultdict:
        requested = sorted(set(pairs))
        parsed = [item.split() for item in requested]
        if not requested or not all(len(p) == 2 and is_oid(p[0]) and is_oid(p[1]) for p in parsed):
            return loader(set(requested))
        missing = {item for item in requested if item not in self._diff_tree_explicit}
        if missing:
            fetched = loader(missing)
            for item in missing:
                entry = deepcopy(dict(fetched.get(item.split()[0], {})))
                self._diff_tree_explicit[item] = entry
                self._store(("fixed.diff_tree_explicit", self.repo_abs, "no-replace:stdin-explicit", item), "git", "no-replace:stdin-explicit", entry, consumer=consumer)
        result = defaultdict(dict)
        for item in requested:
            self._consumers[("fixed.diff_tree_explicit", self.repo_abs, "no-replace:stdin-explicit", item)].add(consumer)
            if self._diff_tree_explicit[item]:
                result[item.split()[0]] = deepcopy(self._diff_tree_explicit[item])
        return result

    def reachable(self, args: tuple[str, ...], loader: Callable[[], set[str]], *, consumer: str = "git_evidence") -> set[str]:
        refs = [a.removeprefix("^") for a in args if not a.startswith("-")]
        if not refs:
            return loader()
        return self._fixed(("fixed.reachable", self.repo_abs, "no-replace:rev-list", args), "no-replace:rev-list",
                           loader, oids=refs, consumer=consumer, copy_fn=set, digest_fn=lambda s: digest(sorted(s)))

    def window_rows(self, left: str, head: str, data: dict, supplemental: Iterable[str], loader: Callable[[], list[dict]], *, consumer: str = "recheck") -> list[dict]:
        sup = tuple(sorted(set(supplemental)))
        key = ("derived.window_rows", self.repo_abs, left, head, data["branch"], data["slug"], data["start_commit"], sup)
        return self._fixed(key, "no-replace", loader, oids=(left, head), consumer=consumer, source="derived", copy_fn=deepcopy)

    def verified_node(self, key: tuple[Any, ...]) -> Any | None:
        return deepcopy(self._nodes[key]) if key in self._nodes else None

    def remember_node(self, key: tuple[Any, ...], value: Any) -> Any:
        self._nodes[key] = deepcopy(value)
        return value

    def snapshot(self) -> dict[str, Any]:
        return {
            "facts": {repr(k): rec.value_digest for k, rec in sorted(self._facts.items(), key=lambda x: repr(x[0]))},
            "files": dict(sorted(self._files.items())),
            "dirs": dict(sorted(self._dirs.items())),
            "dir_members": {repr(k): v for k, v in sorted(self._dir_members.items())},
            "logs": {repr(k): v for k, v in sorted(self._logs.items())},
            "journal_prefixes": {repr(k): v for k, v in sorted(self._journal_prefixes.items())},
            "absent_bindings": sorted(self._absent_bindings),
            "absences": sorted(self._absences),
            "edges": sorted((e.edge_type, e.node_id, e.parent_id) for e in self._edges),
            "pointer_states": dict(sorted(self._pointer_states.items())),
            "chain_states": dict(sorted(self._chain_states.items())),
            "clear_states": dict(sorted(self._clear_states.items())),
        }

    def export_originals(self, *, head: str, delivery: dict[str, Any] | None) -> OriginalManifest:
        return build_originals(self, head=head, delivery=delivery)
