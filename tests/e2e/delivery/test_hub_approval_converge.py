"""真实 converge 审批暂停：未合流、已合流与清理中断。"""
import sys
from pathlib import Path

from support_delivery import mdf, payload
from support_hub import auth, delivery, hub, ids, route, take, writer
from mdf_core.lifecycle import delivery_git


def material(tmp_path, key="r1"):
    path = tmp_path / f"{key}.json"
    path.write_text('{"id":"%s","scope":"改测","return_to":"Accept","evidence":"smart"}' % key)
    return path


def live(repo, key):
    return hub(repo, "status")["active"][key]


def ready(tmp_path, monkeypatch, *, external=False):
    owner, root = delivery(tmp_path)
    qa = take(owner, route(owner, "--external", "qa", kind="write-tests", slot="qa"), "tester")
    dev = route(owner, "--no-external", kind="implement", slot="dev")
    writer(owner, qa, monkeypatch)
    writer(owner, dev, monkeypatch)
    options = ("--external", "converge") if external else ("--no-external",)
    join = route(owner, *options, kind="converge", slot="converge")
    if external:
        join = take(owner, join, "joiner")
    return owner, root, join


def approve(repo, task, tmp_path):
    path = material(tmp_path)
    hub(repo, "heartbeat", *auth(task), "--request-file", path)
    hub(repo, "pause", *ids(task), "--approval-file", path)
    assert hub(repo, "heartbeat", *auth(task), "--paused") == "paused"


def test_unjoined_converge_approval_pause_serializes_snapshot(tmp_path, monkeypatch):
    owner, _, join = ready(tmp_path, monkeypatch)
    approve(owner, join, tmp_path)
    row = live(owner, join["task_id"])
    assert row["status"] == "paused" and row["stop_snapshot"]["joined"] is False
    assert all(isinstance(item.get("worktree"), (str, type(None))) for item in row["stop_snapshot"]["roles"].values())
    resumed = hub(owner, "resume", "--task", join["task_id"], "--expected-attempt", 1, "--reason", "批准")
    assert resumed["attempt"] == 2 and resumed["status"] == "active"


def test_joined_external_converge_resume_claim(tmp_path, monkeypatch):
    owner, root, join = ready(tmp_path, monkeypatch, external=True)
    args = ["delivery", "roster-join", "--repo", str(owner), "--hub-task", join["task_id"],
            "--hub-attempt", "1", "--hub-worker-id", "joiner"]
    payload(mdf(sys.executable, *args))
    approve(owner, join, tmp_path)
    row = live(owner, join["task_id"])
    assert row["status"] == "paused" and row["stop_snapshot"]["joined"] is True
    resumed = hub(owner, "resume", "--task", join["task_id"], "--expected-attempt", 1, "--reason", "批准")
    claimed = take(owner, resumed, "joiner")
    assert claimed["attempt"] == 2 and live(owner, join["task_id"])["worker_id"] == "joiner"
    assert (root / "gates/roster-join.json").is_file()


def test_cleanup_interrupt_converge_approval_pause(tmp_path, monkeypatch):
    owner, root, join = ready(tmp_path, monkeypatch)
    args = ["delivery", "roster-join", "--repo", str(owner), "--hub-task", join["task_id"], "--hub-attempt", "1"]
    original = delivery_git.git
    removed = {"n": 0}

    def crash(repo, *params, **kwargs):
        if params[:2] == ("worktree", "remove"):
            removed["n"] += 1
            if removed["n"] >= 2:
                raise OSError("模拟第二路清理中断")
        return original(repo, *params, **kwargs)

    with monkeypatch.context() as patch:
        patch.setattr(delivery_git, "git", crash)
        failed = mdf(sys.executable, *args)
    assert failed.returncode and (root / "gates/roster-join.json").is_file()
    assert not live(owner, join["task_id"]).get("joined")
    approve(owner, join, tmp_path)
    row = live(owner, join["task_id"])
    assert row["status"] == "paused" and row["stop_snapshot"]["joined"] is True
    assert row["stop_snapshot"]["join_receipt"]
    resumed = hub(owner, "resume", "--task", join["task_id"], "--expected-attempt", 1, "--reason", "批准")
    assert resumed["attempt"] == 2
    payload(mdf(sys.executable, "delivery", "roster-join", "--repo", str(owner), "--hub-task", join["task_id"],
                "--hub-attempt", "2", "--hub-worker-id", "native"))
    assert all(not Path(path).exists() for path in join["local"]["roles"].values())
