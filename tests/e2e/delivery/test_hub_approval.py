"""Hub 审批冻结、到期优先、换轮归档与领取结算。"""
import io
import json
import sys
from pathlib import Path

import pytest

from support_delivery import local_repo, payload
from support_github_flow import error_of
from support_hub import auth, delivery, hub, ids, inputs, invoke, route, take
from mdf_core.hub import deadline
from mdf_core.hub.store import digest, encode, hub_root, transaction


def material(tmp_path, key="r1", **changes):
    body = dict(id=key, scope="改测", return_to="Accept 3", evidence="smart")
    body.update(changes)
    path = tmp_path / f"{key}.json"
    path.write_text(json.dumps(body))
    return path, body


def live(repo, key):
    return hub(repo, "status")["active"][key]


def set_deadline(repo, key, value, **fields):
    with transaction(hub_root(repo)) as state:
        row = state["active"][key]
        row["deadline"] = value
        row.update(fields)
        return dict(row)


def freeze_clock(monkeypatch, stamp):
    monkeypatch.setattr(deadline, "now", lambda: stamp[0] if isinstance(stamp, list) else stamp)


def write_task(tmp_path, *, external=False):
    owner, _ = delivery(tmp_path)
    options = ("--external", "dev") if external else ("--no-external",)
    task = route(owner, *options, kind="implement", slot="dev")
    if external:
        task = take(owner, task, "writer")
    return owner, task


def approve_pause(repo, task, tmp_path, key="r1"):
    path, body = material(tmp_path, key)
    hub(repo, "heartbeat", *auth(task), "--request-file", path)
    hub(repo, "pause", *ids(task), "--approval-file", path)
    assert hub(repo, "heartbeat", *auth(task), "--paused") == "paused"
    return body


def test_approval_freeze_preserves_remaining_across_wait(tmp_path, monkeypatch):
    owner, task = write_task(tmp_path)
    clock = [1000.0]
    freeze_clock(monkeypatch, clock)
    set_deadline(owner, task["task_id"], 1060.0)
    clock[0] = 1010.0
    approve_pause(owner, task, tmp_path)
    paused = live(owner, task["task_id"])
    assert paused["status"] == "paused" and paused["deadline"] is None
    assert paused["approval"]["remaining"] == 50.0
    clock[0] = 1100.0
    waited = hub(owner, "wait", "--task", task["task_id"], "--timeout", "3600")
    assert waited["remaining"][task["task_id"]] == 50.0 and waited["pending"] == []
    assert live(owner, task["task_id"])["deadline"] is None
    clock[0] = 1110.0
    resumed = hub(owner, "resume", "--task", task["task_id"], "--expected-attempt", 1, "--reason", "批准")
    assert resumed["attempt"] == 2 and resumed["deadline"] == 1160.0
    assert "approval" not in resumed and "request" not in resumed and "stop_snapshot" not in resumed
    clock[0] = 1120.0
    resumed_live = live(owner, task["task_id"])
    assert resumed_live["deadline"] - clock[0] == 40.0
    clock[0] = 1160.0
    timed = hub(owner, "wait", "--task", task["task_id"], "--timeout", "3600")
    assert timed["tasks"][0]["status"] == "timed_out" and timed["remaining"][task["task_id"]] == 0


def test_wait_does_not_init_paused_deadline_and_renew_keeps_fields(tmp_path, monkeypatch):
    owner, task = write_task(tmp_path)
    path, _ = material(tmp_path)
    hub(owner, "heartbeat", *auth(task), "--request-file", path)
    hub(owner, "pause", *ids(task), "--approval-file", path)
    assert hub(owner, "heartbeat", *auth(task), "--paused") == "paused"
    paused = live(owner, task["task_id"])
    assert paused["deadline"] is None and paused["approval"]["remaining"] is None
    waited = hub(owner, "wait", "--task", task["task_id"], "--timeout", "30")
    assert waited["tasks"][0]["deadline"] is None and waited["remaining"][task["task_id"]] is None
    set_deadline(owner, task["task_id"], 1.0, status="timed_out", prior="pausing",
                 approval=paused["approval"], request=paused["request"])
    renewed = hub(owner, "wait", "--task", task["task_id"], "--renew", "--timeout", "0.05")
    row = live(owner, task["task_id"])
    assert row["attempt"] == 1 and row["status"] in ("pausing", "timed_out")
    assert row["approval"]["id"] == "r1" and row["request"]["id"] == "r1"
    assert renewed["tasks"][0]["deadline"] is not None


