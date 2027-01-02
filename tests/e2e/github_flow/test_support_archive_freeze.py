"""已登记审查后，consolidate 自动归档可直接通过首次冻结合流。"""
from mdf_test_support import *  # noqa: F403
from support_delivery import commit
from support_github_flow import error_of
from support_hub import boundary_receipt, sha
from support_release_flow import prepared_release
from support_review import shard
from test_support_consolidate import prepare_hotfix, consolidate_hotfix
from mdf_core.foundation.errors import MDFError
from mdf_core.lifecycle.delivery_state import digest, locate, read_json, write_json
from mdf_core.lifecycle.release_commits import entries
from mdf_core.lifecycle.target_integration import state_path
from mdf_core.reviewing.evidence import EvidenceSession
from mdf_core.reviewing.evidence_verify import require_same_evidence
from mdf_core.reviewing.history import instance_pointer, receipt_digest
from mdf_core.reviewing.local_context import closing_only
from mdf_core.reviewing.materials import material_gap

ARCHIVE = "changes/1.2.1"


def record_review(exe, work, run):
    (work / "src/fix.py").write_text("fixed = True\n")
    commit(work)
    args = ("review-packet", "--repo", str(work), "--output-dir", str(run))
    payload(mdf(exe, *args))
    for file in run.glob("shard-*.json"):
        packet = read_json(file)
        row = shard(packet["slot"], packet["rules_sha256"], assigned=packet["assigned_previous_findings"])
        row["packet_sha256"] = packet["packet_sha256"]
        write_json(run / "reports" / (row["slot_id"] + ".json"), row)
    if payload(mdf(exe, *args, "--stage", "boundary"))["result"]["boundary_required"]:
        write_json(run / "reports/boundary.json", boundary_receipt(read_json(run / "boundary-packet.json")))
    left = read_json(run / "plan.json")["left"]
    recorded = payload(mdf(exe, "review-record", "--repo", str(work), "--against", left, "--head", sha(work), "--run-dir", str(run)))
    assert recorded["result"]["recorded"]
    return instance_pointer(work, locate(work)[1])


def integrate(exe, work, pointer, *, incremental=False):
    args = ("incremental-integration", "--repo", str(work))
    result = payload(mdf(exe, *args))
    assert result["completed"] is not incremental
    if incremental:
        result = payload(mdf(exe, *args, "--complete", "--reviewed-head", result["head"], "--summary", "版本材料已验收"))
    assert result["completed"] and result["head"] == sha(work)
    data = locate(work)[1]
    assert read_json(state_path(work, data["branch"]))["review_snapshot"]["parent_sha256"] == digest(pointer)
    assert instance_pointer(work, data) == pointer


def append(path, text):
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text((path.read_text() if path.exists() else "") + text)


def rejected(work, left):
    with pytest.raises(MDFError) as caught:
        material_gap(work, left, sha(work), locate(work)[1])
    assert caught.value.code == "invalid_review_report"
    return caught.value.details["reason"], caught.value.details["path"]


