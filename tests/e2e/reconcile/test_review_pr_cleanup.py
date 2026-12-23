"""PR cleanup 必须在第一次删除 source 之前持久化恢复点。"""
import json
import pytest

from mdf_test_support import git, mdf, payload
from support_reconcile import repository, change, prepare, spec_file, apply, call, proof
from support_github_flow import error_of
from test_channels import platform_for


def test_pr_cleanup_resumes_when_source_deletion_interrupts(python_exe, tmp_path, monkeypatch):
    from mdf_core.lifecycle import pull_finish
    from mdf_core.foundation.errors import MDFError
    from mdf_core.reconciliation.context import state_path
    repo = repository(tmp_path, github=False, pr=True, remote=True)
    head = change(repo)
    git(repo, "tag", "v1.3.0")
    git(repo, "push", "origin", "master", "--tags")
    platform = platform_for(repo, tmp_path, monkeypatch)
    work = prepare(python_exe, repo)
    source = git(work, "branch", "--show-current").stdout.strip()
    path = state_path(work, source)
    payload(apply(python_exe, work, spec_file(tmp_path, work, head)))
    evidence = tmp_path / "evidence.json"
    evidence.write_text(json.dumps(proof(work)))
    payload(call(python_exe, work, "finish", "--yolo", "--evidence-file", str(evidence)))
    platform.merge(1, tmp_path)
    original = pull_finish.cleanup

    def interrupt(repo, state):
        original(repo, state)
        raise MDFError("PR 删除 source 后中断", code="test_cleanup_interrupted")

    with monkeypatch.context() as patch:
        patch.setattr(pull_finish, "cleanup", interrupt)
        failed = call(python_exe, work, "finish", "--yolo", "--evidence-file", str(evidence))
    assert error_of(failed)["error"] == "test_cleanup_interrupted"
    assert json.loads(path.read_text()).get("cleanup")
    git(repo, "merge-base", "--is-ancestor", "master", "develop")
    assert payload(call(python_exe, work, "finish", "--source", source, "--yolo"))["result"]["completed"]
    assert not work.exists()


def support_sync_pr(python_exe, tmp_path, monkeypatch, *, direct=False):
    repo = repository(tmp_path, pr=True, remote=True)
    git(repo, "branch", "support/1.2", "v1.2.0")
    git(repo, "push", "origin", "support/1.2")
    git(repo, "switch", "-c", "hotfix/1.2.1", "support/1.2")
    head = change(repo)
    platform = platform_for(repo, tmp_path, monkeypatch)
    prepare(python_exe, repo, "1.2.1", "--support", "1.2")
    spec = spec_file(tmp_path, repo, head)
    data = json.loads(spec.read_text())
    data["changes"][0].update(release_notes={"Fixed": ["维护线紧急修复"]}, fixed=["bug-CD34"])
    data["trunk_fixes"] = [{"bug_id": "bug-CD34", "trunk_disposition": "urgent_support_first",
                            "reason": "紧急修复已核验", "released_in": "1.2.1"}]
    spec.write_text(json.dumps(data))
    payload(apply(python_exe, repo, spec, "1.2.1"))
    evidence = tmp_path / "evidence.json"
    evidence.write_text(json.dumps(proof(repo)))
    if direct:
        prepare_sync_pull(repo, platform)
    else:
        payload(call(python_exe, repo, "finish", "--yolo", "--evidence-file", str(evidence)))
    return repo, platform, evidence