def test_request_resolve_reuse_and_yolo_readonly_rejected(tmp_path):
    owner, task = write_task(tmp_path)
    path, body = material(tmp_path)
    first = hub(owner, "heartbeat", *auth(task), "--request-file", path)
    assert first == {"id": "r1", "state": "pending", "status": "active"}
    assert hub(owner, "heartbeat", *auth(task), "--request-file", path)["state"] == "pending"
    other, _ = material(tmp_path, "r2")
    assert invoke(owner, "heartbeat", *auth(task), "--request-file", other).returncode
    conflict = tmp_path / "conflict.json"
    conflict.write_text(json.dumps(dict(body, scope="其他")))
    assert invoke(owner, "heartbeat", *auth(task), "--request-file", conflict).returncode
    resolved = hub(owner, "resolve", *ids(task), "--request-id", "r1", "--outcome", "continue", "--reason", "可继续")
    assert resolved["state"] == "resolved" and live(owner, task["task_id"])["status"] == "active"
    assert invoke(owner, "pause", *ids(task), "--approval-file", path).returncode
    assert live(owner, task["task_id"])["status"] == "active"
    fresh, _ = material(tmp_path, "r3")
    hub(owner, "pause", *ids(task), "--approval-file", fresh)
    assert live(owner, task["task_id"])["approval"]["id"] == "r3"
    yolo = hub(owner, "dispatch", "--kind", "write-tests", "--slot", "qa",
               "--payload-file", inputs(owner, kind="write-tests"), "--no-external", "--yolo")["task"]
    assert invoke(owner, "pause", *ids(yolo), "--approval-file", fresh).returncode
    (tmp_path / "ro").mkdir()
    repo = local_repo(tmp_path / "ro")
    reader = route(repo)
    assert invoke(repo, "pause", *ids(reader), "--approval-file", fresh).returncode


def test_overdue_change_attempt_does_not_switch(tmp_path, monkeypatch):
    owner, task = write_task(tmp_path)
    clock = [1000.0]
    freeze_clock(monkeypatch, clock)
    set_deadline(owner, task["task_id"], 1150.0)
    clock[0] = 1150.0
    timed = hub(owner, "takeover", "--task", task["task_id"], "--expected-attempt", 1, "--confirm-stopped", "--yolo")
    assert not timed["yolo"]
    assert timed["status"] == "timed_out" and timed["prior"] == "active" and timed["attempt"] == 1
    assert timed["deadline"] == 1150.0
    assert invoke(owner, "resume", "--task", task["task_id"], "--expected-attempt", 1, "--reason", "续").returncode
    switched = hub(owner, "takeover", "--task", task["task_id"], "--expected-attempt", 1, "--confirm-stopped")
    assert switched["attempt"] == 2 and switched["deadline"] is None


def test_write_handoff_inherits_deadline_readonly_does_not(tmp_path, monkeypatch):
    owner, task = write_task(tmp_path, external=True)
    clock = [1120.0]
    freeze_clock(monkeypatch, clock)
    set_deadline(owner, task["task_id"], 1150.0)
    taken = hub(owner, "takeover", "--task", task["task_id"], "--expected-attempt", 1, "--confirm-stopped")
    assert taken["attempt"] == 2 and taken["deadline"] == 1150.0
    (tmp_path / "review").mkdir()
    repo = local_repo(tmp_path / "review")
    reader = take(repo, route(repo, "--external", "all"), "one")
    set_deadline(repo, reader["task_id"], 1150.0)
    moved = hub(repo, "takeover", "--task", reader["task_id"], "--expected-attempt", 1, "--confirm-stopped")
    assert moved["deadline"] is None


def test_archive_keeps_old_nested_fields(tmp_path, monkeypatch):
    owner, task = write_task(tmp_path)
    path, _ = material(tmp_path)
    hub(owner, "heartbeat", *auth(task), "--request-file", path)
    monkeypatch.setattr(sys, "stdin", io.StringIO("{}"))
    payload(invoke(owner, "submit", *auth(task), "--status", "failed", "--result-file", "-"))
    before = live(owner, task["task_id"])
    frozen = encode(before)
    resumed = hub(owner, "resume", "--task", task["task_id"], "--expected-attempt", 1,
                  "--reason", "重试", "--confirm-stopped")
    archive = next((hub_root(owner) / "tasks" / task["task_id"]).glob("attempt-1-*.json"))
    raw = archive.read_bytes()
    assert raw == frozen and digest(raw) == archive.name.split("-")[-1][:-5]
    saved = json.loads(raw)
    assert saved["request"]["id"] == "r1" and "request" not in resumed
    assert resumed["attempt"] == 2


