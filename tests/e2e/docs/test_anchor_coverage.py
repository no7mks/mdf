"""全仓契约覆盖、语义审阅范围与目录拓扑投影。"""
import json

import pytest

from mdf_core.inspection.check_engine import _warnings
from mdf_core.inspection.scan_context import RepoScanContext
from mdf_core.execution.modules import load_modules
from mdf_core.reviewing.fact_context import fact_context
from mdf_test_support import mdf, payload
from test_anchor_freshness import DOC, TEXT, page, issues
from test_commit_fact_audit import repository, commit


def configure(repo, patterns):
    path = repo / ".mdf/modules.yaml"
    path.write_text(path.read_text().replace("    ignore:", "    contracts: " + json.dumps(patterns) + "\n    ignore:", 1))


@pytest.mark.parametrize("mode", ["healthy", "broken", "partial", "topology", "overlap"])
def test_contract_health_and_related_documents(python_exe, tmp_path, mode):
    repo, _ = repository(tmp_path)
    contract = "api/public.txt"
    (repo / "api").mkdir()
    (repo / contract).write_text(TEXT if mode != "broken" else "missing marker\n")
    configure(repo, ["api/**"])
    if mode == "partial":
        (repo / "api/uncovered").touch()
    if mode == "overlap":
        path = repo / ".mdf/modules.yaml"
        path.write_text(path.read_text() + path.read_text().split("modules:\n")[1].replace("default:", "second:").replace('    contracts: ["api/**"]\n', ""))
    if mode == "topology":
        page(repo, "docs/system/architecture/topology.md", "  - path: api\n    topology: dirs", "system-architecture")
    else:
        page(repo, DOC, f"  - path: {contract}\n    region: api")
    base = commit(repo)
    private = "src/only-private.py"
    (repo / private).write_text("x = 1\n")
    commit(repo)
    ctx = fact_context(repo, base)
    assert ctx["implementation_paths"] == [private] and private in ctx["diff"]
    assert (DOC in ctx["related_documents"]) == (mode != "topology")
    assert not ctx["document_paths"]
    assert bool(ctx["audit"]["warnings"]) == (mode != "healthy")
    quick = mdf(python_exe, "fact-audit", "--quick", "--against", base, "--repo", str(repo))
    assert quick.returncode == (0 if mode == "healthy" else 2)
    if mode == "healthy":
        (repo / contract).write_text(TEXT.replace("API = 1", "API = 2"))
        commit(repo)
        ctx = fact_context(repo, base)
        assert contract in ctx["implementation_paths"] and issues(ctx, "evidence.stale") == {DOC}
        scan = RepoScanContext(repo)
        # 本轮没有任何待检查页；覆盖必须取自全仓事实。
        assert _warnings(scan, [repo / contract], [], load_modules(repo)) == ([], [])


@pytest.mark.parametrize("pattern,code", [("absent/**", "empty"), ("README.md", "invalid"), ("docs/system/**", "invalid"),
                                           ("../outside", "invalid"), ("/absolute", "invalid"), ("docs/bugs/**", "invalid"),
                                           (".gitignore", "invalid")])
def test_invalid_contract_surfaces(python_exe, tmp_path, pattern, code):
    repo, _ = repository(tmp_path)
    (repo / "README.md").write_text("# 入口\n")
    configure(repo, [pattern])
    commit(repo)
    output = mdf(python_exe, "validate", "--level", "strict", "--repo", str(repo))
    assert "modules.contracts_" + code in {f["code"] for f in json.loads(output.stdout)["findings"]}


def test_topology_depth_files_dirs_modules_and_roles(tmp_path):
    repo, _ = repository(tmp_path)
    (repo / "src/pkg").mkdir()
    (repo / "src/pkg/a").touch()
    configure(repo, ["src/pkg/a"])
    docs = {}
    for spec in ("dirs", "files", "modules"):
        doc = f"docs/system/architecture/{spec}.md"
        docs[spec] = doc
        ref = ".mdf/modules.yaml" if spec == "modules" else "src"
        depth = "\n    depth: " + ("1" if spec == "dirs" else "2") if spec != "modules" else ""
        page(repo, doc, f"  - path: {ref}\n    topology: {spec}{depth}", "system-architecture")
    base = commit(repo)
    (repo / "src/pkg/a").write_text("private\n")
    module_file = repo / ".mdf/modules.yaml"
    module_file.write_text(module_file.read_text().replace('lint: "true"', 'lint: "echo lint"'))
    commit(repo)
    assert not issues(fact_context(repo, base), "evidence.stale")
    (repo / "src/pkg/b").touch()
    commit(repo)
    assert issues(fact_context(repo, base), "evidence.stale") == {docs["files"]}
    (repo / "src/another").mkdir()
    (repo / "src/another/b").touch()
    module_file.write_text(module_file.read_text().replace('["src/pkg/a"]', '["src/pkg/b"]'))
    commit(repo)
    assert issues(fact_context(repo, base), "evidence.stale") == set(docs.values())
    page(repo, DOC, "  - path: src\n    topology: dirs")
    commit(repo)
    assert issues(fact_context(repo, base), "evidence.anchor_role") == {DOC}


def test_malformed_frontmatter_always_requires_review(tmp_path):
    repo, _ = repository(tmp_path)
    (repo / DOC).write_text("invalid\n")
    base = commit(repo)
    (repo / "src/private.py").touch()
    commit(repo)
    ctx = fact_context(repo, base)
    assert DOC in ctx["document_paths"] and DOC in issues(ctx, "fact.frontmatter")


def test_unrelated_fine_anchor_requires_no_fingerprint(tmp_path, monkeypatch):
    from mdf_core.inspection.evidence_snapshot import Snapshot
    repo, _ = repository(tmp_path)
    (repo / "src/mixed.py").write_text(TEXT)
    page(repo, DOC, "  - path: src/mixed.py\n    region: api")
    base = commit(repo)
    (repo / "src/other.py").touch()
    commit(repo)

    def unexpected(*args):
        pytest.fail("未触及锚点仍计算指纹")

    monkeypatch.setattr(Snapshot, "fingerprint", unexpected)
    ctx = fact_context(repo, base)
    assert not ctx["document_paths"] and not ctx["related_documents"]


@pytest.mark.parametrize("field", ["sourceset", "depends_on"])
def test_modules_projection_tracks_boundary_fields(tmp_path, field):
    repo, _ = repository(tmp_path)
    doc = "docs/system/architecture/modules.md"
    page(repo, doc, "  - path: .mdf/modules.yaml\n    topology: modules", "system-architecture")
    config = repo / ".mdf/modules.yaml"
    source = config.read_text()
    config.write_text(source + source.split("modules:\n", 1)[1].replace("  default:", "  second:"))
    base = commit(repo)
    text = config.read_text()
    if field == "sourceset":
        text = text.replace('"src/**"', '"lib/**"', 1)
    else:
        text = text.replace("  default:", "  default:\n    depends_on: [second]", 1)
    config.write_text(text)
    commit(repo)
    assert doc in issues(fact_context(repo, base), "evidence.stale")


def test_contracts_do_not_count_untracked_files_in_worktree_snapshot(python_exe, tmp_path):
    repo, _ = repository(tmp_path)
    configure(repo, ["api/*.proto"])
    base = commit(repo)
    (repo / "api").mkdir()
    (repo / "api/untracked.proto").write_text("message X {}\n")
    result = mdf(python_exe, "fact-audit", "--quick", "--against", base, "--repo", str(repo))
    assert result.returncode == 2
    assert any(f["code"] == "modules.contracts_empty" for f in json.loads(result.stdout)["result"]["audit"]["findings"])
