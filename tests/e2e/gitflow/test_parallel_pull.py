"""并行 PR 的冷启动核验，使用真实 Git remote 与离线 GitHub API。"""
import json

import pytest

from mdf_core.lifecycle import pull_finish, pull_watch
from mdf_core.foundation import waiting
from support_gate import Gate
from support_github_flow import error_of

from mdf_test_support import git, mdf, payload
from support_delivery import commit, write_change
from support_pull import prepare


def parallel(python_exe, tmp_path, monkeypatch, ledger=True):
    repo, remote, work, platform = prepare(python_exe, tmp_path, monkeypatch, "adhoc")
    source = "adhoc/service-health" if ledger else "chore/docs"
    if not ledger:
        root = work / "changes/unreleased/service-health"
        (root / "delivery.json").unlink()
        (root / "objectives.md").unlink()
        git(work, "branch", "-m", source)
        write_change(work, source, root.name)
        commit(work)
        moved = work.parent.parent / source
        moved.parent.mkdir(exist_ok=True)
        git(repo, "worktree", "move", str(work), str(moved))
        work = moved
    git(work, "push", "origin", source)
    platform.create(source, "develop", "", "")
    peer = tmp_path / "peer"
    git(tmp_path, "clone", "--branch", "develop", str(remote), str(peer))
    git(peer, "switch", "-c", "other")
    (peer / "other").write_text("并行交付")
    commit(peer)
    git(peer, "switch", "develop")
    git(peer, "merge", "--no-ff", "--no-edit", "other")
    git(peer, "push")
    tree = git(remote, "merge-tree", "--write-tree", "develop", source).stdout.strip()
    platform.merge(1, tmp_path)
    pull = platform.get(1)
    merge = pull["merge_commit"]
    base, head = git(remote, "rev-parse", merge + "^1", merge + "^2").stdout.split()
    gate = Gate(repo, source, base, head, merge, tree)
    for module in (pull_finish, pull_watch):
        monkeypatch.setattr(module, "Forge", lambda *_: gate)
        monkeypatch.setattr(module, "origin", lambda *_: gate.identity)
    return repo, remote, work, gate


@pytest.mark.parametrize("ledger", [True, False])
def test_parallel_pull(python_exe, tmp_path, monkeypatch, ledger):
    repo, remote, work, gate = parallel(python_exe, tmp_path, monkeypatch, ledger)
    pull = gate.get(1)
    peer = tmp_path / "platform-1"
    (peer / "later").write_text("再次前进")
    commit(peer)
    git(peer, "push")
    tip = git(peer, "rev-parse", "HEAD").stdout.strip()
    args = ("--repo", str(repo), "--source", pull["source"], "--pull", "1")
    assert payload(mdf(python_exe, "pr", *args))["status"] == "merged"
    assert payload(mdf(python_exe, "pr-watch", *args))["status"] == "merged"
    assert git(repo, "rev-parse", "develop").stdout.strip() != tip
    assert git(work, "branch", "--show-current").stdout.strip() == pull["source"]
    for _ in range(2):
        result = payload(mdf(python_exe, "finish-gitflow", *args))
        assert result["completed"] and result["retained_worktree"] == str(work)
        assert git(repo, "rev-parse", "develop").stdout.strip() == tip
        assert git(work, "rev-parse", "HEAD").stdout.strip() == pull["head"]
        assert not git(work, "branch", "--show-current").stdout.strip()
        for where in (repo, remote):
            assert not git(where, "for-each-ref", f"refs/heads/{pull['source']}").stdout
        assert payload(mdf(python_exe, "pr", *args))["status"] == "merged"


@pytest.fixture
def case(python_exe, tmp_path, monkeypatch):
    repo, remote, work, gate = parallel(python_exe, tmp_path, monkeypatch)
    pull = gate.get(1)

    def call(entry, *args):
        return mdf(python_exe, entry, "--repo", str(repo), "--source", pull["source"], "--pull", "1", *args)

    return repo, remote, work, gate, call


@pytest.mark.parametrize("delay", ["missing", "pending", "dispatch", "push", "expired", "short"])
def test_watch_window(case, monkeypatch, delay):
    repo, remote, work, gate, call = case
    clock = [1000]
    sleeps = []
    statuses = gate.statuses
    if delay in {"missing", "expired", "short"}:
        gate.statuses = []
    elif delay == "pending":
        statuses[0]["state"] = "pending"
    else:
        run = gate.run if delay == "dispatch" else gate.push
        run.update(status="queued", conclusion=None)
    code = "verified_merge_status_missing" if not gate.statuses else "ci_pending"
    for command in ("pr", "finish-gitflow"):
        assert error_of(call(command))["error"] == code

    def advance(seconds):
        sleeps.append(seconds)
        clock[0] += seconds
        if delay not in {"expired", "short"}:
            gate.statuses = statuses
            statuses[0]["state"] = "success"
            for run in (gate.run, gate.push):
                run.update(status="completed", conclusion="success")

    monkeypatch.setattr(waiting.time, "time", lambda: clock[0])
    monkeypatch.setattr(pull_watch, "sleep", advance)
    result = call("pr-watch", "--timeout", "10" if delay == "short" else "3600")
    if delay in {"expired", "short"}:
        assert error_of(result)["error"] == "verified_merge_status_missing"
        assert sum(sleeps) == (10 if delay == "short" else 75)
    else:
        assert payload(result)["status"] == "merged"
        assert sleeps == [15]