def test_claim_settles_expired_forced_before_strict(tmp_path):
    owner, _ = delivery(tmp_path)
    expired = route(owner, "--external", "qa", kind="write-tests", slot="qa", model="need-this")
    set_deadline(owner, expired["task_id"], 1.0)
    mismatch = invoke(owner, "claim", "--role", "qa", "--worker-id", "other", "--model", "wrong")
    assert mismatch.returncode == 0 and mismatch.stdout == ""
    row = live(owner, expired["task_id"])
    assert row["status"] == "timed_out" and row["prior"] == "queued"
    other = route(owner, "--external", "dev", kind="implement", slot="dev", model="need-dev")
    bad = invoke(owner, "claim", "--role", "dev", "--worker-id", "dev-other", "--model", "wrong")
    assert bad.returncode and "invalid_roster" in bad.stderr
    assert live(owner, other["task_id"])["status"] == "queued"


def test_pause_and_confirm_at_deadline_are_timeouts(tmp_path, monkeypatch):
    owner, task = write_task(tmp_path)
    clock = [1000.0]
    freeze_clock(monkeypatch, clock)
    set_deadline(owner, task["task_id"], 1000.0)
    paused = hub(owner, "pause", *ids(task))
    assert paused["status"] == "timed_out" and paused["prior"] == "active"
    (tmp_path / "b").mkdir()
    owner2, task2 = write_task(tmp_path / "b")
    freeze_clock(monkeypatch, [1000.0])
    set_deadline(owner2, task2["task_id"], 1010.0)
    hub(owner2, "pause", *ids(task2))
    freeze_clock(monkeypatch, [1010.0])
    assert hub(owner2, "heartbeat", *auth(task2), "--paused") == "timed_out"
    row = live(owner2, task2["task_id"])
    assert row["status"] == "timed_out" and row["prior"] == "pausing" and "approval" not in row


@pytest.mark.parametrize("mode", [[], ["--yolo"]])
def test_snapshot_drift_blocks_approval_resume(tmp_path, monkeypatch, mode):
    owner, task = write_task(tmp_path)
    key = task["task_id"]
    clock = [1000.0]
    freeze_clock(monkeypatch, clock)
    set_deadline(owner, key, 1060.0)
    approve_pause(owner, task, tmp_path)
    paused = live(owner, key)
    assert paused["status"] == "paused" and paused["attempt"] == 1 and paused["deadline"] is None
    assert paused["approval"]["remaining"] == 60.0 and paused["stop_snapshot"]["target"]["snapshot"]
    drift = Path(task["local"]["target"]) / "drift.txt"
    drift.write_text("changed")
    request = ("resume", "--task", key, "--expected-attempt", 1, "--reason", "批准", *mode)
    error = error_of(invoke(owner, *request))
    assert error["error"] == "stale_head" and "暂停后现场已变化" in error["message"]
    assert live(owner, key) == paused and drift.read_text() == "changed"

    drift.unlink()
    clock[0] = 1100.0
    resumed = hub(owner, *request)
    assert resumed == live(owner, key) and resumed["status"] == "active" and resumed["attempt"] == 2
    assert resumed["deadline"] == clock[0] + paused["approval"]["remaining"] and resumed["yolo"] == bool(mode)
    assert resumed["worker_id"] == task["worker_id"] and "stop_snapshot" not in resumed and "approval" not in resumed


def test_reentry_missing_active_does_not_grant_from_archive(tmp_path):
    owner, task = write_task(tmp_path)
    set_deadline(owner, task["task_id"], __import__("time").time() + 60)
    approve_pause(owner, task, tmp_path)
    resumed = hub(owner, "resume", "--task", task["task_id"], "--expected-attempt", 1, "--reason", "批准")
    hub(owner, "pause", *ids(resumed))
    assert hub(owner, "heartbeat", *auth(resumed), "--paused") == "paused"
    hub(owner, "release", *ids(resumed))
    assert task["task_id"] not in hub(owner, "status")["active"]
    archives = list((hub_root(owner) / "tasks" / task["task_id"]).glob("attempt-1-*.json"))
    assert archives
    assert invoke(owner, "resume", "--task", task["task_id"], "--expected-attempt", 1, "--reason", "重放").returncode
    assert task["task_id"] not in hub(owner, "status")["active"]


@pytest.mark.parametrize("status", ["failed", "blocked"])
def test_submit_after_deadline_returns_timeout(tmp_path, monkeypatch, status):
    owner, task = write_task(tmp_path)
    freeze_clock(monkeypatch, [2000.0])
    set_deadline(owner, task["task_id"], 2000.0)
    monkeypatch.setattr(sys, "stdin", io.StringIO("{}"))
    result = hub(owner, "submit", *auth(task), "--status", status, "--result-file", "-")
    assert result["status"] == "timed_out" and result["prior"] == "active"
    assert "result_ref" not in live(owner, task["task_id"])


