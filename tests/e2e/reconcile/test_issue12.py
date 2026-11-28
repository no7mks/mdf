"""增量补账、对象正文确认与 local source 副作用边界。"""
import json

import pytest

from mdf_test_support import git, payload
from support_reconcile import repository, change, prepare, apply, call, spec_file, proof
from support_delivery import commit
from support_github_flow import error_of, has_ref
from test_history import child
from mdf_core.foundation.yamlutil import read_frontmatter


def test_hotfix_refresh_can_describe_only_new_notes(python_exe, tmp_path):
    repo = repository(tmp_path, github=False)
    git(repo, "switch", "-c", "hotfix/1.2.1")
    head = change(repo, "first")
    prepare(python_exe, repo, "1.2.1")
    spec = spec_file(tmp_path, repo, head)
    data = json.loads(spec.read_text())
    data["changes"][0]["release_notes"] = {"Fixed": ["A"]}
    spec.write_text(json.dumps(data))
    payload(apply(python_exe, repo, spec, "1.2.1"))
    latest = change(repo, "second")
    all_commits = git(repo, "rev-list", "v1.2.0..HEAD").stdout.split()
    omitted = [c for c in all_commits if c != latest]
    data.update(commit=latest, fact=proof(repo), excluded_commits=omitted, exclusions={c: "已由前次记录覆盖" for c in omitted})
    data["changes"][0].update(slug="new-fix", commits=[latest], release_notes={"Fixed": ["B"]})
    spec.write_text(json.dumps(data))
    payload(apply(python_exe, repo, spec, "1.2.1"))
    meta, _ = read_frontmatter(repo / "changes/1.2.1/CHANGE.md")
    assert meta["release_notes"] == {"Fixed": ["A", "B"]}


def test_object_body_confirmation_binds_both_snapshots(python_exe, tmp_path):
    repo = repository(tmp_path)
    path = repo / "changes/unreleased/alpha/CHANGE.md"
    path.parent.mkdir(parents=True)
    path.write_text(child(["A"]).replace("proposals: []", "proposals: [prp-0001]"))
    released = change(repo)
    git(repo, "tag", "v1.3.0")
    proposal = repo / "docs/proposals/prp-0001-service-health.md"
    proposal.write_text(proposal.read_text() + "\n补充回归证据链接。\n")
    commit(repo)
    work = prepare(python_exe, repo)
    spec = spec_file(tmp_path, work, released)
    first = error_of(apply(python_exe, work, spec))
    token = first["details"]["confirmation"]["token"]
    current = work / "docs/proposals/prp-0001-service-health.md"
    current.write_text(current.read_text() + "\n又一次正文改动。\n")
    commit(work)
    data = json.loads(spec.read_text()); data["fact"] = proof(work); spec.write_text(json.dumps(data))
    args = ("--version", "1.3.0", "--release-date", "2026-11-28", "--record-file", str(spec))
    stale = error_of(call(python_exe, work, "apply", *args, "--confirm-object", token))
    assert not (work / "changes/1.3.0").exists()
    fresh = stale["details"]["confirmation"]["token"]
    assert fresh != token
    before = current.read_bytes()
    payload(call(python_exe, work, "apply", *args, "--confirm-object", fresh))
    assert current.read_bytes() == before
    assert fresh in (work / "changes/1.3.0/release-reconciliation.md").read_text()


def test_post_hoc_confirmation_is_about_record_integration(python_exe, tmp_path):
    repo = repository(tmp_path)
    head = change(repo); git(repo, "tag", "v1.3.0")
    work = prepare(python_exe, repo)
    payload(apply(python_exe, work, spec_file(tmp_path, work, head)))
    result = payload(call(python_exe, work, "finish"))["result"]
    assert result["state"] == "awaiting_record_integration_confirmation"


@pytest.mark.parametrize("remote_source", [False, True])
def test_local_release_only_updates_source_when_it_already_exists(python_exe, tmp_path, monkeypatch, remote_source):
    repo = repository(tmp_path, github=False, remote=True)
    git(repo, "switch", "-c", "release/1.3.0")
    released = change(repo)
    if remote_source:
        git(repo, "push", "origin", "release/1.3.0")
    prepare(python_exe, repo)
    payload(apply(python_exe, repo, spec_file(tmp_path, repo, released)))
    evidence = tmp_path / "evidence.json"; evidence.write_text(json.dumps(proof(repo)))
    from mdf_core.reconciliation import finish
    original = finish.tag_release
    seen = []
    def observe(*args, **kwargs):
        seen.append(has_ref(tmp_path / "origin.git", "refs/heads/release/1.3.0"))
        return original(*args, **kwargs)
    monkeypatch.setattr(finish, "tag_release", observe)
    assert payload(call(python_exe, repo, "finish", "--yolo", "--evidence-file", str(evidence)))["result"]["completed"]
    assert seen == [remote_source]


def test_local_cleanup_preserves_concurrently_created_remote_source(python_exe, tmp_path, monkeypatch):
    repo = repository(tmp_path, github=False, remote=True)
    git(repo, "switch", "-c", "release/1.3.0")
    head = change(repo)
    prepare(python_exe, repo)
    payload(apply(python_exe, repo, spec_file(tmp_path, repo, head)))
    source_head = git(repo, "rev-parse", "HEAD").stdout.strip()
    evidence = tmp_path / "evidence.json"
    evidence.write_text(json.dumps(proof(repo)))
    from mdf_core.reconciliation import finish
    original = finish.tag_release
    def create_foreign_ref(*args, **kwargs):
        git(tmp_path / "origin.git", "update-ref", "refs/heads/release/1.3.0", source_head)
        return original(*args, **kwargs)
    monkeypatch.setattr(finish, "tag_release", create_foreign_ref)
    assert payload(call(python_exe, repo, "finish", "--yolo", "--evidence-file", str(evidence)))["result"]["completed"]
    assert git(tmp_path / "origin.git", "rev-parse", "release/1.3.0").stdout.strip() == source_head


def test_body_confirmation_never_overrides_semantic_metadata_change(python_exe, tmp_path):
    repo = repository(tmp_path)
    path = repo / "changes/unreleased/alpha/CHANGE.md"
    path.parent.mkdir(parents=True)
    path.write_text(child(["A"]).replace("proposals: []", "proposals: [prp-0001]"))
    released = change(repo)
    git(repo, "tag", "v1.3.0")
    proposal = repo / "docs/proposals/prp-0001-service-health.md"
    proposal.write_text(proposal.read_text() + "\n新链接。\n")
    commit(repo)
    work = prepare(python_exe, repo)
    spec = spec_file(tmp_path, work, released)
    token = error_of(apply(python_exe, work, spec))["details"]["confirmation"]["token"]
    from mdf_core.foundation.yamlutil import set_frontmatter_field
    current = work / proposal.relative_to(repo)
    current.write_text(set_frontmatter_field(current.read_text(), "title", "另一个目标"))
    commit(work)
    data = json.loads(spec.read_text()); data["fact"] = proof(work); spec.write_text(json.dumps(data))
    result = call(python_exe, work, "apply", "--version", "1.3.0", "--release-date", "2026-11-28",
                  "--record-file", str(spec), "--confirm-object", token)
    assert error_of(result)["error"] == "ambiguous_release"
    assert not (work / "changes/1.3.0").exists()
