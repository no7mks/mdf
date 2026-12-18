"""并行 PR 的冷启动核验，使用真实 Git remote 与离线 GitHub API。"""
from copy import deepcopy
import json
import shutil

import pytest

from mdf_core.lifecycle import pull_finish, pull_watch
from mdf_core.foundation import waiting
from mdf_core.foundation.errors import MDFError
from mdf_core.integrations.forge import Forge


class Offline(Forge):
    def __init__(self, repo, source, head, merge):
        super().__init__(repo, {"host": "github.com", "project": "team/project", "provider": "github"})
        repository = {"id": 99, "full_name": "team/project"}
        self.raw = dict(number=1, merged=True, state="closed", html_url="https://github.com/team/project/pull/1",
                        merge_commit_sha=merge, head=dict(ref=source, sha=head, repo=repository),
                        base=dict(ref="develop", repo=repository))

    def api(self, endpoint):
        assert endpoint == self.endpoint + "/1", endpoint
        return self.raw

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
        write_change(work, source, root.name, fixed=True)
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
    platform.merge(1, tmp_path)
    pull = platform.get(1)
    merge = pull["merge_commit"]
    base, head = git(remote, "rev-parse", merge + "^1", merge + "^2").stdout.split()
    gate = Offline(repo, source, head, merge)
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
    assert payload(mdf(python_exe, "pr-watch", *args))["status"] == "merged"


@pytest.fixture(scope="module")
def merged_template(python_exe, tmp_path_factory):
    # 每个 worker 只生成一次双 PR 历史。先解开模板的 worktree，避免副本引用同一 Git common dir。
    with pytest.MonkeyPatch.context() as patch:
        repo, remote, work, gate = parallel(python_exe, tmp_path_factory.mktemp("parallel"), patch)
    git(repo, "worktree", "remove", str(work))
    return repo, remote, gate


@pytest.fixture
def case(python_exe, tmp_path, monkeypatch, merged_template):
    original, bare, template = merged_template
    repo = shutil.copytree(original, tmp_path / "repo", symlinks=True)
    remote = shutil.copytree(bare, tmp_path / "origin.git", symlinks=True)
    git(repo, "remote", "set-url", "origin", str(remote))
    gate = deepcopy(template)
    gate.repo = repo
    pull = gate.get(1)
    work = tmp_path / "repo-worktrees" / pull["source"]
    git(repo, "worktree", "add", str(work), pull["source"])
    for module in (pull_finish, pull_watch):
        monkeypatch.setattr(module, "Forge", lambda *_: gate)
        monkeypatch.setattr(module, "origin", lambda *_: gate.identity)

    def call(entry, *args):
        return mdf(python_exe, entry, "--repo", str(repo), "--source", pull["source"], "--pull", "1", *args)

    return repo, remote, work, gate, call


@pytest.mark.parametrize("platform", ["open", "closed", "merged"])
@pytest.mark.parametrize("shape", ["equal", "side", "revert"])
def test_reachable_before_platform_checks(case, platform, shape):
    repo, remote, work, forge, call = case
    pull = forge.get(1)
    head = pull["head"]
    forge.raw.update(state="open" if platform == "open" else "closed", merged=platform == "merged", merge_commit_sha=head)
    base = git(remote, "rev-parse", "develop^1").stdout.strip()
    tip = head
    if shape == "side":
        tip = git(remote, "commit-tree", head + "^{tree}", "-p", head, "-p", base, "-m", "侧链").stdout.strip()
    if shape == "revert":
        tip = git(remote, "commit-tree", base + "^{tree}", "-p", head, "-m", "还原内容").stdout.strip()
    git(remote, "update-ref", "refs/heads/develop", tip)
    for entry in ("pr-watch", "pr"):
        result = payload(call(entry))
        assert result["status"] == "merged" and result["merge_commit"] is None
        assert result["pull_request"]["state"] == platform and result["target_tip"] == tip
    result = payload(call("finish-gitflow"))
    assert result["completed"] and result["merge_commit"] is None
    assert result["remote_deleted"] and not result["local_exists"]
    assert "remote_deleted" in result["completed_actions"]


def test_advanced_and_dirty_owner_blocks_only_writes(case):
    repo, remote, work, forge, call = case
    before = git(repo, "rev-parse", "develop").stdout
    (work / "later").write_text("保留")
    assert payload(call("pr-watch"))["status"] == "merged"
    assert error_of(call("finish-gitflow"))["details"]["status"] == "merged"
    commit(work)
    assert payload(call("pr"))["preserve_new_work"]
    assert error_of(call("finish-gitflow"))["details"]["completed_actions"] == []
    assert git(repo, "rev-parse", "develop").stdout == before
    assert git(remote, "rev-parse", forge.get(1)["source"]).stdout.strip() == forge.get(1)["head"]