@pytest.mark.parametrize("problem,code", [
    ("old", "candidate_tree_missing"), ("edited", "comment_edited"), ("wrong_tree", "candidate_tree_mismatch"),
    ("attempt", "dispatch_attempt_stale"), ("actor", "pull_state_changed"), ("wrong_repo", "pull_state_changed"),
    ("pending", "pull_state_changed"), ("accepted", "pull_state_changed"), ("detached", "pull_state_changed"),
    ("dirty", "pull_state_changed"), ("remote", "pull_state_changed"), ("local", "pull_state_changed"),
    ("source", "pull_state_changed"), ("target", "pull_state_changed"), ("number", "pull_state_changed"),
    ("wrong_parent", "invalid_pull_merge"), ("single", "invalid_pull_merge"), ("off_chain", "pull_state_changed"),
    ("failed", "ci_failed"),
])
def test_preserve_on_rejection(case, problem, code):
    repo, remote, work, gate, call = case
    pull = gate.get(1)
    source, head, merge = pull["source"], pull["head"], pull["merge_commit"]
    body = gate.comment["body"]
    marker = body.splitlines()[1]
    if problem == "old":
        gate.comment["body"] = body.replace(marker + "\n", "")
    elif problem == "edited":
        gate.graph["lastEditedAt"] = gate.time
    elif problem == "wrong_tree":
        gate.comment["body"] = body.replace(marker, f"<!-- ig-candidate-tree:v1:{'a'*40} -->")
    elif problem == "attempt":
        gate.run.update(run_attempt=2)
    elif problem == "actor":
        gate.raw.update(merged_by=dict(login="human", type="User"))
    elif problem == "wrong_repo":
        gate.raw["head"]["repo"] = dict(gate.repository, id=7)
    elif problem in ("pending", "accepted"):
        from mdf_core.lifecycle import consolidation, target_integration
        path = consolidation.record_path(repo, source) if problem == "pending" else target_integration.state_path(repo, source)
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(json.dumps(dict(head=head, pending=True) if problem == "pending" else dict(accepted_head=merge)))
    elif problem in ("detached", "dirty"):
        git(work, "checkout", "--detach", "HEAD^" if problem == "detached" else head)
        if problem == "dirty":
            (work / "dirty").write_text("保留")
    elif problem in ("remote", "local"):
        git(remote if problem == "remote" else repo, "update-ref", f"refs/heads/{source}", merge if problem == "remote" else head + "^")
    elif problem == "source":
        gate.raw["head"]["ref"] = "adhoc/else"
    elif problem == "target":
        gate.raw["base"]["ref"] = "master"
    elif problem == "number":
        gate.raw["number"] = 2
    elif problem == "wrong_parent":
        gate.raw["head"]["sha"] = gate.run["head_sha"]
    elif problem == "single":
        gate.raw["merge_commit_sha"] = head
    elif problem == "off_chain":
        side = git(remote, "commit-tree", merge + "^{tree}", "-p", head, "-p", merge, "-m", "test: 侧链").stdout.strip()
        git(remote, "update-ref", "refs/heads/develop", side)
    elif problem == "failed":
        gate.jobs[10][1]["conclusion"] = "failure"

    def state():
        return (git(repo, "for-each-ref", "refs/heads").stdout, git(remote, "show-ref").stdout,
                git(work, "branch", "--show-current").stdout, git(work, "status", "--porcelain").stdout)

    before = state()
    result = error_of(call("finish-gitflow"))
    assert result["error"] == code
    details = result["details"]
    assert details["pull_id"] == gate.raw["number"] and details["source"] == source and details["target"] == "develop"
    assert details["M"] and details["tree_m"] and "人工" in details["guidance"]
    assert details["reason"] == code and "T" in details and "S" in details
    assert state() == before


def test_explicit_head_only_authorizes_watch(case):
    repo, remote, work, gate, call = case
    source, head = gate.raw["head"]["ref"], gate.raw["head"]["sha"]
    assert error_of(call("pr-watch", "--head", "0"*40))["error"] == "pull_state_changed"
    git(repo, "worktree", "remove", str(work))
    git(repo, "update-ref", "-d", f"refs/heads/{source}", head)
    assert error_of(call("pr-watch"))["error"] == "missing_source_anchor"
    assert payload(call("pr-watch", "--head", head))["status"] == "merged"
    assert error_of(call("finish-gitflow"))["error"] == "missing_source_anchor"
    assert git(remote, "rev-parse", source).stdout.strip() == head
    git(remote, "update-ref", "-d", f"refs/heads/{source}", head)
    assert "均已不存在" in error_of(call("finish-gitflow"))["message"]


