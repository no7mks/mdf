import os
import posixpath
from functools import partial
from pathlib import Path
from typing import Any, Iterable

from mdf_core.foundation.constants import (
    DOC_TYPES,
    FACT_ROOTS,
    MARKER_RE,
    MDF_BLOCK_END,
    MDF_BLOCK_START,
)
from mdf_core.foundation.errors import Finding, MDFError, add_finding
from mdf_core.workspace.gitutil import GitPathIndex
from mdf_core.inspection.evidence_lock import verified
from mdf_core.inspection.evidence_anchors import declarations, document_role
from mdf_core.inspection.evidence_snapshot import Fingerprints
from mdf_core.foundation.paths import EVIDENCE_LOCK, path_stays_in_repo, relative
from mdf_core.foundation.progress import (
    progress, progress_items, register_progress_groups, report_progress, skip_progress_group,
)
from mdf_core.foundation.yamlutil import read_frontmatter
from mdf_core.inspection.parallel import collect_parallel


def frontmatter_evidence(metadata: dict[str, Any]) -> list[str]:
    return [a.path for a in declarations(metadata)]


def fact_documents(repo: Path) -> Iterable[Path]:
    found: set[Path] = set()
    for raw in FACT_ROOTS:
        root = repo / raw
        if root.is_symlink() or not path_stays_in_repo(repo, root):
            continue
        if root.is_dir():
            found.update(
                path
                for path in root.rglob("*.md")
                if path.is_file()
                and not path.is_symlink()
                and path_stays_in_repo(repo, path)
            )
        elif root.is_file():
            found.add(root)
    return sorted(found)


RECORD_FILES = (EVIDENCE_LOCK, ".mdf/manifest.yaml", "CHANGELOG.md", "docs/JOTS.md")
RECORD_DIRS = ("changes/", "docs/proposals/", "docs/bugs/")


def _is_record(rel: str) -> bool:
    return rel in RECORD_FILES or rel.startswith(RECORD_DIRS)


