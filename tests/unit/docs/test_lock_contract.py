"""lock schema、模块归属和增量复查边界。"""
import json
import pytest

from mdf_core.execution.modules import load_modules
from mdf_core.foundation.errors import MDFError
from mdf_core.foundation.paths import EVIDENCE_LOCK
from mdf_core.inspection.audit import audit_payload
from mdf_core.inspection.check_engine import _warnings, check_payload
from mdf_core.inspection.evidence_lock import encode, parse
from mdf_core.inspection.scan_context import RepoScanContext
from mdf_core.lifecycle.incremental_plan import classify
from mdf_core.lifecycle.squash_state import covered_by_consolidation
from mdf_core.reviewing.fact_context import fact_context
from mdf_core.reviewing.prepare import build
from mdf_core.reviewing.scope import review_changes
from mdf_core.workspace import dev_pr
from mdf_test_support import copy_fixture, git, init_git


DOC = "docs/system/interfaces/api.md"


@pytest.mark.parametrize("ref", [".", ".mdf", EVIDENCE_LOCK, "/abs", "src/../file", "../outside"])
def test_invalid_lock_records(ref):
    with pytest.raises(MDFError):
        parse(encode({(DOC, ref, "content"): ("1" * 40, "2" * 40)}))


def test_schema_order_unique_fields_and_sha256():
    records = {(DOC, name, "content"): ("a" * 64, "b" * 64) for name in ("src/b", "src/a")}
    data = encode(records)
    header, a, b = data.splitlines(keepends=True)
    assert parse(data) == records and list(parse(data)) == sorted(records)
    for bad in (b"", b"[]", header + a + a, header + b + a, header + b"\xff", data.replace(b"3}", b"4}"),
                header + b"{}", header + a.replace(b"{", b'{"document":"other",')):
        with pytest.raises(MDFError):
            parse(bad)


def test_all_sourceset_consumers_exclude_lock(tmp_path, monkeypatch):
    repo = copy_fixture(tmp_path)
    modules = repo / ".mdf/modules.yaml"
    modules.write_text(modules.read_text().replace('"src/**"', '"**"', 1))
    init_git(repo)
    base = git(repo, "rev-parse", "HEAD").stdout.strip()
    config = load_modules(repo)
    assert not config.owns(EVIDENCE_LOCK)
    assert not config.modules_for_paths(repo, [EVIDENCE_LOCK])
    assert classify(EVIDENCE_LOCK) == "material"
    (repo / EVIDENCE_LOCK).write_bytes(encode({}))
    assert build(repo, base, False, single=True)["paths"] == []
    git(repo, "add", EVIDENCE_LOCK)
    git(repo, "commit", "-m", "test: 复核")
    head = git(repo, "rev-parse", "HEAD").stdout.strip()
    assert build(repo, base, False)["skip_review"]
    assert review_changes(repo, base, head, config) == ([], "")
    assert covered_by_consolidation(repo, base, {"head": head})
    assert fact_context(repo, base)["implementation_paths"] == []
    for body in (audit_payload(repo, "full", [], [])[0], check_payload(repo, "closeout", "full")[0]):
        assert EVIDENCE_LOCK not in body["implementation_paths"]
        assert not [w for w in body.get("warnings", []) + body["findings"] if w.get("path") == EVIDENCE_LOCK]
    monkeypatch.setattr(dev_pr, "is_github_flow", lambda repo: True)
    git(repo, "config", "branch.main.mdf-handoff", "true")
    assert dev_pr.verification_for_source(repo, "main", base, head) == "quick"


def test_ancestor_match_preserves_raw_mappings_and_prefix_boundaries(tmp_path):
    repo = copy_fixture(tmp_path)
    scan = RepoScanContext(repo)
    path = repo / DOC
    refs = ["src/dir"]
    path.write_text("---\ndoc_type: system-interfaces\nevidence: " + json.dumps(refs) + "\n---\n")
    sources = [repo / name for name in ("src/dir/file", "src/directory/file", "src/dir", "src/yarn.lock")]
    for source in (sources[0], sources[1], sources[3]):
        source.parent.mkdir(exist_ok=True)
        source.touch()
    init_git(repo)
    config = load_modules(repo)
    mappings, warnings = _warnings(scan, sources, [path], config)
    assert mappings == [{"document": DOC, "evidence": refs}]
    assert [item.path for item in warnings] == ["src/directory/file"]
    path.write_text("---\ndoc_type: system-interfaces\nevidence: [.]\n---\n")
    assert not _warnings(RepoScanContext(repo), sources, [path], config)[1]


