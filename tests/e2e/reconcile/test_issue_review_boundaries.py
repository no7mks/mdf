"""10/11/12 组合场景的增量、作用域与中断保护。"""
import json
from pathlib import Path

from mdf_test_support import git, payload
from support_delivery import commit
from support_reconcile import repository, change, prepare, apply, call, spec_file, proof
from support_github_flow import has_ref, error_of
from test_channels import platform_for
from test_history import child


def test_incremental_support_fix_merges_new_dispositions(python_exe, tmp_path):
    repo = repository(tmp_path)
    bug = repo / "docs/bugs/bug-CD34-unreleased-timeout.md"
    (bug.parent / "bug-AB12-another-fix.md").write_text(bug.read_text().replace("bug-CD34", "bug-AB12"))
    commit(repo)
    git(repo, "branch", "support/1.2")
    git(repo, "switch", "-c", "hotfix/1.2.1", "support/1.2")
    head = change(repo, "first")
    prepare(python_exe, repo, "1.2.1", "--support", "1.2")
    spec = spec_file(tmp_path, repo, head, git(repo, "rev-list", "v1.2.0..HEAD").stdout.split())
    data = json.loads(spec.read_text())
    data["changes"][0].update(fixed=["bug-CD34"], release_notes={"Fixed": ["A"]})
    data["trunk_fixes"] = [{"bug_id": "bug-CD34", "trunk_disposition": "trunk_not_affected", "reason": "仅维护线"}]
    spec.write_text(json.dumps(data))
    payload(apply(python_exe, repo, spec, "1.2.1"))
    head = change(repo, "second")
    omitted = [c for c in git(repo, "rev-list", "v1.2.0..HEAD").stdout.split() if c != head]
    data.update(commit=head, fact=proof(repo), excluded_commits=omitted, exclusions={c: "前次已覆盖" for c in omitted})
    data["changes"][0].update(commits=[head], fixed=["bug-AB12"], release_notes={"Fixed": ["B"]})
    data["trunk_fixes"] = [{"bug_id": "bug-AB12", "trunk_disposition": "trunk_not_affected", "reason": "仅维护线"}]
    spec.write_text(json.dumps(data))
    payload(apply(python_exe, repo, spec, "1.2.1"))
    from mdf_core.foundation.yamlutil import read_frontmatter
    meta, _ = read_frontmatter(repo / "changes/1.2.1/CHANGE.md")
    assert {row["bug_id"] for row in meta["trunk_fixes"]} == {"bug-CD34", "bug-AB12"}


def test_unrelated_unreconciled_record_does_not_block_current_version(python_exe, tmp_path):
    repo = repository(tmp_path)
    head = change(repo)
    git(repo, "tag", "v1.3.0")
    unrelated = repo / "changes/unreleased/unrelated/CHANGE.md"
    unrelated.parent.mkdir(parents=True)
    unrelated.write_text(child(["另一项在途成果"]).replace("feature/alpha", "feature/unrelated").replace("fixed: []", "fixed: [bug-AB12]"))
    commit(repo)
    work = prepare(python_exe, repo)
    before = (work / unrelated.relative_to(repo)).read_bytes()
    payload(apply(python_exe, work, spec_file(tmp_path, work, head)))
    assert (work / unrelated.relative_to(repo)).read_bytes() == before


def test_backmerge_private_tip_blocks_before_pm_source_cleanup(python_exe, tmp_path, monkeypatch):
    from mdf_core.lifecycle import pull_finish
    from mdf_core.foundation.errors import MDFError
    from mdf_core.workspace.gitutil import sibling_worktree
    repo = repository(tmp_path, github=False, pr=True, remote=True)
    head = change(repo); git(repo, "tag", "v1.3.0"); git(repo, "push", "origin", "master", "--tags")
    platform = platform_for(repo, tmp_path, monkeypatch)
    work = prepare(python_exe, repo)
    payload(apply(python_exe, work, spec_file(tmp_path, work, head)))
    source = git(work, "branch", "--show-current").stdout.strip()
    evidence = tmp_path / "evidence.json"; evidence.write_text(json.dumps(proof(work)))
    payload(call(python_exe, work, "finish", "--yolo", "--evidence-file", str(evidence)))
    platform.merge(1, tmp_path)
    original = pull_finish.sync_local
    def interrupt(repo, branch, **kwargs):
        if branch == "develop":
            raise MDFError("远端回合后中断", code="test_interrupted")
        return original(repo, branch, **kwargs)
    with monkeypatch.context() as patch:
        patch.setattr(pull_finish, "sync_local", interrupt)
        assert error_of(call(python_exe, work, "finish", "--yolo", "--evidence-file", str(evidence)))["error"] == "test_interrupted"
    back = sibling_worktree(repo, "codex/backmerge/" + source.removeprefix("pm/"))
    (back / "private.txt").write_text("回合后的私有工作\n"); commit(back)
    assert call(python_exe, work, "finish", "--yolo", "--evidence-file", str(evidence)).returncode != 0
    assert has_ref(repo, f"refs/heads/{source}") and has_ref(tmp_path / "origin.git", f"refs/heads/{source}")