def test_explicit_watch_cold_clone(case, python_exe, tmp_path):
    repo, remote, work, forge, call = case
    cold = tmp_path / "cold"
    git(tmp_path, "clone", "--single-branch", "--branch", "master", str(remote), str(cold))
    pull = forge.get(1)
    args = ("--repo", str(cold), "--source", pull["source"], "--pull", "1")
    assert payload(mdf(python_exe, "pr-watch", *args, "--head", pull["head"]))["status"] == "merged"
    assert error_of(mdf(python_exe, "pr", *args))["error"] == "missing_source_anchor"
    assert not git(cold, "for-each-ref", "refs/heads/" + pull["source"]).stdout


def test_gitlab_squash_is_conclusive(case, monkeypatch):
    repo, remote, work, forge, call = case
    pull = forge.get(1)
    old = git(remote, "rev-parse", "develop^1").stdout.strip()
    git(remote, "update-ref", "refs/heads/develop", old)
    forge.github = False
    forge.raw = dict(iid=1, source_branch=pull["source"], target_branch="develop", web_url="https://gitlab.invalid/1",
                     sha=pull["head"], state="merged", source_project_id=1, target_project_id=1, squash_commit_sha=old)
    monkeypatch.setattr(pull_watch, "sleep", lambda _: pytest.fail("无需重试"))
    for entry in ("pr-watch", "pr", "finish-gitflow"):
        assert error_of(call(entry))["error"] == "head_not_in_target"


def test_replication_delay(case, monkeypatch):
    repo, remote, work, forge, call = case
    merge = forge.get(1)["merge_commit"]
    git(remote, "update-ref", "refs/heads/develop", merge + "^1")
    waits = []
    monkeypatch.setattr(pull_watch, "sleep", waits.append)
    assert error_of(call("pr-watch"))["error"] == "head_not_in_target"
    assert waits == [15, 30]
    monkeypatch.setattr(pull_watch, "sleep", lambda _: git(remote, "update-ref", "refs/heads/develop", merge))
    assert payload(call("pr-watch"))["status"] == "merged"


def test_real_graph_and_shallow_boundary(case, monkeypatch, tmp_path):
    from mdf_core.lifecycle.pull_history import contains
    repo, remote, work, forge, call = case
    assert payload(call("pr"))["status"] == "merged"
    head, tip = forge.get(1)["head"], forge.get(1)["merge_commit"]
    base = git(repo, "rev-parse", tip + "^1").stdout.strip()
    graft = tmp_path / "graft"
    graft.write_text(f"{base} {head}\n")
    monkeypatch.setenv("GIT_GRAFT_FILE", str(graft))
    assert not contains(repo, head, base)
    shallow = tmp_path / "shallow"
    shallow.write_text(tip + "\n")
    monkeypatch.setenv("GIT_SHALLOW_FILE", str(shallow))
    with pytest.raises(MDFError, match="浅边界"):
        contains(repo, head, tip)
    shallow.write_text(base + "\n")
    assert contains(repo, head, tip)


@pytest.mark.parametrize("receipt", [{"review_bound": True}, {"accepted_head": "b" * 40}, {"pending": True}, {"conflicts": ["a.py"]}])
def test_review_receipt_blocks_cleanup_only(case, receipt):
    from mdf_core.lifecycle.target_integration import state_path
    from mdf_core.lifecycle.delivery_state import write_json

    repo, remote, work, forge, call = case
    pull = forge.get(1)
    path = state_path(repo, pull["source"])
    before = git(repo, "rev-parse", "develop").stdout
    write_json(path, dict(base=pull["head"], **receipt))
    assert payload(call("pr-watch"))["status"] == payload(call("pr"))["status"] == "merged"
    blocked = error_of(call("finish-gitflow"))["details"]
    assert blocked["delivery_succeeded"] and not blocked["completed_actions"]
    assert git(repo, "rev-parse", "develop").stdout == before
    assert git(remote, "rev-parse", pull["source"]).stdout.strip() == pull["head"]
    assert git(work, "branch", "--show-current").stdout.strip() == pull["source"]
    write_json(path, dict(base=pull["head"], accepted_head=pull["head"]))
    assert payload(call("finish-gitflow"))["completed"]


def test_two_parent_head_is_not_its_own_merge(case):
    repo, remote, work, forge, call = case
    pull = forge.get(1)
    base = git(remote, "rev-parse", "develop^1").stdout.strip()
    git(work, "fetch", "origin", "develop")
    git(work, "merge", "--no-ff", "--no-edit", base)
    new = git(work, "rev-parse", "HEAD").stdout.strip()
    git(work, "push", "origin", pull["source"])
    git(remote, "update-ref", "refs/heads/develop", new)
    forge.raw["head"]["sha"] = forge.raw["merge_commit_sha"] = new
    from support_delivery import seed_consolidation
    seed_consolidation(work)
    for entry in ("pr-watch", "pr", "finish-gitflow"):
        result = payload(call(entry))
        assert result["merge_commit"] is None
        assert result.get("delivery", result)["status"] == "merged"
