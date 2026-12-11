"""复核记录与真实 index、独立 CI、工作区和冲突的交互。"""
import json

import pytest

from mdf_core.foundation.paths import EVIDENCE_LOCK
from mdf_core.inspection.evidence_lock import parse
from mdf_core.reviewing.fact_context import fact_context
from mdf_test_support import git, mdf, payload, run
from test_commit_fact_audit import commit, repository

A = "docs/system/interfaces/api.md"
B = "docs/system/interfaces/shared.md"
SRC = "src/shared.py"


def setup(tmp_path):
    repo, _ = repository(tmp_path)
    (repo / SRC).write_text("initial\n")
    for doc in (A, B):
        (repo / doc).write_text((repo / A).read_text().replace("src/service.py", SRC))
    base = commit(repo)
    (repo / SRC).write_text("changed\n")
    return repo, base, commit(repo)


def lock(python, repo, action, *args):
    return mdf(python, "evidence-lock", action, "--repo", str(repo), *args)


def record(python, repo, head, doc=B, ref=SRC):
    return lock(python, repo, "record", "--head", head, "--document", doc, "--evidence", ref)


def test_atomic_commit_and_independent_checkout(python_exe, tmp_path):
    repo, base, head = setup(tmp_path)
    initial = (repo / B).read_bytes()
    path = repo / EVIDENCE_LOCK
    payload(record(python_exe, repo, head, A))
    (repo / A).write_text((repo / A).read_text() + "\n改写。\n")
    assert lock(python_exe, repo, "prune").returncode == 1
    git(repo, "add", A)
    before = git(repo, "diff", "--cached").stdout
    payload(record(python_exe, repo, head))
    assert not payload(record(python_exe, repo, head))["changed"]
    assert payload(lock(python_exe, repo, "prune", "--dry-run"))["records"] == 1
    assert len(parse(path.read_bytes())) == 2
    payload(lock(python_exe, repo, "prune"))
    assert list(parse(path.read_bytes())) == [(B, SRC, "content")]
    assert git(repo, "diff", "--cached").stdout == before
    commit(repo)
    ci = tmp_path / "ci"
    git(repo, "worktree", "add", "--detach", str(ci), "HEAD")
    assert (ci / B).read_bytes() == initial
    for command, args in (("fact-audit", ["--scope", "branch", "--base", base]), ("fact-audit", ["--against", base]),
                          ("fact-audit", ["--quick", "--against", base]), ("fact-audit", ["--scope", "full"]),
                          ("fact-audit", ["--scope", "paths", "--document-path", B]), ("validate", ["--level", "strict"])):
        result = mdf(python_exe, command, "--repo", str(ci), *args)
        assert result.returncode == 0, result.stdout
        data = json.loads(result.stdout)
        body = data.get("result", {}).get("audit", data)
        assert not [f for f in body["findings"] if f["code"] == "evidence.stale"]
    assert not git(ci, "status", "--porcelain").stdout


@pytest.mark.parametrize("ref", [".", ".mdf", EVIDENCE_LOCK, "src/../.mdf", "../outside", "src/service.py"])
def test_rejects_unsafe_or_undeclared_inputs(python_exe, tmp_path, ref):
    repo, base, head = setup(tmp_path)
    assert record(python_exe, repo, base).returncode == 1
    assert record(python_exe, repo, head, ref=ref).returncode == 1
    assert not (repo / EVIDENCE_LOCK).exists()


@pytest.mark.parametrize("change", ["untracked", "dirty", "invalid", "deleted", "doc", "source", "wrong_oid"])
def test_against_cannot_hide_stale(python_exe, tmp_path, change):
    repo, base, head = setup(tmp_path)
    path = repo / EVIDENCE_LOCK
    payload(record(python_exe, repo, head))
    if change != "untracked":
        before = commit(repo)
        if change == "deleted":
            path.unlink()
            commit(repo)
            base = before
        elif change in {"source", "doc"}:
            (repo / (B if change == "doc" else SRC)).write_text((repo / (B if change == "doc" else SRC)).read_text() + "drift\n")
            assert record(python_exe, repo, before).returncode == 1
        elif change == "wrong_oid":
            row = json.loads(path.read_text().splitlines()[1])
            path.write_text(path.read_text().replace(row["document_oid"], "0" * 40))
            commit(repo)
            base = before
        else:
            data = path.read_text()
            path.write_text(data + "broken" if change == "invalid" else data.replace(": ", ":"))
    ctx = fact_context(repo, base)
    assert B in ctx["document_paths"]
    findings = ctx["audit"]["findings"]
    assert any(f["code"] == "evidence.stale" and f["path"] == B for f in findings)
    assert any(f["code"] == "evidence_lock.invalid" for f in findings) == (change in {"untracked", "dirty", "invalid"})