def prepare_sync_pull(repo, platform):
    from mdf_core.lifecycle.publish import require_support_merge
    from mdf_core.lifecycle.pull_finish import finish_lock, remote_source_head
    from mdf_core.reconciliation.context import state_path
    from mdf_core.reconciliation.finish import publish_candidate
    from mdf_core.workspace.changelog_sync import prepare as prepare_sync, trunk_policy

    with finish_lock(repo):
        plan = json.loads(state_path(repo).read_text())
        source, target = plan["source"], plan["release_line"]
        head = git(repo, "rev-parse", "HEAD").stdout.strip()
        assert head == plan["record_head"] and remote_source_head(repo, source) is None
        git(repo, "switch", target)
        git(repo, "merge", "--no-ff", "--no-edit", source)
        merged = git(repo, "rev-parse", "HEAD").stdout.strip()
        git(repo, "push", "origin", target)
        git(repo, "switch", source)
        require_support_merge(repo, dict(target=target, head=head, merge_commit=merged))
        state = dict(merge_commit=merged, delete_remote_source=False, source_push_expected=None)
        publish_candidate(repo, plan, state, merged)
        sync = prepare_sync(repo, source, plan["version"], state, trunk_policy(repo))
        assert sync["next_intent"] == "pr"
        git(repo, "push", "origin", sync["source"])
        platform.create(sync["source"], sync["target"], "同步发布记录", "")


@pytest.mark.parametrize("site", ["retained", "removed", "recreated"])
def test_support_sync_after_separate_pm_cleanup(python_exe, tmp_path, monkeypatch, site):
    from mdf_core.reconciliation.context import state_path
    from mdf_core.workspace.gitutil import sibling_worktree
    from mdf_core.workspace.changelog_sync import state_path as sync_path
    repo, platform, evidence = support_sync_pr(python_exe, tmp_path, monkeypatch, direct=site == "recreated")
    merged = platform.merge(1, tmp_path)
    pull = platform.get(1)
    source = pull["source"]
    assert source == "pm/patch-record-1.2.1"
    work = sibling_worktree(repo, source)
    closed = payload(mdf(python_exe, "finish-gitflow", "--repo", str(work)))
    assert closed["completed"] and closed["retained_worktree"] == str(work)
    assert not closed["remote_exists"] and not closed["local_exists"]
    if site == "removed":
        git(repo, "worktree", "remove", str(work))
    assert "sync_cleanup" not in json.loads(state_path(repo).read_text())
    refs = git(platform.remote, "show-ref").stdout
    if site == "recreated":
        from mdf_core.reconciliation import finish
        original = finish.cleanup_state
        ref = "refs/heads/" + source
        git(platform.remote, "update-ref", ref, pull["head"], "0" * 40)
        blocked = call(python_exe, repo, "finish", "--yolo", "--evidence-file", str(evidence))
        failure = error_of(blocked)
        assert failure["error"] == "pull_state_changed" and "远端 source 重新出现" in failure["message"]
        assert git(platform.remote, "rev-parse", ref).stdout.strip() == pull["head"] and work.exists()
        git(platform.remote, "update-ref", "-d", ref, pull["head"])

        def recreate(at, state):
            assert state["source"] == source and state["completed"] and not state["completed_actions"]
            git(platform.remote, "update-ref", ref, pull["head"], "0" * 40)
            original(at, state)

        with monkeypatch.context() as patch:
            patch.setattr(finish, "cleanup_state", recreate)
            blocked = call(python_exe, repo, "finish", "--yolo", "--evidence-file", str(evidence))
        failure = error_of(blocked)
        assert failure["error"] == "pull_state_changed" and "已清理的 PR source 或工作区重新出现" in failure["message"]
        assert git(platform.remote, "rev-parse", ref).stdout.strip() == pull["head"]
        assert work.exists() and not json.loads(sync_path(repo, "1.2.1").read_text()).get("completed")
        git(platform.remote, "update-ref", "-d", ref, pull["head"])
    done = payload(call(python_exe, repo, "finish", "--yolo", "--evidence-file", str(evidence)))["result"]
    assert done["completed"] and not work.exists()
    record = json.loads(sync_path(repo, "1.2.1").read_text())
    assert record["completed"] and record["pull"] == pull["id"] and record["merge_commit"] == merged
    assert payload(call(python_exe, repo, "finish", "--source", "hotfix/1.2.1", "--yolo"))["result"]["already_completed"]
    assert len(platform.pulls) == 1 and git(platform.remote, "show-ref").stdout == refs
    assert not git(repo, "for-each-ref", "refs/heads/" + source).stdout


