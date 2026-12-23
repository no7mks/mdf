"""support hotfix 真实收敛入口保持 Bug 真源只在 trunk。"""
from mdf_test_support import *  # noqa: F403
from support_github_flow import github_flow_repo, error_of
from support_delivery import commit
from support_release_flow import analyze_history


def prepare_hotfix(python_exe, tmp_path, *, slug=False, protected_link=False, pr=False, version="1.2.1"):
    repo, remote = github_flow_repo(tmp_path, origin=True, pr=pr)
    if protected_link:
        prp = repo / "docs/proposals" / PRP_NAME
        prp.write_text(prp.read_text().replace("status: ready", "status: released\nreleased_in: 1.2.0"))
        bug = repo / "docs/bugs" / BUG_NAME
        bug.write_text(bug.read_text() + f"\n[已发布规划](../proposals/{PRP_NAME})\n")
        commit(repo)
    git(repo, "tag", "-a", "v1.2.0", "-m", "1.2.0 已发布")
    # tag 内保留 unrelated unreleased Bug，trunk 此后才登记本次 Bug。
    path = repo / "docs/bugs/bug-EF56-support-timeout.md"
    path.write_text((repo / "docs/bugs" / BUG_NAME).read_text().replace(BUG_ID, "bug-EF56"))
    commit(repo)
    git(repo, "push", "origin", "master", "--tags")
    name_args = ("--name", "support-timeout") if slug else ("--version", version)
    started = payload(mdf(python_exe, "start", "--repo", str(repo), "--kind", "hotfix",
                          *name_args, "--objectives-file", str(write_work_objectives(tmp_path))))
    work = Path(started["worktree"])
    seed_verify_branch(python_exe, work)
    from mdf_core.lifecycle.delivery_state import locate
    objective = locate(work)[0] / "objectives.md"
    before, after = objective.read_text().split("- [ ] catch-up", 1)
    objective.write_text(before.replace("[ ]", "[x]") + "- [ ] catch-up" + after)
    commit(work)
    analyze_history(work)
    sync = payload(mdf(python_exe, "catch-up", "--repo", str(work)))
    payload(mdf(python_exe, "catch-up", "--repo", str(work), "--complete", "--reviewed-head", sync["head"],
                "--summary", "同名远端增量验收通过"))
    change = {"fixed": ["bug-EF56"], "release_notes": {"Fixed": ["修复维护线超时"]},
              "body": "维护线修复已验收。", "evidence": {"tests": [], "commands": ["python -m pytest"], "artifacts": []},
              "trunk_fixes": [{"bug_id": "bug-EF56", "trunk_disposition": "urgent_support_first", "reason": "维护线紧急修复"}]}
    return repo, remote, work, change


def test_support_consolidate_keeps_bug_truth_on_trunk(python_exe, tmp_path):
    repo, remote, work, change = prepare_hotfix(python_exe, tmp_path)
    baseline = git(work, "rev-parse", "HEAD").stdout.strip()
    payload(mdf(python_exe, "consolidate", "--repo", str(work), "--release-date", "2026-11-21",
                "--hotfix-change-json", json.dumps(change)))
    assert git(work, "diff", baseline, "HEAD", "--", "docs/bugs").stdout == ""
    assert not (work / "docs/bugs/bug-EF56-support-timeout.md").exists()
    assert "status: open" in (work / "docs/bugs" / BUG_NAME).read_text()
    root = work / "changes/1.2.1/CHANGE.md"
    assert "bug-EF56" in root.read_text() and "trunk_fixes:" in root.read_text()
    git(work, "checkout", "--detach")
    payload(mdf(python_exe, "check", "--profile", "entry", "--repo", str(work)))


def consolidate_hotfix(python_exe, work, change):
    return payload(mdf(python_exe, "consolidate", "--repo", str(work), "--release-date", "2026-11-21",
                       "--hotfix-change-json", json.dumps(change)))


def advance_trunk(repo, remote):
    old = git(repo, "rev-parse", "master").stdout.strip()
    path = repo / "docs/bugs/bug-EF56-support-timeout.md"
    path.write_text(path.read_text().replace("status: open", "status: fixed"))
    commit(repo)
    git(repo, "push", "origin", "master")
    return old


def test_merge_rechecks_remote_trunk_before_push(python_exe, tmp_path):
    repo, remote, work, change = prepare_hotfix(python_exe, tmp_path)
    consolidate_hotfix(python_exe, work, change)
    old = advance_trunk(repo, remote)
    # 本地 trunk 故意回到旧 open 记录；门禁必须看 origin。
    git(repo, "reset", "--hard", old)
    failed = mdf(python_exe, "merge", "--repo", str(work))
    assert error_of(failed)["error"] == "trunk_first_required"
    assert git(remote, "branch", "--list", "support/1.2").stdout == ""
    assert not git(remote, "tag", "--list", "v1.2.1").stdout.strip()