def validate_evidence(
    repo: Path,
    findings: list[Finding],
    *,
    check_staleness: bool,
    documents: list[Path] | None = None,
    freshness_only: bool = False,
    scan=None,
) -> None:
    def exists(path):
        return path.exists() and (scan is None or scan.contains(path))

    with progress("事实文档：扫描文档"):
        all_documents = sorted(scan.facts) if scan else list(fact_documents(repo))
        fact_paths = {doc.resolve() for doc in all_documents}
        if documents is None:
            documents = all_documents
    # 小范围继续按需查询；较多页面共享一次有限 history 预取。
    index = GitPathIndex(repo, batch_history=check_staleness and len(documents) >= 8)

    def tracked(path):
        return path.relative_to(repo).as_posix() in scan.tracked_with_dirs if scan else index.tracked(path)

    if check_staleness and len(documents) >= 8 and scan:
        from mdf_core.inspection.scan_context import dependencies
        names = {scan.name(doc) for doc in documents}
        for doc in documents:
            try:
                names.update(dependencies(scan.frontmatter(doc)[0]))
            except MDFError:
                continue
        index.prefetch(names)
    fingerprints = scan.fingerprints if scan else Fingerprints(repo)
    staged = scan.original_staged if scan else set()
    reviewed = verified(repo, findings, index, tracked, check_staleness, scan.original_staged if scan else set())
    register_progress_groups(
        [f"evidence：{relative(repo, doc)}" for doc in documents], reason="文档扫描完成",
    )
    report_progress(
        "事实文档计数计划",
        f"局部计数组共 {1 + len(documents)} 组：文档汇总 1 组，共 {len(documents)} 页；"
        f"逐页 evidence {len(documents)} 组，并行执行；各组总量读取对应页面后确定",
    )

    def inspect(doc: Path) -> list[Finding]:
        findings: list[Finding] = []
        rel = relative(repo, doc)
        try:
            metadata, body = scan.frontmatter(doc) if scan else read_frontmatter(doc)
        except MDFError as exc:
            add_finding(findings, "fact.frontmatter", str(exc), rel)
            skip_progress_group(f"evidence：{rel}", "页面无法解析，总量无法确定")
            return findings
        if not freshness_only:
            if not isinstance(metadata.get("doc_type"), str) or metadata["doc_type"] not in DOC_TYPES:
                add_finding(
                    findings,
                    "fact.doc_type",
                    "Fact document requires a supported doc_type",
                    rel,
                )
            else:
                expected_doc_type = document_role(rel)
                if expected_doc_type is None:
                    add_finding(
                        findings,
                        "fact.path",
                        "Fact document is outside a supported user-guide/system "
                        "view",
                        rel,
                    )
                elif metadata.get("doc_type") != expected_doc_type:
                    add_finding(
                        findings,
                        "fact.doc_type_path",
                        f"doc_type must be {expected_doc_type} at this path",
                        rel,
                    )
            if MARKER_RE.search(body):
                add_finding(
                    findings,
                    "fact.marker",
                    "Fact document contains an unresolved template marker",
                    rel,
                )
        try:
            evidence = declarations(metadata, rel)
        except MDFError as exc:
            add_finding(findings, exc.code, str(exc), rel)
            evidence = []
        generated = metadata.get("generated")
        doc_tracked = tracked(doc) if check_staleness else True
        if check_staleness and not doc_tracked:
            add_finding(
                findings,
                "fact.untracked",
                "Current-fact document is not tracked by Git",
                rel,
            )
        doc_commit = index.last_commit(doc) if check_staleness else None
        for anchor in progress_items(f"evidence：{rel}", evidence, lambda a: a.display):
            evidence_path = anchor.path
            raw_candidate = Path(evidence_path)
            candidate = (repo / raw_candidate).resolve()
            if raw_candidate.is_absolute():
                add_finding(
                    findings,
                    "evidence.outside_repo",
                    f"Evidence must be repository-relative: {evidence_path}",
                    rel,
                )
                continue
            try:
                candidate.relative_to(repo)
            except ValueError:
                add_finding(
                    findings,
                    "evidence.outside_repo",
                    f"Evidence is outside the repository: {evidence_path}",
                    rel,
                )
                continue
            if posixpath.normpath(evidence_path) == EVIDENCE_LOCK:
                add_finding(findings, "evidence.record", "复核记录不能作为 evidence", rel)
                continue
            if not exists(candidate):
                add_finding(
                    findings,
                    "evidence.missing_path" if anchor.kind == "content" else "evidence.anchor_missing",
                    f"Evidence path does not exist: {evidence_path}",
                    rel,
                )
                continue
            if _is_record(relative(repo, candidate)):
                add_finding(
                    findings,
                    "evidence.record",
                    "发版流程会改写的记录文件不能作为 evidence，改引实现、测试或配置: "
                    f"{evidence_path}",
                    rel,
                )
                continue
            # 事实页之间的引用只是链接；不比较先后。
            if not tracked(candidate):
                add_finding(
                    findings,
                    "evidence.untracked",
                    f"Evidence is not tracked by Git: {evidence_path}",
                    rel,
                )
                continue
            dirty = anchor.path in staged or (check_staleness and index.dirty(candidate))
            if anchor.kind != "content":
                try:
                    snapshot = fingerprints.snapshot("HEAD" if check_staleness and not dirty else None)
                    snapshot.fingerprint(anchor)
                except (MDFError, OSError) as exc:
                    add_finding(findings, getattr(exc, "code", "evidence.invalid_anchor"), str(exc), rel)
                    if not dirty:
                        continue
            if not check_staleness or candidate in fact_paths:
                continue
            evidence_commit = index.last_commit(candidate)
            if not dirty and doc_commit and (evidence_commit or not freshness_only):
                if evidence_commit and (doc_commit == evidence_commit or index.commit_is_after(doc_commit, evidence_commit)):
                    continue
                if (anchor.kind != "content" or evidence_commit and not index.commit_is_after(evidence_commit, doc_commit)):
                    if fingerprints.unchanged(anchor, doc_commit, "HEAD"):
                        continue
                if doc_tracked and (rel, anchor.path, anchor.lock_key) in reviewed and rel not in staged and not index.dirty(doc):
                    continue
            add_finding(findings, "evidence.stale", f"Evidence requires revalidation: {anchor.display}", rel)
        if isinstance(generated, dict):
            source = generated.get("source")
            generator = generated.get("generator")
            source_path: Path | None = None
            generator_path: Path | None = None
            report_progress(f"generated：{rel}", f"检查 source：{source}")
            if not isinstance(source, str) or not source.strip():
                add_finding(
                    findings,
                    "generated.source",
                    "Generated documents require generated.source",
                    rel,
                )
            else:
                raw_source = Path(source)
                source_path = (repo / raw_source).resolve()
                if raw_source.is_absolute() or not path_stays_in_repo(
                    repo, source_path
                ):
                    add_finding(
                        findings,
                        "generated.outside_repo",
                        "Generated source must be repository-relative: "
                        f"{source}",
                        rel,
                    )
                    source_path = None
                elif not exists(source_path):
                    add_finding(
                        findings,
                        "generated.source_missing",
                        f"Generated source does not exist: {source}",
                        rel,
                    )
                    source_path = None
                elif check_staleness and not tracked(source_path):
                    add_finding(
                        findings,
                        "generated.untracked",
                        f"Generated source is not tracked by Git: {source}",
                        rel,
                    )
            report_progress(f"generated：{rel}", f"检查 generator：{generator}")
            if not isinstance(generator, str) or not generator.strip():
                add_finding(
                    findings,
                    "generated.generator",
                    "Generated documents require generated.generator",
                    rel,
                )
            else:
                raw_generator = Path(generator)
                generator_path = (repo / raw_generator).resolve()
                if raw_generator.is_absolute() or not path_stays_in_repo(
                    repo, generator_path
                ):
                    add_finding(
                        findings,
                        "generated.outside_repo",
                        f"Generator must be repository-relative: {generator}",
                        rel,
                    )
                    generator_path = None
                elif not generator_path.is_file() or not exists(generator_path):
                    add_finding(
                        findings,
                        "generated.generator_missing",
                        f"Generator does not exist: {generator}",
                        rel,
                    )
                    generator_path = None
                elif not os.access(generator_path, os.X_OK):
                    add_finding(
                        findings,
                        "generated.generator_not_executable",
                        f"Generator is not executable: {generator}",
                        rel,
                    )
                    generator_path = None
                elif check_staleness and not tracked(generator_path):
                    add_finding(
                        findings,
                        "generated.untracked",
                        f"Generator is not tracked by Git: {generator}",
                        rel,
                    )
                    generator_path = None
            if check_staleness:
                for label, generated_path in (
                    ("source", source_path),
                    ("generator", generator_path),
                ):
                    if generated_path is None:
                        continue
                    report_progress(
                        f"generated：{rel}",
                        f"检查 {label} Git history：{relative(repo, generated_path)}",
                    )
                    generated_commit = index.last_commit(generated_path)
                    if (
                        index.dirty(generated_path)
                        or doc_commit is None
                        or generated_commit is None
                        or index.commit_is_after(generated_commit, doc_commit)
                    ):
                        add_finding(
                            findings,
                            "generated.stale",
                            f"Generated {label} requires revalidation",
                            rel,
                        )

        return findings

    findings.extend(collect_parallel([
        (f"事实文档：{relative(repo, doc)}", partial(inspect, doc)) for doc in documents
    ], label="事实文档"))


def validate_agents_block(repo: Path, findings: list[Finding], *, scan=None) -> None:
    path = repo / "AGENTS.md"
    if not path.is_file() or (scan is not None and not scan.contains(path)):
        add_finding(
            findings, "agents.missing", "Missing AGENTS.md", "AGENTS.md"
        )
        return
    if path.is_symlink() or not path_stays_in_repo(repo, path):
        add_finding(
            findings,
            "path.symlink",
            "AGENTS.md must be a regular repository file",
            "AGENTS.md",
        )
        return
    text = path.read_text(encoding="utf-8")
    starts = text.count(MDF_BLOCK_START)
    ends = text.count(MDF_BLOCK_END)
    if (
        starts != 1
        or ends != 1
        or text.index(MDF_BLOCK_START) > text.index(MDF_BLOCK_END)
    ):
        add_finding(
            findings,
            "agents.block",
            "AGENTS.md must contain exactly one valid MDF managed block",
            "AGENTS.md",
        )