def test_dual_context_matches_isolated_snapshot_and_single_audit(tmp_path, monkeypatch):
    from mdf_core.reviewing import fact_context as context
    from mdf_core.reviewing.context import fingerprint

    repo = copy_fixture(tmp_path)
    init_git(repo)
    base = git(repo, "rev-parse", "HEAD").stdout.strip()
    (repo / "note.txt").write_text("baseline")
    git(repo, "add", ".")
    git(repo, "commit", "-m", "test: 通过节点")
    clear = git(repo, "rev-parse", "HEAD").stdout.strip()
    (repo / "src/service.py").write_text("changed")
    git(repo, "add", ".")
    git(repo, "commit", "-m", "test: 变更实现")
    head = git(repo, "rev-parse", "HEAD").stdout.strip()
    ordinary, _ = context.fact_contexts(repo, base, None, include_index=False, global_objects=True, clean_head=None)
    calls = []
    audit = context.audit_payload

    def count(*args, **kwargs):
        calls.append(args[4])
        return audit(*args, **kwargs)

    monkeypatch.setattr(context, "audit_payload", count)
    actual, expected = context.fact_contexts(repo, base, clear, include_index=False, global_objects=True, clean_head=head)
    assert ordinary == actual
    assert actual["context_sha256"] == fingerprint({k: v for k, v in actual.items() if k != "context_sha256"})
    assert expected["paths"] == ["src/service.py"]
    assert calls == [base]


def test_base_inventory_rejects_symlink_and_unsafe_non_fact(monkeypatch, tmp_path):
    from types import SimpleNamespace
    from mdf_core.reviewing import fact_context as context

    for mode, name in (("120000", "docs"), ("120000", "docs/system"), ("100644", "src/../x"), ("100644", "src/.Git/path")):
        monkeypatch.setattr(context, "git", lambda *args: SimpleNamespace(stdout=f"{mode} blob oid\t{name}\0"))
        with pytest.raises(MDFError) as exc:
            context.base_inventory(tmp_path, "HEAD", set())
        assert exc.value.code == "invalid_fact_snapshot"


def test_clean_manifest_allows_only_mdf_artifact_directories(tmp_path):
    from mdf_core.reviewing.worktree import clean_manifest, file_manifest, worktree_files

    repo = copy_fixture(tmp_path)
    with (repo / ".gitignore").open("a") as stream:
        stream.write("\n/build/\n")
    init_git(repo)
    expected = file_manifest(worktree_files(repo))
    for name in ("cache/mdf-core/abc/scripts/mdf.py", "reports/junit.xml", "tmp/state", "logs/run"):
        path = repo / ".mdf" / name
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text("local")
    assert clean_manifest(repo, "HEAD") == expected
    (repo / "build").mkdir()
    (repo / "build/output").touch()
    assert clean_manifest(repo, "HEAD") is None


def test_affected_passes_original_blob_bytes_to_parser(tmp_path, monkeypatch):
    from mdf_core.inspection import evidence_lock

    repo = copy_fixture(tmp_path)
    (repo / ".gitattributes").write_text(".mdf/evidence.lock -text\n")
    data = encode({(DOC, "src/service.py", "content"): ("a" * 40, "b" * 40)}).replace(b"\n", b"\r\n")
    (repo / EVIDENCE_LOCK).write_bytes(data)
    init_git(repo)
    observed = []

    def inspect(raw):
        observed.append(raw)
        return parse(raw)

    monkeypatch.setattr(evidence_lock, "parse", inspect)
    assert evidence_lock.affected(repo, "HEAD") == set()
    assert observed == [data, data]


def test_clean_snapshot_rejects_empty_directory_absent_from_tree(tmp_path):
    from mdf_core.reviewing.worktree import clean_manifest
    repo = copy_fixture(tmp_path)
    init_git(repo)
    (repo / "untracked-empty").mkdir()
    assert clean_manifest(repo, "HEAD") is None
