"""首次发布绑定本轮候选，重试保持同一发布点。"""
from mdf_test_support import *  # noqa: F403
from support_delivery import commit
from support_github_flow import error_of
from support_release_flow import prepared_release


def test_existing_ancestor_tag_cannot_replace_current_consolidated_candidate(python_exe, tmp_path, monkeypatch):
    from mdf_core.lifecycle.closeout_render import expected_tag_message
    _repo, remote, work, _platform = prepared_release(python_exe, tmp_path, monkeypatch)
    earlier = git(work, "rev-parse", "HEAD").stdout.strip()
    git(work, "tag", "-a", "v1.3.0", "--cleanup=verbatim", "-m", expected_tag_message(work, "1.3.0", earlier))
    git(work, "push", "origin", "refs/tags/v1.3.0")
    (work / "src/fix.py").write_text("fixed = True\n")
    payload(mdf(python_exe, "verify", "--repo", str(work), "--scope", "smart", "--paths", "src/fix.py",
                "--report-file", "changes/1.3.0/incremental-integration-verification-report.json"))
    commit(work, "fix: 补齐本轮候选修复")
    payload(mdf(python_exe, "consolidate", "--repo", str(work), "--incremental"))
    current = git(work, "rev-parse", "HEAD").stdout.strip()
    failed = mdf(python_exe, "publish", "--repo", str(work))
    assert error_of(failed)["error"] == "tag_conflict"
    assert git(remote, "rev-parse", "v1.3.0^{commit}").stdout.strip() == earlier != current
    assert "- [ ] publish" in (work / "changes/1.3.0/objectives.md").read_text()


def test_published_candidate_survives_later_source_commits(python_exe, tmp_path, monkeypatch):
    _repo, remote, work, _platform = prepared_release(python_exe, tmp_path, monkeypatch)
    published = payload(mdf(python_exe, "publish", "--repo", str(work)))
    (work / "src/integration.py").write_text("integrated = True\n")
    commit(work)
    head = git(work, "rev-parse", "HEAD").stdout.strip()
    retried = payload(mdf(python_exe, "publish", "--repo", str(work)))
    assert retried["release_head"] == published["release_head"]
    assert git(work, "rev-parse", "HEAD").stdout.strip() == head
    assert git(remote, "rev-parse", "v1.3.0^{commit}").stdout.strip() == published["release_head"]


def test_empty_version_notes_rejected_before_consolidation_writes(python_exe, tmp_path, monkeypatch):
    _, _, work, _ = prepared_release(python_exe, tmp_path, monkeypatch, consolidate=False)
    change = work / "changes/unreleased/service-health/CHANGE.md"
    change.write_text(change.read_text().replace(
        'release_notes:\n  Added:\n    - "交付可验证的服务健康能力"', 'release_notes: none'))
    commit(work)
    before = git(work, "rev-parse", "HEAD").stdout
    failed = mdf(python_exe, "consolidate", "--repo", str(work), "--release-date", "2026-11-20")
    assert error_of(failed)["error"] == "empty_release_notes"
    assert not git(work, "status", "--porcelain").stdout
    assert git(work, "rev-parse", "HEAD").stdout == before
    assert not (work / "changes/1.3.0").exists()


def test_tag_conflict_cannot_pin_unvalidated_candidate(python_exe, tmp_path, monkeypatch):
    from mdf_core.foundation.errors import Finding
    from mdf_core.inspection import strict_validation
    from mdf_core.lifecycle.release_publish import publication_record_path

    _, remote, work, _ = prepared_release(python_exe, tmp_path, monkeypatch)
    git(work, "tag", "-a", "v1.3.0", "-m", "错误的发布点")
    git(work, "push", "origin", "refs/tags/v1.3.0")
    git(work, "commit", "--allow-empty", "-m", "test: 更换交付候选")
    head = git(work, "rev-parse", "HEAD").stdout.strip()
    monkeypatch.setattr(strict_validation, "collect_findings", lambda repo: [Finding("link.broken", "历史断链", "PROJECT.md")])
    for existing_tag in (True, False):
        if not existing_tag:
            git(work, "push", "origin", ":refs/tags/v1.3.0")
            git(work, "tag", "-d", "v1.3.0")
        refs = git(remote, "show-ref").stdout
        failed = error_of(mdf(python_exe, "publish", "--repo", str(work)))
        assert failed["error"] == "post_validation_failed"
        assert failed["details"]["head"] == head
        assert not publication_record_path(work, "release/1.3.0", "1.3.0").exists()
        assert git(remote, "show-ref").stdout == refs