@pytest.mark.parametrize("slug", [False, True])
def test_reviewed_hotfix_archive_freezes_and_merges(python_exe, tmp_path, slug):
    _repo, remote, work, change = prepare_hotfix(python_exe, tmp_path, slug=slug)
    root, data = locate(work)
    (root / "delivery-summary.md").write_text("# 交付总结\n\n见 [变更记录](../../../CHANGELOG.md)。\n")
    pointer = record_review(python_exe, work, tmp_path / "full")
    receipts = receipt_digest(tmp_path / "full")
    reviewed = sha(work)
    append(root / "code-review.md", "\n结论：通过。\n")
    commit(work)
    kept = {name: (root / name).read_bytes() for name in ("code-review.md", "verification-report.json")}
    closed = sha(work)
    if slug:
        payload(mdf(python_exe, "delivery", "resolve-version", "--repo", str(work)))
        commit(work)
    base = sha(work)
    consolidate_hotfix(python_exe, work, change)
    moved = git(work, "diff", "--no-renames", "--name-only", base, "HEAD").stdout.split()
    assert {".mdf/manifest.yaml", f"changes/unreleased/{data['slug']}/delivery.json", f"{ARCHIVE}/delivery.json"} <= set(moved)
    assert "(../../CHANGELOG.md)" in (work / ARCHIVE / "delivery-summary.md").read_text()
    assert closing_only(work, reviewed, closed)
    if slug:
        replace(work / "CHANGELOG.md", "修复维护线超时", "修复维护线请求超时")
        commit(work)
        polished = sha(work)
        payload(mdf(python_exe, "consolidate", "--repo", str(work), "--incremental"))
        assert git(work, "diff", "--name-only", polished, "HEAD").stdout.split() == [f"{ARCHIVE}/release-notes-1.2.1.html"]
    integrate(python_exe, work, pointer, incremental=slug)
    head = sha(work)
    merged = payload(mdf(python_exe, "merge", "--repo", str(work)))["merge_commit"]
    assert git(remote, "rev-parse", "support/1.2").stdout.strip() == merged
    assert git(remote, "show", "-s", "--format=%P", merged).stdout.split()[1] == head
    assert receipt_digest(tmp_path / "full") == receipts
    for name, raw in kept.items():
        assert (work / ARCHIVE / name).read_bytes() == raw


def test_archive_gap_rejects_smuggled_or_mismatched_changes(python_exe, tmp_path):
    _repo, _remote, work, change = prepare_hotfix(python_exe, tmp_path)
    index = work / "docs/README.md"
    append(index, "- [目标](../changes/unreleased/1.2.1/objectives.md)\n")
    (locate(work)[0] / "rollout.md").write_text("# 上线\n")
    record_review(python_exe, work, tmp_path / "full")
    base = sha(work)
    consolidate_hotfix(python_exe, work, change)
    archived, data = sha(work), locate(work)[1]
    assert f"(../{ARCHIVE}/objectives.md)" in index.read_text()
    passes = []
    for phase in ("A", "B"):
        with EvidenceSession(work, phase=phase) as session:
            material_gap(work, base, archived, data)
            passes.append(session)
    require_same_evidence(*passes)
    manifest, root = work / ".mdf/manifest.yaml", work / ARCHIVE

    def amend():
        git(work, "add", "--all")
        git(work, "commit", "--amend", "--no-edit")

    # 同一提交内润色 CHANGELOG 并修改其他允许材料。
    replace(work / "CHANGELOG.md", "修复维护线超时", "修复维护线请求超时")
    for name in ("delivery-summary.md", "fact-audit.md", "verification-report.json", "rollout.md"):
        append(root / name, "\n")
    append(work / ".mdf/evidence.lock", "\n")
    append(work / "docs/system/overview.md", "\n已发布。\n")
    append(work / "docs/proposals" / PRP_NAME, "\n已核对。\n")
    amend()
    material_gap(work, base, sha(work), data)

    def ledger():
        write_json(root / "delivery.json", {**read_json(root / "delivery.json"), "needs_design": True})

    cases = [
        (lambda: append(manifest, "\ncloseout:\n  mode: pr\n  provider: github\n"), ("config", ".mdf/manifest.yaml")),
        (lambda: (root / "CHANGE.md").unlink(), ("config", ".mdf/manifest.yaml")),
        (lambda: replace(root / "CHANGE.md", 'previous_version: "1.2.0"', 'previous_version: "1.1.0"'), ("config", ".mdf/manifest.yaml")),
        (lambda: replace(root / "CHANGE.md", "source_branch: hotfix/1.2.1", "source_branch: hotfix/other"), ("config", ".mdf/manifest.yaml")),
        (lambda: replace(manifest, '"1.2.1"', '"1.2.2"'), ("config", ".mdf/manifest.yaml")),
        (ledger, ("config", ".mdf/manifest.yaml")),
        (lambda: append(work / "src/fix.py", "extra = 1\n"), ("foreign", "src/fix.py")),
        (lambda: append(work / "tests/test_extra.py", "extra = 1\n"), ("foreign", "tests/test_extra.py")),
        (lambda: append(root / "extra.md", "夹带\n"), ("foreign", f"{ARCHIVE}/extra.md")),
        (lambda: append(work / "changes/1.1.0/CHANGE.md", "夹带\n"), ("foreign", "changes/1.1.0/CHANGE.md")),
        (lambda: append(index, "夹带\n"), ("foreign", "docs/README.md")),
        (lambda: append(work / "AGENTS.md", "夹带\n"), ("foreign", "AGENTS.md")),
    ]
    for mutate, expected in cases:
        git(work, "reset", "--hard", archived)
        mutate()
        amend()
        assert rejected(work, base) == expected

    git(work, "reset", "--hard", archived)
    append(root / "extra.md", "夹带\n")
    commit(work)
    assert rejected(work, base) == ("foreign", f"{ARCHIVE}/extra.md")
    git(work, "reset", "--hard", archived)
    replace(manifest, '"1.2.1"', '"1.2.2"')
    commit(work)
    assert rejected(work, base) == ("config", ".mdf/manifest.yaml")
    git(work, "reset", "--hard", archived)
    append(work / "src/fix.py", "extra = 1\n")
    git(work, "add", "--all")
    git(work, "commit", "--amend", "--no-edit")
    payload(mdf(python_exe, "consolidate", "--repo", str(work)))
    error = error_of(mdf(python_exe, "incremental-integration", "--repo", str(work)))
    assert error["error"] == "invalid_review_report" and error["details"]["path"] == "src/fix.py"