@pytest.mark.parametrize("advance_trunk", [False, True])
def test_support_sync_cleanup_journal_resumes_before_hotfix_closeout(python_exe, tmp_path, monkeypatch, advance_trunk):
    from mdf_core.lifecycle import pull_finish
    from mdf_core.foundation.errors import MDFError
    from mdf_core.reconciliation.context import state_path
    from mdf_core.workspace.changelog_sync import state_path as sync_path
    from mdf_core.workspace.gitutil import sibling_worktree
    from support_delivery import commit
    repo, platform, evidence = support_sync_pr(python_exe, tmp_path, monkeypatch, direct=advance_trunk)
    pull = platform.get(1)
    source, target = pull["source"], pull["target"]
    assert source == "pm/patch-record-1.2.1" and target == "master"
    work = sibling_worktree(repo, source)
    assert git(work, "branch", "--show-current").stdout.strip() == source
    ref = "refs/heads/" + source
    for site in (repo, platform.remote):
        assert git(site, "rev-parse", ref).stdout.strip() == pull["head"]
    if advance_trunk:
        peer = tmp_path / "peer"
        git(tmp_path, "clone", str(tmp_path / "origin.git"), str(peer))
        bug = peer / "docs/bugs/bug-CD34-unreleased-timeout.md"
        bug.write_text(bug.read_text().replace("status: open", "status: closed\nfixed_in: 1.3.0"))
        commit(peer)
        advanced = git(peer, "rev-parse", "HEAD").stdout.strip()
        git(peer, "push", "origin", "master")
    merged = platform.merge(1, tmp_path)
    path = state_path(repo, "hotfix/1.2.1")
    sync = sync_path(repo, "1.2.1")
    original = pull_finish.cleanup

    def interrupt(repo, state):
        original(repo, state)
        raise MDFError("同步 PR 删除 source 后中断", code="test_cleanup_interrupted")

    with monkeypatch.context() as patch:
        patch.setattr(pull_finish, "cleanup", interrupt)
        failed = call(python_exe, repo, "finish", "--yolo", "--evidence-file", str(evidence))
    error = error_of(failed)
    assert error["error"] == "test_cleanup_interrupted" and error["details"]["blocked_stage"] == "local_cleanup"
    pending = json.loads(path.read_text())
    journal = pending["sync_cleanup"]
    assert journal["pull_id"] == pull["id"] == 1 and journal["repo_id"] == pull["repo_id"]
    assert journal["source"] == source and journal["target"] == target and journal["head"] == pull["head"]
    assert journal["merge_commit"] == merged and journal["worktree"] == str(work)
    assert not pending.get("completed") and not json.loads(sync.read_text()).get("completed")
    assert not git(work, "branch", "--show-current").stdout.strip()
    assert git(work, "rev-parse", "HEAD").stdout.strip() == pull["head"]
    for site in (repo, platform.remote):
        assert not git(site, "for-each-ref", ref).stdout

    done = payload(call(python_exe, repo, "finish", "--yolo", "--evidence-file", str(evidence)))["result"]
    closed = json.loads(path.read_text())
    assert done["completed"] and closed["completed"] and "sync_cleanup" not in closed
    assert "1.2.1" in git(repo, "show", "master:CHANGELOG.md").stdout
    assert not work.exists() and platform.pulls == [dict(pull, state="merged", merge_commit=merged)]
    record = json.loads(sync.read_text())
    assert record["completed"] and record["pull"] == pull["id"] and record["merge_commit"] == merged
    assert record["branch"] == source and record["target"] == target
    for site in (repo, platform.remote):
        assert not git(site, "for-each-ref", ref).stdout
        assert git(site, "rev-parse", target).stdout.strip() == merged
    if advance_trunk:
        assert git(repo, "rev-parse", merged + "^1").stdout.strip() == advanced
