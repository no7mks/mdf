"""新发布入口与提交前引用校验，不以历史补账绕过发布。"""
import json

import pytest

from mdf_test_support import git, payload
from support_delivery import commit
from support_reconcile import repository, change, prepare, apply, call, spec_file, proof
from support_github_flow import has_ref
from test_history import child


def test_fresh_release_at_trunk_is_published_not_post_hoc(python_exe, tmp_path):
    repo = repository(tmp_path, remote=True)
    released = change(repo)
    git(repo, "push", "origin", "master")
    git(repo, "switch", "-c", "release/1.3.0")
    plan = payload(call(python_exe, repo, "inspect"))["result"]
    assert plan["record_mode"] == "ledgerless"
    prepare(python_exe, repo)
    payload(apply(python_exe, repo, spec_file(tmp_path, repo, released)))
    evidence = tmp_path / "evidence.json"
    evidence.write_text(json.dumps(proof(repo)))
    assert payload(call(python_exe, repo, "finish", "--yolo", "--evidence-file", str(evidence)))["result"]["completed"]
    assert has_ref(tmp_path / "origin.git", "refs/tags/v1.3.0")


def test_lazy_support_is_read_only_in_inspect_and_created_in_prepare(python_exe, tmp_path):
    repo = repository(tmp_path, remote=True)
    git(repo, "switch", "-c", "hotfix/1.2.1", "v1.2.0")
    plan = payload(call(python_exe, repo, "inspect", "--support", "1.2"))["result"]
    assert plan["record_mode"] == "ledgerless"
    assert plan["previous_version"] == "1.2.0"
    assert not has_ref(repo, "refs/heads/support/1.2")
    prepare(python_exe, repo, "1.2.1", "--support", "1.2")
    assert has_ref(repo, "refs/heads/support/1.2")
    head = change(repo)
    spec = spec_file(tmp_path, repo, head)
    data = json.loads(spec.read_text())
    data["changes"][0]["release_notes"] = {"Fixed": ["修复维护线行为"]}
    spec.write_text(json.dumps(data))
    payload(apply(python_exe, repo, spec, "1.2.1"))
    evidence = tmp_path / "evidence.json"
    evidence.write_text(json.dumps(proof(repo)))
    from support_github_flow import error_of
    first = call(python_exe, repo, "finish", "--yolo", "--evidence-file", str(evidence))
    assert error_of(first)["error"] == "integration_required"
    assert not has_ref(tmp_path / "origin.git", "refs/tags/v1.2.1")
    data["commit"] = git(repo, "rev-parse", "HEAD").stdout.strip()
    data["fact"] = proof(repo)
    data["changes"][0]["commits"] = git(repo, "rev-list", "v1.2.0..HEAD").stdout.split()
    spec.write_text(json.dumps(data))
    payload(apply(python_exe, repo, spec, "1.2.1"))
    evidence.write_text(json.dumps(proof(repo)))
    assert payload(call(python_exe, repo, "finish", "--yolo", "--evidence-file", str(evidence)))["result"]["completed"]
    assert has_ref(tmp_path / "origin.git", "refs/heads/support/1.2")


@pytest.mark.parametrize("reference", ["unknown-bug", "unknown-adr", "duplicate-bug", "missing-trunk-fixes"])
def test_apply_rejects_invalid_references_before_writing(python_exe, tmp_path, reference):
    repo = repository(tmp_path)
    support = reference == "missing-trunk-fixes"
    version = "1.2.1" if support else "1.3.0"
    if support:
        git(repo, "switch", "-c", "support/1.2", "v1.2.0")
    else:
        git(repo, "switch", "-c", "release/1.3.0")
    if reference == "duplicate-bug":
        path = repo / "docs/bugs/bug-CD34-unreleased-timeout.md"
        path.write_text(path.read_text().replace("status: open", "status: rejected\nreject-reason: duplicate\nduplicate_of: bug-AB12"))
    head = change(repo)
    if support:
        git(repo, "tag", "v1.2.1")
        git(repo, "switch", "master")
    work = prepare(python_exe, repo, version, *(["--support", "1.2"] if support else []))
    spec = spec_file(tmp_path, work, head)
    data = json.loads(spec.read_text())
    item = data["changes"][0]
    if reference == "unknown-adr":
        item["adrs"] = ["adr-does-not-exist"]
    else:
        item["fixed"] = ["bug-AB12" if reference == "unknown-bug" else "bug-CD34"]
    if support:
        item["release_notes"] = {"Fixed": ["维护线修复"]}
    spec.write_text(json.dumps(data))
    before = git(work, "rev-parse", "HEAD").stdout
    assert apply(python_exe, work, spec, version).returncode != 0
    assert git(work, "rev-parse", "HEAD").stdout == before
    assert not (work / "changes" / version).exists()
    assert not git(work, "status", "--porcelain").stdout