def test_published_support_retries_after_trunk_status_changes(python_exe, tmp_path):
    repo, remote, work, change = prepare_hotfix(python_exe, tmp_path)
    consolidate_hotfix(python_exe, work, change)
    merged = payload(mdf(python_exe, "merge", "--repo", str(work)))["merge_commit"]
    advance_trunk(repo, remote)
    payload(mdf(python_exe, "check", "--profile", "entry", "--repo", str(work)))
    payload(mdf(python_exe, "publish", "--repo", str(work)))
    payload(mdf(python_exe, "finish-gitflow", "--repo", str(work)))
    args = ("--repo", str(repo), "--source", "hotfix/1.2.1")
    assert payload(mdf(python_exe, "publish", *args))["release_head"] == merged
    assert payload(mdf(python_exe, "publish", *args))["release_head"] == merged


def test_support_rejects_extra_fixed_closure_before_writes(python_exe, tmp_path):
    _repo, _remote, work, change = prepare_hotfix(python_exe, tmp_path)
    extra = [{"id": "bug-EF56", "resolution": "fixed", "fixed_in": "1.2.1"},
             {"id": BUG_ID, "resolution": "fixed", "fixed_in": "1.2.1"}]
    failed = mdf(python_exe, "consolidate", "--repo", str(work), "--release-date", "2026-11-21",
                 "--hotfix-change-json", json.dumps(change), "--closures-json", json.dumps(extra))
    assert error_of(failed)["error"] == "trunk_first_required"
    assert git(work, "status", "--porcelain").stdout == ""


def test_slug_hotfix_review_base_uses_published_tag(python_exe, tmp_path):
    _repo, _remote, work, change = prepare_hotfix(python_exe, tmp_path, slug=True)
    consolidate_hotfix(python_exe, work, change)
    merged = payload(mdf(python_exe, "merge", "--repo", str(work)))["merge_commit"]
    payload(mdf(python_exe, "publish", "--repo", str(work)))
    payload(mdf(python_exe, "finish-gitflow", "--repo", str(work)))
    published = payload(mdf(python_exe, "publish", "--repo", str(work), "--source", "hotfix/support-timeout"))
    from mdf_core.reviewing.context import context
    result = context(work, source="hotfix/support-timeout", head=merged, policy_ref=merged)
    assert result["delivery_base"] == published["release_head"]
    assert result["review_plan"]["left"] == result["delivery_base"] and result["review_plan"]["head"] == merged


@pytest.mark.parametrize("mutation", ["unknown", "duplicate", "unmatched", "wrong_identity"])
def test_detached_support_doctor_rejects_invalid_trunk_reference(python_exe, tmp_path, mutation):
    _repo, _remote, work, change = prepare_hotfix(python_exe, tmp_path)
    from mdf_core.inspection.validate_records import validate_record_references

    # detached 校验读取归档后的 Change 和交付身份。完整 consolidate 交接由上面的 trunk 真源用例覆盖。
    payload(mdf(python_exe, "release-closeout", "--repo", str(work), "--release-date", "2026-11-21",
                "--hotfix-change-json", json.dumps(change)))
    commit(work)
    root = work / "changes/1.2.1/CHANGE.md"
    text = root.read_text()
    assert "修复维护线超时" in text
    if mutation == "unknown":
        root.write_text(text.replace("bug-EF56", "bug-GH78"))
    elif mutation == "duplicate":
        root.write_text(text.replace('  - bug_id: "bug-EF56"', '  - bug_id: "bug-EF56"\n    released_in: "1.2.1"\n  - bug_id: "bug-EF56"'))
    elif mutation == "unmatched":
        root.write_text(text.replace('bug_id: "bug-EF56"', 'bug_id: "bug-GH78"'))
    else:
        identity = work / "changes/1.2.1/delivery.json"
        data = json.loads(identity.read_text())
        data["base_branch"] = "master"
        identity.write_text(json.dumps(data))
    commit(work)
    git(work, "checkout", "--detach")
    head = git(work, "rev-parse", "HEAD").stdout
    findings = []
    validate_record_references(work, findings)
    missing = "bug-GH78" if mutation == "unknown" else "bug-EF56"
    assert [(item.code, item.path, item.message) for item in findings] == [
        ("change.record_missing", "changes/1.2.1/CHANGE.md", f"Unknown fixed record: {missing}"),
    ]
    assert git(work, "rev-parse", "HEAD").stdout == head
    assert not git(work, "status", "--porcelain").stdout

    git(work, "revert", "--no-edit", "HEAD")
    assert not git(work, "branch", "--show-current").stdout.strip()
    restored = []
    validate_record_references(work, restored)
    assert restored == []