def test_merge_resolves_union_against_staged_tree(python_exe, tmp_path):
    repo, _, head = setup(tmp_path)
    git(repo, "branch", "other")
    payload(record(python_exe, repo, head, A))
    ours = commit(repo)
    git(repo, "checkout", "other")
    payload(record(python_exe, repo, head, B))
    commit(repo)
    assert run(["git", "merge", "--no-ff", ours], cwd=repo).returncode != 0
    assert git(repo, "ls-files", "-u").stdout
    assert payload(lock(python_exe, repo, "resolve"))["records"] == 2
    assert not git(repo, "ls-files", "-u").stdout
    assert list(parse(git(repo, "show", ":" + EVIDENCE_LOCK).stdout.encode())) == [(A, SRC, "content"), (B, SRC, "content")]
    (repo / A).write_text("rewritten")
    git(repo, "add", A)
    assert payload(lock(python_exe, repo, "resolve"))["records"] == 1
    assert list(parse(git(repo, "show", ":" + EVIDENCE_LOCK).stdout.encode())) == [(B, SRC, "content")]


@pytest.mark.parametrize("change", ["add", "delete", "edit", "mode"])
def test_directory_oid_invalidates_on_tree_changes(python_exe, tmp_path, change):
    repo, _, _ = setup(tmp_path)
    (repo / B).write_text((repo / B).read_text().replace(SRC, "src"))
    commit(repo)
    (repo / SRC).write_text("directory\n")
    head = commit(repo)
    payload(record(python_exe, repo, head, ref="src"))
    base = commit(repo)
    assert not any(f["path"] == B for f in fact_context(repo, head)["audit"]["findings"])
    if change == "add":
        (repo / "src/new").touch()
    elif change == "delete":
        (repo / SRC).unlink()
    elif change == "edit":
        (repo / SRC).write_text("new\n")
    else:
        (repo / SRC).chmod(0o755)
    commit(repo)
    findings = fact_context(repo, base)["audit"]["findings"]
    assert any(f["code"] == "evidence.stale" and f["path"] == B for f in findings)


def test_gitlink_lock_uses_commit_oid(python_exe, tmp_path):
    repo, base, head = setup(tmp_path)
    (repo / B).write_text((repo / B).read_text().replace(SRC, "vendor/lib"))
    (repo / "vendor/lib").mkdir(parents=True)
    git(repo, "add", B)
    git(repo, "update-index", "--add", "--cacheinfo", f"160000,{base},vendor/lib")
    git(repo, "commit", "-m", "test: 添加 gitlink")
    git(repo, "update-index", "--cacheinfo", f"160000,{head},vendor/lib")
    git(repo, "commit", "-m", "test: 更新 gitlink")
    changed = git(repo, "rev-parse", "HEAD").stdout.strip()
    payload(record(python_exe, repo, changed, ref="vendor/lib"))
    git(repo, "add", EVIDENCE_LOCK)
    git(repo, "commit", "-m", "test: 复核 gitlink")
    assert parse((repo / EVIDENCE_LOCK).read_bytes())[B, "vendor/lib", "content"][1] == head
    assert not [f for f in fact_context(repo, changed)["audit"]["findings"] if f.get("path") == B]
    git(repo, "update-index", "--cacheinfo", f"160000,{changed},vendor/lib")
    git(repo, "commit", "-m", "test: 再次更新依赖")
    assert any(f["code"] == "evidence.stale" and f["path"] == B for f in fact_context(repo, changed)["audit"]["findings"])


def test_lock_staged_then_restored_worktree_still_dirty(python_exe, tmp_path):
    repo, base, head = setup(tmp_path)
    payload(record(python_exe, repo, head))
    commit(repo)
    path = repo / EVIDENCE_LOCK
    original = path.read_bytes()
    path.write_text("bad\n")
    git(repo, "add", EVIDENCE_LOCK)
    path.write_bytes(original)
    findings = fact_context(repo, base)["audit"]["findings"]
    assert any(f["code"] == "evidence_lock.invalid" for f in findings)
    assert any(f["code"] == "evidence.stale" and f["path"] == B for f in findings)