@pytest.mark.parametrize("archived", [False, True])
def test_ledgerless_release_accepts_all_canonical_terminal_outcomes(python_exe, tmp_path, archived):
    repo = repository(tmp_path, remote=True)
    proposal = repo / "docs/proposals/prp-0001-service-health.md"
    bug = repo / "docs/bugs/bug-CD34-unreleased-timeout.md"
    rejected = repo / "docs/bugs/bug-AB12-rejected-request.md"
    rejected.write_text(bug.read_text().replace("bug-CD34", "bug-AB12").replace("status: open", "status: rejected\nreject-reason: wont-fix"))
    bug.write_text(bug.read_text().replace("status: open", "status: closed\nfixed_in: 1.3.0"))
    proposal.write_text(proposal.read_text().replace("status: ready", "status: released\nreleased_in: 1.3.0"))
    if archived:
        for path in (proposal, bug, rejected):
            target = path.parent / "archive/1.3" / path.name
            target.parent.mkdir(parents=True, exist_ok=True)
            path.rename(target)
    path = repo / "changes/unreleased/alpha/CHANGE.md"
    path.parent.mkdir(parents=True)
    path.write_text(child(["交付已验证的成果"]).replace("proposals: []", "proposals: [prp-0001]")
                    .replace("fixed: []", "fixed: [bug-CD34]").replace("closed: []", "closed: [bug-AB12]"))
    released = change(repo)
    git(repo, "push", "origin", "master")
    git(repo, "switch", "-c", "release/1.3.0")
    prepare(python_exe, repo)
    payload(apply(python_exe, repo, spec_file(tmp_path, repo, released)))
    evidence = tmp_path / "evidence.json"
    evidence.write_text(json.dumps(proof(repo)))
    assert payload(call(python_exe, repo, "finish", "--yolo", "--evidence-file", str(evidence)))["result"]["completed"]


def test_historical_support_accepts_trunk_bug_closed_after_publication(python_exe, tmp_path):
    repo = repository(tmp_path)
    git(repo, "switch", "-c", "support/1.2", "v1.2.0")
    head = change(repo)
    git(repo, "tag", "v1.2.1")
    git(repo, "switch", "master")
    bug = repo / "docs/bugs/bug-CD34-unreleased-timeout.md"
    bug.write_text(bug.read_text().replace("status: open", "status: closed\nfixed_in: 1.3.0"))
    commit(repo)
    work = prepare(python_exe, repo, "1.2.1", "--support", "1.2")
    spec = spec_file(tmp_path, work, head)
    data = json.loads(spec.read_text())
    data["changes"][0].update(fixed=["bug-CD34"], release_notes={"Fixed": ["历史维护线修复"]})
    data["trunk_fixes"] = [{"bug_id": "bug-CD34", "trunk_disposition": "urgent_support_first", "reason": "当时先修维护线"}]
    spec.write_text(json.dumps(data))
    payload(apply(python_exe, work, spec, "1.2.1"))
    from mdf_core.foundation.yamlutil import read_frontmatter
    meta, _ = read_frontmatter(work / "changes/1.2.1/CHANGE.md")
    assert meta["trunk_fixes"][0]["released_in"] == "1.2.1"
    assert "fixed_in: 1.3.0" in (work / bug.relative_to(repo)).read_text()