def test_reviewed_release_archive_freezes(python_exe, tmp_path, monkeypatch):
    _repo, _remote, work, _ = prepared_release(python_exe, tmp_path, monkeypatch, consolidate=False)
    root, bug = work / "changes/unreleased/1.3.0", work / "docs/bugs" / BUG_NAME
    replace(bug, "status: closed\nfixed_in: 1.3.0", "status: fixed")
    notes = (root / "release-notes.json").read_text()
    (root / "release-notes.json").unlink()
    pointer = record_review(python_exe, work, tmp_path / "full")
    left = sha(work)
    payload(mdf(python_exe, "bug", "close", BUG_ID, "--fixed-in", "1.3.0", "--repo", str(work)))
    closed = bug.read_text()
    bug.write_text(closed + "\n夹带\n")
    commit(work)
    assert rejected(work, left) == ("foreign", f"docs/bugs/{BUG_NAME}")
    bug.write_text(closed)
    (root / "bug-close.md").write_text(f"# Bug close\n\n{BUG_ID} 复现与审查通过。\n")
    (root / "release-reconciliation.md").write_text("# 发布区间核对\n\n已核对原始平台记录。\n")
    append(work / "changes/unreleased/service-health/CHANGE.md", "\n已核对。\n")
    git(work, "add", "--all")
    git(work, "commit", "--amend", "--no-edit")
    span = entries(work, git(work, "rev-parse", "v1.2.0^{commit}").stdout.strip(), sha(work))
    span["commits"] = [{"sha": row["sha"], "disposition": "excluded", "reason": "测试提交"} for row in span["commits"] if not row["children"]]
    payload(mdf(python_exe, "consolidate", "--repo", str(work), "--release-date", "2026-11-20", "--commit-notes-json", json.dumps(span)))
    archive = work / "changes/1.3.0"
    assert (archive / "commit-notes.json").is_file() and (work / "docs/bugs/archive/1.3" / BUG_NAME).is_file()
    (archive / "release-notes.json").write_text(notes)
    commit(work)
    payload(mdf(python_exe, "consolidate", "--repo", str(work), "--incremental"))
    assert (archive / "release-notes-1.3.0.html").is_file()
    material_gap(work, left, sha(work), locate(work)[1])
    payload(mdf(python_exe, "publish", "--repo", str(work)))
    integrate(python_exe, work, pointer)
