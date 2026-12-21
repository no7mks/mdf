"""evidence 仅为 path 列表。"""
from mdf_test_support import *  # noqa: F403


def test_frontmatter_evidence_accepts_paths_only():
    load_core_module()
    from mdf_core.inspection.validate_evidence import frontmatter_evidence

    assert frontmatter_evidence({"evidence": ["src/a.py", "src/b.py"]}) == [
        "src/a.py",
        "src/b.py",
    ]
    from mdf_core.foundation.errors import MDFError
    import pytest
    for invalid in ({"evidence": [{"path": "src/a.py", "verification": "ignored"}]},
                    {"evidence": {"paths": ["src/a.py"]}}, {}):
        with pytest.raises(MDFError) as exc:
            frontmatter_evidence(invalid)
        assert exc.value.code == "evidence.invalid_anchor"


@pytest.mark.parametrize("pages", [7, 8])
@pytest.mark.parametrize("locked", [False, True])
def test_missing_single_history_preserves_clean_lock(tmp_path, monkeypatch, pages, locked):
    from mdf_core.inspection.evidence_lock import encode
    from mdf_core.inspection.scan_context import RepoScanContext
    from mdf_core.inspection.validate_evidence import validate_evidence
    from mdf_core.workspace import git_history, gitutil

    repo = copy_fixture(tmp_path)
    init_git(repo)
    doc = "docs/system/interfaces/api.md"
    src = "src/service.py"
    if locked:
        oids = tuple(git(repo, "rev-parse", "HEAD:" + name).stdout.strip() for name in (doc, src))
        (repo / ".mdf/evidence.lock").write_bytes(encode({(doc, src, "content"): oids}))
        git(repo, "add", ".mdf/evidence.lock")
        git(repo, "commit", "-m", "test: 复核")
    scan = RepoScanContext(repo, include_ignored=True)
    selected = [repo / doc, *sorted(scan.facts - {repo / doc})[:pages-1]]
    batches = []
    original = gitutil.git_last_commit

    def interrupted(*args, **kwargs):
        batches.append(1)
        return {}

    monkeypatch.setattr(git_history, "path_commits", interrupted)
    monkeypatch.setattr(git_history, "recent_path_commits", lambda repo: {})
    monkeypatch.setattr(gitutil, "git_last_commit", lambda repo, path: None if path == repo / src else original(repo, path))
    findings = []
    validate_evidence(repo, findings, check_staleness=True, documents=selected, scan=scan)
    assert len(batches) == int(pages == 8)
    assert [f.code for f in findings if f.path == doc] == ([] if locked else ["evidence.stale"])