def archive_of(repo, task, attempt):
    return next((hub_root(repo) / "tasks" / task["task_id"]).glob(f"attempt-{attempt}-*.json"))


def test_queued_pausing_handoff_inherit_deadline_and_gates(tmp_path, monkeypatch):
    owner, _ = delivery(tmp_path)
    clock = [1120.0]
    freeze_clock(monkeypatch, clock)
    queued = route(owner, "--external", "dev", kind="implement", slot="dev")
    set_deadline(owner, queued["task_id"], 1150.0)
    denied = invoke(owner, "takeover", "--task", queued["task_id"], "--expected-attempt", 1, "--confirm-stopped")
    assert denied.returncode
    moved = hub(owner, "fallback", "--task", queued["task_id"], "--expected-attempt", 1, "--reason", "降级", "--confirm")
    assert moved["attempt"] == 2 and moved["deadline"] == 1150.0 and moved["status"] == "active"
    (tmp_path / "p").mkdir()
    owner2, task = write_task(tmp_path / "p", external=True)
    freeze_clock(monkeypatch, clock)
    set_deadline(owner2, task["task_id"], 1150.0)
    hub(owner2, "pause", *ids(task))
    taken = hub(owner2, "takeover", "--task", task["task_id"], "--expected-attempt", 1, "--confirm-stopped")
    assert taken["attempt"] == 2 and taken["deadline"] == 1150.0
    clock[0] = 1130.0
    assert live(owner2, task["task_id"])["deadline"] - clock[0] == 20.0
    clock[0] = 1150.0
    timed = hub(owner2, "wait", "--task", task["task_id"], "--timeout", "1")
    assert timed["tasks"][0]["status"] == "timed_out" and timed["remaining"][task["task_id"]] == 0


def test_overdue_queued_pausing_and_snapshot_cross_deadline(tmp_path, monkeypatch):
    from mdf_core.hub import operations
    owner, _ = delivery(tmp_path)
    clock = [1150.0]
    freeze_clock(monkeypatch, clock)
    queued = route(owner, "--external", "dev", kind="implement", slot="dev")
    set_deadline(owner, queued["task_id"], 1150.0)
    timed = invoke(owner, "fallback", "--task", queued["task_id"], "--expected-attempt", 1, "--reason", "降级", "--confirm")
    body = payload(timed)
    assert timed.returncode == 0 and body["ok"] is True
    assert body["result"]["status"] == "timed_out" and body["result"]["prior"] == "queued"
    row = live(owner, queued["task_id"])
    assert row["attempt"] == 1 and row["deadline"] == 1150.0 and row["status"] == "timed_out"
    (tmp_path / "p").mkdir()
    owner2, task = write_task(tmp_path / "p")
    freeze_clock(monkeypatch, [1100.0])
    set_deadline(owner2, task["task_id"], 1150.0)
    hub(owner2, "pause", *ids(task))
    freeze_clock(monkeypatch, [1155.0])
    overdue = hub(owner2, "takeover", "--task", task["task_id"], "--expected-attempt", 1, "--confirm-stopped")
    assert overdue["status"] == "timed_out" and overdue["prior"] == "pausing" and overdue["attempt"] == 1
    (tmp_path / "c").mkdir()
    owner3, task3 = write_task(tmp_path / "c")
    clock3 = [1149.9]
    freeze_clock(monkeypatch, clock3)
    set_deadline(owner3, task3["task_id"], 1150.0)
    original = operations.binding

    def late(record):
        clock3[0] = 1150.0
        return original(record)

    monkeypatch.setattr(operations, "binding", late)
    crossed = invoke(owner3, "takeover", "--task", task3["task_id"], "--expected-attempt", 1, "--confirm-stopped")
    result = payload(crossed)["result"]
    assert crossed.returncode == 0 and result["status"] == "timed_out" and result["prior"] == "active"
    assert live(owner3, task3["task_id"])["attempt"] == 1


def test_wait_timeout_then_authorized_takeover(tmp_path):
    owner, task = write_task(tmp_path, external=True)
    set_deadline(owner, task["task_id"], 1.0)
    waited = hub(owner, "wait", "--task", task["task_id"], "--timeout", "1")
    assert waited["tasks"][0]["status"] == "timed_out" and waited["tasks"][0]["prior"] == "active"
    assert invoke(owner, "resume", "--task", task["task_id"], "--expected-attempt", 1, "--reason", "续").returncode
    switched = hub(owner, "takeover", "--task", task["task_id"], "--expected-attempt", 1, "--confirm-stopped")
    assert switched["attempt"] == 2 and switched["deadline"] is None