def test_local_push_does_not_recreate_deleted_shared_source(python_exe, tmp_path, monkeypatch):
    from mdf_core.reconciliation import finish
    from mdf_core.foundation.errors import MDFError
    repo = repository(tmp_path, github=False, remote=True)
    git(repo, "switch", "-c", "release/1.3.0")
    head = change(repo); git(repo, "push", "origin", "release/1.3.0")
    prepare(python_exe, repo)
    payload(apply(python_exe, repo, spec_file(tmp_path, repo, head)))
    evidence = tmp_path / "evidence.json"; evidence.write_text(json.dumps(proof(repo)))
    original = finish.git
    def fail_push(repo, *args, **kwargs):
        if "push" in args and "--atomic" in args:
            raise MDFError("推送前中断", code="test_interrupted")
        return original(repo, *args, **kwargs)
    with monkeypatch.context() as patch:
        patch.setattr(finish, "git", fail_push)
        assert error_of(call(python_exe, repo, "finish", "--yolo", "--evidence-file", str(evidence)))["error"] == "test_interrupted"
    remote = tmp_path / "origin.git"
    git(remote, "update-ref", "-d", "refs/heads/release/1.3.0")
    assert call(python_exe, repo, "finish", "--yolo", "--evidence-file", str(evidence)).returncode != 0
    assert not has_ref(remote, "refs/heads/release/1.3.0")


def test_source_lease_rejects_rollback_during_atomic_push(python_exe, tmp_path, monkeypatch):
    from mdf_core.reconciliation import finish
    repo = repository(tmp_path, github=False, remote=True)
    git(repo, "switch", "-c", "release/1.3.0")
    head = change(repo); git(repo, "push", "origin", "release/1.3.0")
    prepare(python_exe, repo)
    payload(apply(python_exe, repo, spec_file(tmp_path, repo, head)))
    evidence = tmp_path / "evidence.json"; evidence.write_text(json.dumps(proof(repo)))
    remote = tmp_path / "origin.git"
    before = git(remote, "rev-parse", "master").stdout.strip()
    original = finish.git
    def race(repo, *args, **kwargs):
        if "push" in args and "--atomic" in args:
            git(remote, "update-ref", "refs/heads/release/1.3.0", before)
        return original(repo, *args, **kwargs)
    monkeypatch.setattr(finish, "git", race)
    assert call(python_exe, repo, "finish", "--yolo", "--evidence-file", str(evidence)).returncode != 0
    assert git(remote, "rev-parse", "master").stdout.strip() == before
    assert git(remote, "rev-parse", "release/1.3.0").stdout.strip() == before


def test_scoped_reference_validation_still_rejects_duplicate_canonical_id(python_exe, tmp_path):
    repo = repository(tmp_path)
    bug = repo / "docs/bugs/bug-CD34-unreleased-timeout.md"
    (bug.parent / "bug-CD34-other-name.md").write_text(bug.read_text())
    git(repo, "switch", "-c", "release/1.3.0")
    head = change(repo)
    prepare(python_exe, repo)
    spec = spec_file(tmp_path, repo, head)
    data = json.loads(spec.read_text()); data["changes"][0]["fixed"] = ["bug-CD34"]; spec.write_text(json.dumps(data))
    result = apply(python_exe, repo, spec)
    assert result.returncode != 0
    assert not (repo / "changes/1.3.0").exists()


def test_invalid_object_cannot_impersonate_an_adr_reference(python_exe, tmp_path):
    repo = repository(tmp_path)
    bug = repo / "docs/bugs/bug-CD34-unreleased-timeout.md"
    bug.write_text(bug.read_text().replace("id: bug-CD34", "id: adr-fake"))
    git(repo, "switch", "-c", "release/1.3.0")
    head = change(repo)
    prepare(python_exe, repo)
    spec = spec_file(tmp_path, repo, head)
    data = json.loads(spec.read_text()); data["changes"][0]["adrs"] = ["adr-fake"]; spec.write_text(json.dumps(data))
    assert apply(python_exe, repo, spec).returncode != 0
    assert not (repo / "changes/1.3.0").exists()
