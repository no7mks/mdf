"""单次只读检查的 Git inventory 与 frontmatter 缓存。"""

import posixpath
import subprocess
from dataclasses import dataclass, field
from functools import cached_property
from pathlib import Path, PurePosixPath
from threading import RLock

from mdf_core.foundation.errors import MDFError
from mdf_core.foundation.paths import EVIDENCE_LOCK, path_stays_in_repo
from mdf_core.inspection.evidence_lock import affected as lock_changes
from mdf_core.foundation.yamlutil import frontmatter_span, parse_yaml
from mdf_core.inspection.validate_evidence import fact_documents, frontmatter_evidence
from mdf_core.workspace.gitutil import run


def _metadata(text):
    start, end, body = frontmatter_span(text)
    return parse_yaml(text[start:end]), text[body:]


def dependencies(metadata):
    paths = frontmatter_evidence(metadata)
    generated = metadata.get("generated")
    if isinstance(generated, dict):
        paths.extend(value for key in ("source", "generator")
                     if isinstance(value := generated.get(key), str) and value.strip())
    return {posixpath.normpath(path) for path in paths}


def ancestors(names):
    """非空变更集包含根目录，空集不匹配任何引用。"""
    return _with_dirs(set(names)) if names else set()


def _with_dirs(names):
    return names | {"."} | {parent.as_posix() for name in names for parent in PurePosixPath(name).parents}


class locked_cached_property(cached_property):
    """同一 scan 的缓存只计算一次，包括并行首次读取。"""

    def __get__(self, instance, owner=None):
        if instance is None:
            return self
        with instance._lock:
            return super().__get__(instance, owner)


@dataclass
class RepoScanContext:
    repo: Path
    base: str | None = None
    include_ignored: bool = False
    original_tracked: set[str] | None = None
    original_staged: set[str] = field(default_factory=set)
    _lock: object = field(default_factory=RLock, init=False, repr=False, compare=False)

    @locked_cached_property
    def tracked(self):
        return self._paths("ls-files", "-z")

    @locked_cached_property
    def untracked(self):
        return self._paths("ls-files", "--others", "--exclude-standard", "-z")

    @locked_cached_property
    def visible(self):
        return self.tracked | self.untracked

    @locked_cached_property
    def visible_with_dirs(self):
        if self.original_tracked == self.visible:
            return self.tracked_with_dirs
        return _with_dirs(self.visible)

    @locked_cached_property
    def tracked_with_dirs(self):
        return _with_dirs(self.tracked if self.original_tracked is None else self.original_tracked)

    @locked_cached_property
    def tracked_files(self):
        return {self.repo / name: name for name in self.tracked if self.safe_file(self.repo / name)}

    @locked_cached_property
    def ignore_validation_paths(self):
        if not self.base:
            return set(self.tracked_files.values())
        # against 与 snapshot 共用 base + 当前候选口径，包含未跟踪文件和 index 删除后仍存在的 HEAD 文件。
        head = self._paths("ls-tree", "-rz", "--name-only", "HEAD")
        current = {name for name in self.visible | head if self.safe_file(self.repo / name)}
        return current | self._paths("ls-tree", "-rz", "--name-only", self.base)

    def contains(self, path):
        return self.include_ignored or self.name(path) in self.visible_with_dirs

    def ignored_directory(self, path):
        result = run(["git", "check-ignore", "-q", "--", self.name(path) + "/"], cwd=self.repo, check=False)
        return result.returncode == 0

    @locked_cached_property
    def changed(self):
        flags = ("--name-only", "--no-renames", "--ignore-submodules=none", "-z")
        return (self.untracked | self._paths("diff", *flags, self.base, "--")
                | self._paths("diff", "--cached", *flags, self.base, "--"))

    @locked_cached_property
    def facts(self):
        return {path for path in fact_documents(self.repo) if self.include_ignored or self.name(path) in self.visible}

    @locked_cached_property
    def _anchors(self):
        return {}

    def anchors(self, path):
        with self._lock:
            from mdf_core.inspection.validate_links import document_anchors
            if path not in self._anchors:
                self._anchors[path] = document_anchors(path)
            return self._anchors[path]

    @locked_cached_property
    def _metadata_cache(self):
        return {}

    def name(self, path):
        return path.relative_to(self.repo).as_posix()

    def safe_file(self, path):
        return not path.is_symlink() and path_stays_in_repo(self.repo, path) and path.is_file()

    def frontmatter(self, path):
        with self._lock:
            if path not in self._metadata_cache:
                try:
                    data = _metadata(path.read_text(encoding="utf-8"))
                except UnicodeError as exc:
                    data = MDFError(f"文档必须使用 UTF-8：{exc}")
                except MDFError as exc:
                    data = exc
                self._metadata_cache[path] = data
            data = self._metadata_cache[path]
            if isinstance(data, Exception):
                raise data
            return data

    def _paths(self, *args):
        result = run(["git", *args], cwd=self.repo)
        return set(result.stdout.split("\0")) - {""}

    def base_frontmatter(self, changed):
        if not self.base:
            return {}
        from mdf_core.foundation.constants import FACT_ROOTS

        entries = run(["git", "ls-tree", "-rz", self.base], cwd=self.repo).stdout
        names = {}
        for entry in filter(None, entries.split("\0")):
            header, name = entry.split("\t", 1)
            mode, kind, oid = header.split()
            is_fact = name.endswith(".md") and any(name.startswith(root + "/") for root in FACT_ROOTS)
            if kind == "blob" and mode != "120000" and (is_fact or name in changed and name.endswith((".md", ".html"))):
                names[name] = oid
        return blob_frontmatter(self.repo, names)

    def affected_facts(self, changed, previous):
        reviewed = lock_changes(self.repo, self.base) if self.base and EVIDENCE_LOCK in changed else set()
        if reviewed is None:
            return self.facts.copy()
        affected = set()
        touched = ancestors(changed)
        for path in self.facts:
            name = self.name(path)
            try:
                current = self.frontmatter(path)[0]
            except (MDFError, UnicodeError):
                current = {}
            refs = dependencies(current) | dependencies(previous.get(name, {}))
            if name in changed or name in reviewed or refs & touched:
                affected.add(path)
        return affected


def blob_frontmatter(repo, names, *flags):
    if not names:
        return {}
    oids = list(dict.fromkeys(names.values()))
    result = subprocess.run(
        ["git", *flags, "cat-file", "--batch"], cwd=repo,
        input=("\n".join(oids) + "\n").encode(), capture_output=True,
    )
    if result.returncode:
        raise MDFError(result.stderr.decode(errors="replace"), code="command_failed")
    contents = {}
    offset = 0
    for oid in oids:
        boundary = result.stdout.find(b"\n", offset)
        if boundary < 0:
            raise MDFError("Git blob 响应缺少 header", code="invalid_fact_snapshot")
        header = result.stdout[offset:boundary].split()
        if len(header) != 3 or header[:2] != [oid.encode(), b"blob"] or not header[2].isdigit():
            raise MDFError(f"Git blob 读取失败：{oid}", code="command_failed")
        length = int(header[2])
        start = boundary + 1
        if result.stdout[start + length:start + length + 1] != b"\n":
            raise MDFError("Git blob 响应截断", code="invalid_fact_snapshot")
        try:
            contents[oid] = _metadata(result.stdout[start:start + length].decode("utf-8"))[0]
        except (MDFError, UnicodeError):
            pass
        offset = start + length + 1
    if offset != len(result.stdout):
        raise MDFError("Git blob 响应有多余内容", code="invalid_fact_snapshot")
    return {name: contents[oid] for name, oid in names.items() if oid in contents}