def test_claim_mixed_expired_slot_does_not_rollback_on_strict_error(tmp_path):
    owner, _ = delivery(tmp_path)
    expired = route(owner, "--external", "qa", kind="write-tests", slot="qa", model="need-this")
    set_deadline(owner, expired["task_id"], 1.0)
    other = route(owner, "--external", "dev", kind="implement", slot="dev", model="need-dev")
    bad = invoke(owner, "claim", "--role", "dev", "--worker-id", "dev-other", "--model", "wrong")
    assert bad.returncode and "invalid_roster" in bad.stderr
    row = live(owner, expired["task_id"])
    assert row["status"] == "timed_out" and row["prior"] == "queued"
    assert live(owner, other["task_id"])["status"] == "queued"


def test_preflight_error_at_deadline_times_out(tmp_path, monkeypatch):
    from mdf_core.foundation.errors import MDFError
    from mdf_core.hub import routing
    owner, _ = delivery(tmp_path)
    task = route(owner, "--external", "dev", kind="implement", slot="dev")
    clock = [1000.0]
    freeze_clock(monkeypatch, clock)
    set_deadline(owner, task["task_id"], 1000.5)

    def boom(_task):
        clock[0] = 1000.5
        raise MDFError("预检失败", code="stale_head")

    monkeypatch.setattr(routing, "preflight", boom)
    claimed = invoke(owner, "claim", "--role", "dev", "--worker-id", "writer")
    assert claimed.returncode == 0 and claimed.stdout == ""
    row = live(owner, task["task_id"])
    assert row["status"] == "timed_out" and row["prior"] == "queued" and "preflight_error" not in row


def test_fractional_remaining_and_second_approval(tmp_path, monkeypatch):
    owner, task = write_task(tmp_path)
    clock = [1000.25]
    freeze_clock(monkeypatch, clock)
    set_deadline(owner, task["task_id"], 1060.5)
    clock[0] = 1010.75
    approve_pause(owner, task, tmp_path)
    paused = live(owner, task["task_id"])
    assert paused["approval"]["remaining"] == 49.75 and paused["deadline"] is None
    clock[0] = 1110.75
    resumed = hub(owner, "resume", "--task", task["task_id"], "--expected-attempt", 1, "--reason", "批准")
    assert resumed["deadline"] == 1160.5
    clock[0] = 1120.75
    approve_pause(owner, resumed, tmp_path, "r2")
    again = live(owner, task["task_id"])
    assert again["approval"]["remaining"] == 39.75 and again["attempt"] == 2


def test_mixed_renew_keeps_unstarted_paused(tmp_path, monkeypatch):
    owner, paused_task = write_task(tmp_path)
    path, _ = material(tmp_path)
    hub(owner, "heartbeat", *auth(paused_task), "--request-file", path)
    hub(owner, "pause", *ids(paused_task), "--approval-file", path)
    assert hub(owner, "heartbeat", *auth(paused_task), "--paused") == "paused"
    expired = route(owner, "--external", "qa", kind="write-tests", slot="qa")
    set_deadline(owner, expired["task_id"], 1.0, status="timed_out", prior="queued")
    renewed = hub(owner, "wait", "--task", paused_task["task_id"], "--task", expired["task_id"],
                  "--renew", "--timeout", "30")
    paused = live(owner, paused_task["task_id"])
    assert paused["status"] == "paused" and paused["deadline"] is None
    assert renewed["remaining"][paused_task["task_id"]] is None
    assert live(owner, expired["task_id"])["status"] == "queued"


