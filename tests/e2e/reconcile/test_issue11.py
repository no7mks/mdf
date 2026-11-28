"""Gitflow PR 收口必须把固定合入回合 origin/develop，保留冲突与本地私有提交。"""
import json
from pathlib import Path

import pytest

from mdf_test_support import git, payload, run
from support_delivery import commit
from support_reconcile import repository, prepare, spec_file, apply, call, proof
from support_github_flow import has_ref
from test_channels import platform_for


@pytest.mark.parametrize("historical", [False, True])
@pytest.mark.parametrize("conflict", [False, True])
def test_pr_backmerge_updates_remote_without_local_only_commits(python_exe, tmp_path, monkeypatch, historical, conflict):
    repo = repository(tmp_path, github=False, pr=True, remote=True)
    remote = tmp_path / "origin.git"
    if not historical:
        git(repo, "switch", "-c", "release/1.3.0")
    (repo / "src/service.py").write_text("release = True\n")
    commit(repo)
    released = git(repo, "rev-parse", "HEAD").stdout.strip()
    if historical:
        git(repo, "tag", "v1.3.0")
        git(repo, "push", "origin", "master", "--tags")
    platform = platform_for(repo, tmp_path, monkeypatch)
    work = prepare(python_exe, repo)
    payload(apply(python_exe, work, spec_file(tmp_path, work, released)))
    source = git(work, "branch", "--show-current").stdout.strip()
    local = tmp_path / "local-develop"
    git(repo, "worktree", "add", str(local), "develop")
    (local / "private.txt").write_text("用户未共享的工作\n")
    commit(local)
    private = git(local, "rev-parse", "HEAD").stdout.strip()
    if conflict:
        peer = tmp_path / "peer-develop"
        git(tmp_path, "clone", "--branch", "develop", str(remote), str(peer))
        (peer / "src/service.py").write_text("develop = True\n")
        commit(peer)
        git(peer, "push", "origin", "develop")
    evidence = tmp_path / "evidence.json"
    evidence.write_text(json.dumps(proof(work)))
    payload(call(python_exe, work, "finish", "--yolo", "--evidence-file", str(evidence)))
    merged = platform.merge(1, tmp_path)
    result = payload(call(python_exe, work, "finish", "--yolo", "--evidence-file", str(evidence)))["result"]
    if conflict:
        assert not result["completed"]
        back = Path(result["backmerge"]["worktree"])
        git(back, "rev-parse", "--verify", "MERGE_HEAD")
        assert has_ref(remote, f"refs/heads/{source}")
        (back / "src/service.py").write_text("release = True\ndevelop = True\n")
        commit(back, "test: 解决并核验回合冲突")
        result = payload(call(python_exe, work, "finish", "--yolo", "--evidence-file", str(evidence)))["result"]
    assert result["completed"]
    git(remote, "merge-base", "--is-ancestor", merged, "develop")
    assert run(["git", "cat-file", "-e", "develop:private.txt"], cwd=remote).returncode != 0
    git(repo, "merge-base", "--is-ancestor", private, "develop")
    git(repo, "merge-base", "--is-ancestor", merged, "develop")
    assert (local / "private.txt").exists()
    assert not git(repo, "branch", "--list", "codex/backmerge/*").stdout.strip()