def test_orphan_is_silent_and_prunable(python_exe, tmp_path):
    repo, _, head = setup(tmp_path)
    payload(record(python_exe, repo, head))
    base = commit(repo)
    (repo / B).write_text((repo / B).read_text() + "\n正文已变。\n")
    commit(repo)
    result = mdf(python_exe, "fact-audit", "--repo", str(repo), "--against", base, "--quick")
    assert result.returncode == 0, result.stdout
    assert payload(lock(python_exe, repo, "prune", "--dry-run"))["records"] == 0
    assert payload(lock(python_exe, repo, "prune"))["changed"]
    assert not payload(lock(python_exe, repo, "prune"))["changed"]


def test_squash_same_tree_and_lock_idempotence(python_exe, tmp_path):
    repo, base, head = setup(tmp_path)
    payload(record(python_exe, repo, head))
    original = commit(repo)
    git(repo, "checkout", "-b", "squashed", base)
    git(repo, "merge", "--squash", original)
    git(repo, "commit", "-m", "test: 合并等价内容")
    merged = git(repo, "rev-parse", "HEAD").stdout.strip()
    assert not payload(record(python_exe, repo, merged))["changed"]
    findings = fact_context(repo, base)["audit"]["findings"]
    assert any(f["code"] == "evidence.stale" and f["path"] == A for f in findings)
    assert not any(f.get("path") == B for f in findings)


def test_symlink_and_record_reference_are_rejected(python_exe, tmp_path):
    repo, _, head = setup(tmp_path)
    (repo / EVIDENCE_LOCK).symlink_to(repo / SRC)
    assert record(python_exe, repo, head).returncode == 1
    (repo / B).write_text((repo / B).read_text().replace(SRC, EVIDENCE_LOCK))
    result = mdf(python_exe, "fact-audit", "--repo", str(repo), "--scope", "full")
    codes = {f["code"] for f in json.loads(result.stdout)["findings"]}
    assert {"evidence_lock.invalid", "evidence.record"} <= codes


def test_generated_source_stale_remains_blocking(python_exe, tmp_path):
    repo, _, _ = setup(tmp_path)
    script = repo / "generate"
    script.write_text("#!/bin/sh\n")
    script.chmod(0o755)
    path = repo / B
    path.write_text(path.read_text().replace("evidence:", f"generated:\n  source: {SRC}\n  generator: generate\nevidence:"))
    base = commit(repo)
    (repo / SRC).write_text("generated input\n")
    head = commit(repo)
    payload(record(python_exe, repo, head))
    commit(repo)
    findings = fact_context(repo, base)["audit"]["findings"]
    assert [f["code"] for f in findings if f.get("path") == B] == ["generated.stale"]


def test_sha256_tree_and_independent_audit(python_exe, tmp_path):
    from mdf_test_support import copy_fixture

    repo = copy_fixture(tmp_path)
    git(repo, "init", "--object-format=sha256", "-b", "main")
    base = commit(repo)
    (repo / "src/service.py").write_text("new\n")
    head = commit(repo)
    payload(record(python_exe, repo, head, A, "src/service.py"))
    assert payload(lock(python_exe, repo, "prune", "--dry-run"))["records"] == 1
    assert all(len(oid) == 64 for oid in parse((repo / EVIDENCE_LOCK).read_bytes())[A, "src/service.py", "content"])
    commit(repo)
    assert not [f for f in fact_context(repo, base)["audit"]["findings"] if f.get("path") == A]


@pytest.mark.parametrize("case", ["invalid_utf8", "conflict_drift", "normal_drift"])
def test_resolve_preserves_lock_and_index_on_rejection(python_exe, tmp_path, case):
    repo, _, head = setup(tmp_path)
    path = repo / EVIDENCE_LOCK
    git(repo, "branch", "other")
    payload(record(python_exe, repo, head, A))
    if case == "invalid_utf8":
        path.write_bytes(path.read_bytes() + b"\xff\n")
    ours = commit(repo)
    if case != "normal_drift":
        git(repo, "checkout", "other")
        payload(record(python_exe, repo, head, B))
        commit(repo)
        assert run(["git", "merge", "--no-ff", ours], cwd=repo).returncode != 0
        assert git(repo, "ls-files", "-u").stdout
    if case != "invalid_utf8":
        (repo / A).unlink()
    original = path.read_bytes()
    index = git(repo, "ls-files", "--stage").stdout
    result = lock(python_exe, repo, "resolve")
    assert result.returncode == 1
    error = json.loads(result.stderr.splitlines()[-1])
    assert error["error"] == "evidence_lock.invalid"
    assert ("JSONL" if case == "invalid_utf8" else "暂存") in error["message"]
    assert path.read_bytes() == original
    assert git(repo, "ls-files", "--stage").stdout == index