def test_failed_blocked_timeout_archives_clear_freeze_fields(tmp_path, monkeypatch):
    owner, task = write_task(tmp_path, external=True)
    path, _ = material(tmp_path)
    hub(owner, "heartbeat", *auth(task), "--request-file", path)
    monkeypatch.setattr(sys, "stdin", io.StringIO("{}"))
    payload(invoke(owner, "submit", *auth(task), "--status", "blocked", "--result-file", "-"))
    before = live(owner, task["task_id"])
    frozen = encode(before)
    moved = hub(owner, "fallback", "--task", task["task_id"], "--expected-attempt", 1,
                "--reason", "降级", "--confirm", "--confirm-stopped")
    raw = archive_of(owner, task, 1).read_bytes()
    assert raw == frozen and json.loads(raw)["request"]["id"] == "r1"
    assert moved["attempt"] == 2 and "request" not in moved and "approval" not in moved
    (tmp_path / "r").mkdir()
    owner_r, task_r = write_task(tmp_path / "r")
    path_r, _ = material(tmp_path / "r", "f1")
    hub(owner_r, "heartbeat", *auth(task_r), "--request-file", path_r)
    monkeypatch.setattr(sys, "stdin", io.StringIO("{}"))
    payload(invoke(owner_r, "submit", *auth(task_r), "--status", "failed", "--result-file", "-"))
    before_r = live(owner_r, task_r["task_id"])
    frozen_r = encode(before_r)
    resumed = hub(owner_r, "resume", "--task", task_r["task_id"], "--expected-attempt", 1,
                  "--reason", "重试", "--confirm-stopped")
    raw_r = archive_of(owner_r, task_r, 1).read_bytes()
    assert raw_r == frozen_r and json.loads(raw_r)["request"]["id"] == "f1"
    assert resumed["attempt"] == 2 and "request" not in resumed
    (tmp_path / "t").mkdir()
    owner2, task2 = write_task(tmp_path / "t")
    path2, _ = material(tmp_path / "t", "a1")
    hub(owner2, "heartbeat", *auth(task2), "--request-file", path2)
    hub(owner2, "pause", *ids(task2), "--approval-file", path2)
    set_deadline(owner2, task2["task_id"], 1.0)
    timed = hub(owner2, "heartbeat", *auth(task2), "--paused")
    assert timed == "timed_out"
    before2 = live(owner2, task2["task_id"])
    frozen2 = encode(before2)
    taken = hub(owner2, "takeover", "--task", task2["task_id"], "--expected-attempt", 1, "--confirm-stopped")
    raw2 = archive_of(owner2, task2, 1).read_bytes()
    assert raw2 == frozen2 and json.loads(raw2)["approval"]["id"] == "a1"
    assert taken["attempt"] == 2 and taken["deadline"] is None
    assert "approval" not in taken and "request" not in taken and "stop_snapshot" not in taken


def test_approval_paused_handoffs_consume_remaining_once(tmp_path, monkeypatch):
    owner, task = write_task(tmp_path, external=True)
    clock = [1000.0]
    freeze_clock(monkeypatch, clock)
    set_deadline(owner, task["task_id"], 1060.0)
    clock[0] = 1010.0
    approve_pause(owner, task, tmp_path)
    clock[0] = 1100.0
    resumed = hub(owner, "resume", "--task", task["task_id"], "--expected-attempt", 1, "--reason", "批准")
    assert resumed["attempt"] == 2 and resumed["deadline"] == 1150.0
    raw = archive_of(owner, task, 1).read_bytes()
    saved = json.loads(raw)
    assert saved["approval"]["remaining"] == 50.0 and digest(raw) == archive_of(owner, task, 1).name.split("-")[-1][:-5]
    assert invoke(owner, "resume", "--task", task["task_id"], "--expected-attempt", 1, "--reason", "重放").returncode
    assert live(owner, task["task_id"])["attempt"] == 2 and live(owner, task["task_id"])["deadline"] == 1150.0
    (tmp_path / "t").mkdir()
    owner2, task2 = write_task(tmp_path / "t", external=True)
    freeze_clock(monkeypatch, [1010.0])
    set_deadline(owner2, task2["task_id"], 1060.0)
    approve_pause(owner2, task2, tmp_path / "t")
    freeze_clock(monkeypatch, [1100.0])
    taken = hub(owner2, "takeover", "--task", task2["task_id"], "--expected-attempt", 1, "--confirm-stopped")
    assert taken["attempt"] == 2 and taken["deadline"] == 1150.0 and "approval" not in taken
    (tmp_path / "f").mkdir()
    owner3, task3 = write_task(tmp_path / "f", external=True)
    freeze_clock(monkeypatch, [1010.0])
    set_deadline(owner3, task3["task_id"], 1060.0)
    approve_pause(owner3, task3, tmp_path / "f")
    freeze_clock(monkeypatch, [1100.0])
    fallen = hub(owner3, "fallback", "--task", task3["task_id"], "--expected-attempt", 1,
                 "--reason", "降级", "--confirm", "--confirm-stopped")
    assert fallen["attempt"] == 2 and fallen["deadline"] == 1150.0 and "approval" not in fallen