def test_same_tree_receipt_and_detached_anchor(case):
    repo, remote, work, gate, call = case
    source, head = gate.raw["head"]["ref"], gate.raw["head"]["sha"]
    from mdf_core.lifecycle.consolidation import record_path
    from mdf_core.lifecycle.parallel_pull import check_anchor
    from mdf_core.lifecycle.target_integration import state_path
    path = record_path(repo, source)
    path.write_text(json.dumps({"head": head}))
    same = git(repo, "commit-tree", head + "^{tree}", "-p", head, "-p", head + "^", "-m", "test: 零 diff 合回").stdout.strip()
    git(work, "checkout", "--detach", same)
    git(repo, "update-ref", f"refs/heads/{source}", same, head)
    incremental = state_path(repo, source)
    original = incremental.read_text()
    incremental.write_text(json.dumps({"base": head, "accepted_head": same}))
    check_anchor(repo, source, same)
    incremental.write_text(original)
    git(work, "checkout", "--detach", head)
    git(repo, "update-ref", "-d", f"refs/heads/{source}", same)
    assert payload(call("finish-gitflow"))["completed"]
    assert not git(remote, "for-each-ref", f"refs/heads/{source}").stdout


def test_gitlab_keeps_integrated_same_tree_rule(case):
    repo, remote, work, gate, call = case
    manifest = repo / ".mdf/manifest.yaml"
    manifest.write_text(manifest.read_text().replace("provider: github", "provider: gitlab"))
    commit(repo)
    source, head = gate.raw["head"]["ref"], gate.raw["head"]["sha"]
    raw = dict(iid=1, web_url="https://gitlab.example/team/project/-/merge_requests/1",
               source_project_id=1, target_project_id=1, state="merged", detailed_merge_status="merged",
               source_branch=source, target_branch="develop", sha=head, merge_commit_sha=gate.raw["merge_commit_sha"])

    def api(path):
        if path == gate.endpoint + "/1":
            return raw
        assert path.partition("?")[0].endswith(("/notes", "/pipelines", "/reviewers"))
        return []

    gate.github = False
    gate.endpoint = "projects/team%2Fproject/merge_requests"
    gate.api = api
    for entry in ("pr-watch", "pr", "finish-gitflow"):
        assert error_of(call(entry))["error"] == "target_not_integrated"
    base = git(repo, "rev-parse", "develop").stdout.strip()
    same = git(remote, "commit-tree", head + "^{tree}", "-p", base, "-p", head, "-m", "test: 同树合并").stdout.strip()
    git(remote, "update-ref", "refs/heads/develop", same)
    raw["merge_commit_sha"] = same
    for entry in ("pr-watch", "pr", "finish-gitflow"):
        assert payload(call(entry))["status"] == ("completed" if entry == "finish-gitflow" else "merged")


@pytest.mark.parametrize("where", ["local", "remote"])
def test_race_during_evidence_read(case, where):
    repo, remote, work, gate, call = case
    source, head = gate.raw["head"]["ref"], gate.raw["head"]["sha"]
    dest = repo if where == "local" else remote
    tip = git(dest, "commit-tree", head + "^{tree}", "-p", head, "-m", "test: 并发前进").stdout.strip()
    target = git(repo, "rev-parse", "develop").stdout
    api = gate.api

    def advance(path, *args):
        if path == "graphql":
            git(dest, "update-ref", f"refs/heads/{source}", tip, head)
        return api(path, *args)

    gate.api = advance
    assert error_of(call("finish-gitflow"))["error"] == "pull_state_changed"
    assert git(repo, "rev-parse", "develop").stdout == target
    assert git(work, "branch", "--show-current").stdout.strip() == source
    for path in (repo, remote):
        assert git(path, "rev-parse", source).stdout.strip() == (tip if path == dest else head)


@pytest.mark.parametrize("change", ["omitted", "extra"])
def test_changed_merge_tree_preserves_parents(case, change):
    repo, remote, work, gate, call = case
    merge = gate.raw["merge_commit_sha"]
    base, head = gate.run["head_sha"], gate.raw["head"]["sha"]
    if change == "extra":
        peer = repo.parent / "platform-1"
        (peer / "extra").write_text("额外改动")
        commit(peer)
        git(peer, "push")
        tree = "develop^{tree}"
    else:
        tree = head + "^{tree}"
    altered = git(remote, "commit-tree", tree, "-p", base, "-p", head, "-m", "test: 改变合并结果").stdout.strip()
    assert altered != merge
    git(remote, "update-ref", "refs/heads/develop", altered)
    gate.raw["merge_commit_sha"] = altered
    assert error_of(call("finish-gitflow"))["error"] == "candidate_tree_mismatch"
    assert git(work, "rev-parse", "HEAD").stdout.strip() == head
    assert git(remote, "rev-parse", gate.raw["head"]["ref"]).stdout.strip() == head