def test_support_rejects_rewrite_of_protected_bug_link(python_exe, tmp_path):
    _repo, _remote, work, change = prepare_hotfix(python_exe, tmp_path, protected_link=True)
    failed = mdf(python_exe, "consolidate", "--repo", str(work), "--release-date", "2026-11-21",
                 "--hotfix-change-json", json.dumps(change))
    assert error_of(failed)["error"] == "bug_source_forbidden"
    assert git(work, "status", "--porcelain").stdout == ""
    assert (work / "docs/proposals" / PRP_NAME).is_file()
    assert not (work / "changes/1.2.1").exists()


@pytest.mark.parametrize("slug", [False, True])
def test_support_archive_proof_binds_original_owner_and_page(python_exe, tmp_path, slug):
    from mdf_core.foundation.errors import MDFError
    from mdf_core.lifecycle.delivery_state import locate, read_json
    from mdf_core.reviewing.materials import material_gap, proof_path
    _, _, repo, change = prepare_hotfix(python_exe, tmp_path, slug=slug)
    parent = git(repo, 'rev-parse', 'HEAD').stdout.strip()
    result = consolidate_hotfix(python_exe, repo, change)
    head = result['head']
    _, data = locate(repo)
    path = proof_path(repo, data, head)
    proof = read_json(path)
    release = proof['release']
    assert release['version'] == '1.2.1' and release['destination'] == 'changes/1.2.1'
    assert release['target'] == 'support/1.2' and release['notes']['input'] is None
    assert release['notes']['output']['path'] == 'changes/1.2.1/release-notes-1.2.1.html'
    assert not any(row['path'].startswith('docs/bugs/') for row in proof['steps'][0]['rows'])
    if slug:
        assert release['resolution']['source'] == 'patch' and release['resolution']['base_ref'] == 'support/1.2'
    material_gap(repo, parent, head, data)
    original = path.read_bytes()
    path.write_text(json.dumps(dict(proof, expected_tree='0' * 40)))
    with pytest.raises(MDFError) as error:
        material_gap(repo, parent, head, data)
    assert error.value.details['reason'] == 'proof_digest'
    path.write_bytes(original)
    material_gap(repo, parent, head, data)


def test_version_choice_bound_before_archive_and_rejects_foreign_line(python_exe, tmp_path, monkeypatch):
    from mdf_core.lifecycle import consolidation
    from mdf_core.lifecycle.delivery_state import locate, read_json
    from mdf_core.reviewing.materials import proof_path
    _, _, work, change = prepare_hotfix(python_exe, tmp_path, slug=True)
    ledger, _ = locate(work)
    before = (ledger / 'delivery.json').read_bytes()
    assert mdf(python_exe, 'delivery', 'resolve-version', '--repo', str(work), '--version', '2.0.1').returncode
    assert (ledger / 'delivery.json').read_bytes() == before
    validate = consolidation.validate_candidate

    def advance_tag(repo, source, head):
        result = validate(repo, source, head)
        git(repo, 'tag', 'v1.2.9', 'v1.2.0^{commit}')
        return result

    monkeypatch.setattr(consolidation, 'validate_candidate', advance_tag)
    result = consolidate_hotfix(python_exe, work, change)
    proof = read_json(proof_path(work, locate(work)[1], result['head']))
    selected = proof['release']['resolution']
    assert selected['version'] == '1.2.1' and 'v1.2.9' not in selected['tag_inputs']
    assert selected['tag_inputs']['v1.2.0'] == git(work, 'rev-parse', 'refs/tags/v1.2.0').stdout.strip()


def test_support_bug_copy_is_read_only_before_close(python_exe, tmp_path):
    _, _, work, _ = prepare_hotfix(python_exe, tmp_path, slug=True)
    bug = work / 'docs/bugs' / BUG_NAME
    bug.write_text(bug.read_text().replace('status: open', 'status: fixed'))
    commit(work)
    before = bug.read_bytes()
    denied = mdf(python_exe, 'bug', 'close', BUG_ID, '--repo', str(work), '--fixed-in', '1.2.1')
    assert error_of(denied)['error'] == 'bug_source_forbidden'
    assert bug.read_bytes() == before