def test_ordinary_pause_after_resume_does_not_freeze(tmp_path, monkeypatch):
    owner, task = write_task(tmp_path)
    clock = [1000.0]
    freeze_clock(monkeypatch, clock)
    set_deadline(owner, task["task_id"], 1060.0)
    clock[0] = 1010.0
    approve_pause(owner, task, tmp_path)
    clock[0] = 1110.0
    resumed = hub(owner, "resume", "--task", task["task_id"], "--expected-attempt", 1, "--reason", "批准")
    hub(owner, "pause", *ids(resumed))
    assert hub(owner, "heartbeat", *auth(resumed), "--paused") == "paused"
    row = live(owner, task["task_id"])
    assert row["status"] == "paused" and "approval" not in row and row["deadline"] == 1160.0
    clock[0] = 1200.0
    waited = hub(owner, "wait", "--task", task["task_id"], "--timeout", "1")
    assert waited["remaining"][task["task_id"]] == 0


def test_unexpired_preflight_failure_persists_failed(tmp_path):
    owner = local_repo(tmp_path)
    task = route(owner, "--external", "all")
    (owner / "drift.txt").write_text("changed")
    claimed = invoke(owner, "claim", "--role", "reviewer", "--worker-id", "first")
    assert claimed.returncode and "stale_head" in claimed.stderr
    row = live(owner, task["task_id"])
    assert row["status"] == "failed" and row.get("preflight_error")


def test_report_after_timeout_and_receipts_survive_later_request(tmp_path):
    owner, task = write_task(tmp_path)
    set_deadline(owner, task["task_id"], 1.0)
    hub(owner, "wait", "--task", task["task_id"], "--timeout", "1")
    late, _ = material(tmp_path, "late")
    reported = hub(owner, "heartbeat", *auth(task), "--request-file", late)
    assert reported["state"] == "timed_out" and live(owner, task["task_id"])["status"] == "timed_out"
    (tmp_path / "r").mkdir()
    owner2, task2 = write_task(tmp_path / "r")
    first, body = material(tmp_path / "r", "r1")
    hub(owner2, "heartbeat", *auth(task2), "--request-file", first)
    hub(owner2, "resolve", *ids(task2), "--request-id", "r1", "--outcome", "continue", "--reason", "可继续")
    second, _ = material(tmp_path / "r", "r2")
    hub(owner2, "heartbeat", *auth(task2), "--request-file", second)
    replay = hub(owner2, "resolve", *ids(task2), "--request-id", "r1", "--outcome", "continue", "--reason", "可继续")
    again = hub(owner2, "heartbeat", *auth(task2), "--request-file", first)
    assert replay["id"] == "r1" and replay["state"] == "resolved"
    assert again["id"] == "r1" and again["state"] == "resolved"
    assert live(owner2, task2["task_id"])["request"]["id"] == "r2"
    conflict = tmp_path / "r" / "r1-conflict.json"
    conflict.write_text(json.dumps(dict(body, scope="其他")))
    assert invoke(owner2, "heartbeat", *auth(task2), "--request-file", conflict).returncode


def test_illegal_timeout_actions_do_not_settle(tmp_path):
    owner, _ = delivery(tmp_path)
    queued = route(owner, "--external", "dev", kind="implement", slot="dev")
    set_deadline(owner, queued["task_id"], 1.0)
    denied = invoke(owner, "pause", *ids(queued))
    assert denied.returncode and live(owner, queued["task_id"])["status"] == "queued"
    (tmp_path / "y").mkdir()
    owner2, _ = delivery(tmp_path / "y")
    yolo = hub(owner2, "dispatch", "--kind", "implement", "--slot", "dev",
               "--payload-file", inputs(owner2, kind="implement"), "--no-external", "--yolo")["task"]
    set_deadline(owner2, yolo["task_id"], 1.0)
    mark, _ = material(tmp_path / "y")
    rejected = invoke(owner2, "pause", *ids(yolo), "--approval-file", mark)
    assert rejected.returncode and live(owner2, yolo["task_id"])["status"] == "active"
    (tmp_path / "p").mkdir()
    owner3, task = write_task(tmp_path / "p")
    set_deadline(owner3, task["task_id"], 1.0)
    confirm = invoke(owner3, "heartbeat", *auth(task), "--paused")
    assert confirm.returncode and live(owner3, task["task_id"])["status"] == "active"


def test_change_attempt_reads_concurrent_timeout(tmp_path, monkeypatch):
    from mdf_core.foundation.errors import MDFError
    from mdf_core.hub import operations
    owner, task = write_task(tmp_path, external=True)

    def boom(_record):
        set_deadline(owner, task["task_id"], 1.0, status="timed_out", prior="active")
        raise MDFError("worktree 绑定已变化", code="hub_path")

    monkeypatch.setattr(operations, "binding", boom)
    timed = hub(owner, "takeover", "--task", task["task_id"], "--expected-attempt", 1, "--confirm-stopped")
    row = live(owner, task["task_id"])
    assert timed["status"] == "timed_out" and row["status"] == "timed_out" and row["attempt"] == 1


