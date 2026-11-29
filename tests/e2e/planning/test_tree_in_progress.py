"""Tree 的活动交付范围、跨 ref 去重和历史开工判定。"""
import json
import subprocess

from mdf_test_support import PRP_ID, copy_fixture, git, init_git, mdf, payload, planning_worktree, write_work_objectives
from support_delivery import commit, local_repo
from support_planning import add_prp


def delivery(repo, folder, proposal):
    path = repo / "changes" / folder / "delivery.json"
    path.parent.mkdir(parents=True)
    path.write_text(json.dumps({"proposal": proposal}, indent=2) + "\n")
    return path


def test_tree_counts_uncommitted_and_branch_deliveries_only(python_exe, tmp_path):
    repo = copy_fixture(tmp_path)
    add_prp(repo, "prp-0002", [PRP_ID])
    add_prp(repo, "prp-0003", status="draft")
    delivery(repo, "1.0.0/old", PRP_ID)
    init_git(repo)
    git(repo, "checkout", "-b", "feature/active")
    delivery(repo, "unreleased/remote-work", "prp-0002")
    commit(repo)
    git(repo, "checkout", "main")
    delivery(repo, "unreleased/local-work", "prp-0003")

    data = payload(mdf(python_exe, "tree", "--repo", str(repo), "--depth", "1"))
    assert data["hidden"] == ["prp-0002"]
    assert {item["id"]: item["in_progress"] for item in data["index"]["ungrouped"]} == {
        PRP_ID: False, "prp-0002": True, "prp-0003": True,
    }
    assert {node["id"]: node["in_progress"] for node in data["trees"]} == {PRP_ID: False, "prp-0003": True}


def test_tree_and_list_batch_read_each_blob_once_in_scope(python_exe, tmp_path, monkeypatch):
    repo = copy_fixture(tmp_path)
    init_git(repo)
    git(repo, "checkout", "-b", "release/active")
    path = delivery(repo, "unreleased/active", PRP_ID)
    commit(repo)
    oid = git(repo, "hash-object", str(path)).stdout.strip().encode()
    git(repo, "update-ref", "refs/remotes/origin/feature/shared", "HEAD")
    git(repo, "checkout", "--detach")
    other = delivery(repo, "unreleased/other", "prp-0098")
    commit(repo)
    other_oid = git(repo, "hash-object", str(other)).stdout.strip().encode()
    git(repo, "update-ref", "refs/remotes/origin/feature/other", "HEAD")
    git(repo, "checkout", "release/active")
    original = subprocess.run
    requests = []

    def record(args, **kwargs):
        if args[:2] == ["git", "cat-file"] and "--batch" in args:
            requests.append(kwargs["input"].splitlines())
        assert args[:2] != ["git", "show"] or not args[-1].endswith("/delivery.json")
        return original(args, **kwargs)

    def check_batch(command, result_key, expected_oids):
        requests.clear()
        with monkeypatch.context() as probe:
            probe.setattr(subprocess, "run", record)
            data = payload(mdf(python_exe, *command, "--repo", str(repo)))
        assert data[result_key][0]["in_progress"]
        assert len(requests) == 1 and sorted(requests[0]) == sorted(expected_oids)

    check_batch(["tree"], "trees", [oid, other_oid])
    archived = delivery(repo, "1.0.0/archived", "prp-0099")
    commit(repo)
    archived_oid = git(repo, "hash-object", str(archived)).stdout.strip().encode()
    check_batch(["tree"], "trees", [oid, other_oid])
    check_batch(["list", "--type", "proposal"], "objects", [oid, other_oid, archived_oid])


def test_archived_branch_record_still_blocks_start_and_review(python_exe, tmp_path):
    repo = local_repo(tmp_path)
    git(repo, "checkout", "-b", "support/1.0")
    delivery(repo, "1.0.0/archived", PRP_ID)
    commit(repo)
    git(repo, "checkout", "master")

    tree = payload(mdf(python_exe, "tree", "--repo", str(repo)))
    assert tree["trees"][0]["in_progress"] is False
    listing = payload(mdf(python_exe, "list", "--repo", str(repo), "--type", "proposal"))
    assert listing["objects"][0]["in_progress"] is True
    result = mdf(python_exe, "start", "--repo", str(repo), "--kind", "feature",
                 "--proposal", PRP_ID, "--roster", "solo", "--objectives-file", str(write_work_objectives(tmp_path)))
    assert "proposal_started" in result.stderr
    work = planning_worktree(python_exe, repo)
    result = mdf(python_exe, "prp-review", "draft", "--repo", str(work), "--proposal", PRP_ID)
    assert "proposal_started" in result.stderr