def test_external_dev_wip_resume_claim(tmp_path, monkeypatch):
    from support_delivery import git
    owner, _ = delivery(tmp_path)
    task = take(owner, route(owner, "--external", "dev", kind="implement", slot="dev"), "writer")
    work = Path(task["local"]["target"])
    merge = hub(work, "prepare", *auth(task))
    git(work, "merge", "--no-ff", "-m", "chore: 合入设计", merge["merge"])
    hub(work, "prepared", *auth(task))
    (work / "wip.txt").write_text("wip")
    approve_pause(owner, task, tmp_path)
    resumed = hub(owner, "resume", "--task", task["task_id"], "--expected-attempt", 1, "--reason", "批准")
    claimed = take(owner, resumed, "writer")
    assert claimed["attempt"] == 2 and live(owner, task["task_id"])["status"] == "active"


@pytest.mark.parametrize("confirm", [False, True])
def test_pausing_report_retry(tmp_path, monkeypatch, confirm):
    owner, task = write_task(tmp_path)
    clock = [1000.0]
    freeze_clock(monkeypatch, clock)
    set_deadline(owner, task["task_id"], 1060.0)
    path, _ = material(tmp_path)
    opts = ("heartbeat", *auth(task), "--request-file", path)
    hub(owner, *opts)
    hub(owner, "pause", *ids(task), "--approval-file", path)
    before = live(owner, task["task_id"])
    assert hub(owner, *opts) == dict(id="r1", state="pausing", status="pausing")
    assert live(owner, task["task_id"]) == before
    if confirm:
        assert hub(owner, "heartbeat", *auth(task), "--paused") == "paused"
    clock[0] = 1060.0
    before = live(owner, task["task_id"])
    for _ in range(2):
        if confirm:
            assert hub(owner, *opts) == dict(id="r1", state="pausing", status="paused")
            assert live(owner, task["task_id"]) == before
        else:
            assert hub(owner, *opts) == dict(id="r1", state="timed_out", status="timed_out")
            assert live(owner, task["task_id"])["prior"] == "pausing"


def test_interrupted_request_is_read_only(tmp_path, monkeypatch):
    repo, task = write_task(tmp_path)
    clock = [10.0]
    freeze_clock(monkeypatch, clock)
    set_deadline(repo, task["task_id"], 60.0)
    path, _ = material(tmp_path)
    opts = ("heartbeat", *auth(task), "--request-file")
    hub(repo, *opts, path)
    hub(repo, "pause", *ids(task))
    before = live(repo, task["task_id"])
    assert hub(repo, *opts, path) == dict(id="r1", state="interrupted", status="pausing")
    other, _ = material(tmp_path, "r2")
    blocked = invoke(repo, *opts, other)
    assert blocked.returncode and "仅当前 active 写入者可上报" in blocked.stderr
    assert live(repo, task["task_id"]) == before


def test_mode_switch_respects_approval_and_write_confirmation(tmp_path, monkeypatch):
    owner, task = write_task(tmp_path, external=True)
    freeze_clock(monkeypatch, 1000.0)
    key = task["task_id"]
    set_deadline(owner, key, 1100.0)
    approve_pause(owner, task, tmp_path)
    args = ["fallback", "--task", key, "--expected-attempt", 1, "--reason", "批准", "--yolo"]
    assert "降级需确认" in invoke(owner, *args, "--confirm-stopped").stderr
    assert "须确认已停写" in invoke(owner, *args, "--confirm").stderr
    assert live(owner, key)["yolo"] is False
    moved = hub(owner, *args, "--confirm", "--confirm-stopped")
    assert moved["yolo"] and moved["deadline"] == 1100.0
    request, _ = material(tmp_path, "r2")
    assert hub(owner, "heartbeat", *auth(moved), "--request-file", request)["state"] == "pending"
    assert invoke(owner, "pause", *ids(moved), "--approval-file", request).returncode
    hub(owner, "pause", *ids(moved))
    assert hub(owner, "heartbeat", *auth(moved), "--paused") == "paused"
    ordinary = hub(owner, "resume", "--task", key, "--expected-attempt", 2, "--reason", "恢复", "--no-yolo")
    assert not ordinary["yolo"] and ordinary["deadline"] is None and ordinary["failures"] == 0
    set_deadline(owner, key, 1100.0)
    approve_pause(owner, ordinary, tmp_path, "r3")
    assert live(owner, key)["approval"]["remaining"] == 100.0
