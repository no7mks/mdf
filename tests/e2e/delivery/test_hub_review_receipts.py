"""Hub 首次审查 done 交卷的回执校验、输入完整性与失败原子性。"""
import io
import json
import os
import stat
import sys
from contextlib import ExitStack
from copy import deepcopy
from pathlib import Path

import pytest

from mdf_core.hub.store import digest, encode, hub_root, transaction
from mdf_core.lifecycle.delivery_state import digest as stamp
from mdf_core.lifecycle.roster import freeze_roster
from mdf_test_support import git, mdf, payload
from support_delivery import commit, local_repo
from support_hub import auth, envelope_of, hub, ids, invoke, report, replicated, route, sha, take
from test_review_integration import incoming, integrate, prepare, respond
from test_review_packets import answer, boundary, read, save, stage


def error(result):
    assert result.returncode and result.stdout == ""
    return json.loads(result.stderr.strip().splitlines()[-1])


def live(repo, task):
    return hub(repo, "status")["active"][task["task_id"]]


def results(repo, task):
    folder = hub_root(repo) / "tasks" / task["task_id"] / "results"
    return sorted(folder.glob("*.json")) if folder.exists() else []


def snapshot(repo, task):
    row = live(repo, task)
    return dict(status=row["status"], attempt=row["attempt"], worker_id=row["worker_id"],
                rejections=row.get("rejections", 0), failures=row.get("failures", 0),
                deadline=row.get("deadline"), result_ref=row.get("result_ref"),
                result_sha256=row.get("result_sha256"), result_status=row.get("result_status"),
                files=[path.name for path in results(repo, task)])


def submit_raw(repo, task, raw, *, staging=False, status="done"):
    data = raw if isinstance(raw, bytes) else raw.encode()
    if staging:
        directory = hub_root(repo) / "tasks" / task["task_id"] / "staging"
        directory.mkdir(exist_ok=True)
        path = directory / "receipt.json"
        path.write_bytes(data)
        return invoke(repo, "submit", *auth(task), "--status", status, "--result-file", path)
    previous = sys.stdin
    sys.stdin = io.StringIO(data.decode())
    try:
        return mdf(sys.executable, "hub", "submit", "--repo", str(repo), *auth(task),
                   "--status", status, "--result-file", "-")
    finally:
        sys.stdin = previous


def clean_slot(tmp_path):
    repo = replicated(tmp_path)
    task = take(repo, route(repo, "--external", "all"), "rev")
    packet = read(repo.parent / "run/shard-r1.json")
    return repo, task, packet, answer(packet)


def dirty_slot(tmp_path):
    repo = local_repo(tmp_path)
    (repo / "src/service.py").write_text("dirty\n")
    task = take(repo, route(repo, "--external", "all"), "rev")
    packet = read(repo.parent / "run/shard-r1.json")
    return repo, task, packet, answer(packet)


def _review_repo(tmp_path, *, reviewers, strategy, files):
    repo = local_repo(tmp_path)
    git(repo, "checkout", "-b", "feature/service-health")
    root = repo / "changes/unreleased/service-health"
    root.mkdir(parents=True, exist_ok=True)
    roster = freeze_roster("feature")
    roster.update(reviewers=reviewers, review_strategy=strategy)
    ledger = dict(branch="feature/service-health", slug="service-health", roster=roster, start_commit=sha(repo))
    (root / "delivery.json").write_text(json.dumps(ledger))
    for rel, text in files.items():
        (repo / rel).write_text(text)
    commit(repo)
    return repo


def _page_receipt(packet, evidence, *, page_index=None):
    row = boundary(packet)
    for check in row["checks"]:
        check["evidence"] = evidence
    if page_index is not None:
        row["page_index"] = page_index
    return row


def single_boundary(python_exe, tmp_path):
    repo = _review_repo(tmp_path, reviewers=1, strategy="replicate", files={"src/review.py": "changed = True\n"})
    run = tmp_path / "run"
    payload(mdf(python_exe, "review-packet", "--repo", str(repo), "--output-dir", str(run)))
    row = answer(read(run / "shard-r1.json"))
    row["handoff_digest"]["boundary_hints"] = ["src/review.py:1"]
    save(run / "reports/r1.json", row)
    staged = payload(stage(python_exe, repo, run))["result"]
    assert staged["boundary_required"] and staged["pages"] == 1
    saved = read(run / "plan.json")
    path = tmp_path / "dispatch.json"
    save(path, dict(delivery_slug="service-health", round="first", instructions="边界", run_dir=str(run),
                    **{k: saved[k] for k in ("left", "head", "snapshot_digest", "plan_sha256")}))
    task = hub(repo, "dispatch", "--kind", "code-review-boundary", "--slot", "reviewer-2", "--external", "all",
               "--payload-file", path)["task"]
    hub(repo, "claim", "--worker-id", "bound", "--role", "reviewer")
    packet = read(run / "boundary-packet.json")
    return repo, dict(task, worker_id="bound"), packet, _page_receipt(packet, "src/review.py:1"), run


def paged_boundary(python_exe, tmp_path):
    """单轮双槽真实分页，仍经真实 review-packet、stage 与 Hub 生成多页边界授权。"""
    repo = _review_repo(tmp_path, reviewers=2, strategy="partition",
                        files={"src/a.py": "a = 1\n", "src/b.py": "b = 2\n"})
    run = tmp_path / "run"
    payload(mdf(python_exe, "review-packet", "--repo", str(repo), "--output-dir", str(run)))
    for file in sorted(run.glob("shard-*.json")):
        pkt = read(file)
        row = answer(pkt)
        target = pkt["paths"][0]
        for name in row["handoff_digest"]:
            row["handoff_digest"][name] = [f"{target}:1 " + "\x01" * 220 for _ in range(20)]
        save(run / "reports" / (row["id"] + ".json"), row)
    size = payload(stage(python_exe, repo, run))["result"]["pages"]
    assert size >= 2
    saved = read(run / "plan.json")
    path = tmp_path / "dispatch.json"
    save(path, dict(delivery_slug="service-health", round="paged", instructions="逐页核对", run_dir=str(run),
                    **{k: saved[k] for k in ("left", "head", "snapshot_digest", "plan_sha256")}))
    slot = "reviewer-" + str(len(saved["plan"]["slots"]) + 1)
    task = hub(repo, "dispatch", "--kind", "code-review-boundary", "--slot", slot, "--external", "all",
               "--payload-file", path)["task"]
    hub(repo, "claim", "--worker-id", "pages", "--role", "reviewer")
    rows, pages = [], []
    for i in range(1, size + 1):
        page = read(run / f"boundary-{i}.json")
        pages.append(page)
        rows.append(_page_receipt(page, "src/a.py:1", page_index=i))
    return repo, dict(task, worker_id="pages"), read(run / "boundary-packet.json"), {"pages": rows}, run, pages


def multi_boundary(python_exe, tmp_path, *, changed=101):
    other, repo, full = prepare(python_exe, tmp_path, 0, large_old=True)
    incoming(other, changed, 0)
    _, opts = integrate(python_exe, repo, tmp_path)
    run = full / "next"
    payload(mdf(python_exe, "review-packet", "--repo", str(repo), "--output-dir", str(run), *opts))
    for file in run.glob("shard-*.json"):
        row = answer(read(file))
        for name in row["handoff_digest"]:
            row["handoff_digest"][name] = [f"src/new{i}.py:1 " + "\x01" * 220 for i in range(30)]
        save(run / "reports" / (row["id"] + ".json"), row)
    size = payload(stage(python_exe, repo, run))["result"]["pages"]
    assert size > 1
    saved = read(run / "plan.json")
    path = tmp_path / "dispatch.json"
    save(path, dict(delivery_slug="service-health", round="paged", instructions="逐页核对", run_dir=str(run),
                    single_incremental=True, **{k: saved[k] for k in ("left", "head", "snapshot_digest", "plan_sha256")}))
    slot = "reviewer-" + str(len(saved["plan"]["slots"]) + 1)
    task = hub(repo, "dispatch", "--kind", "code-review-boundary", "--slot", slot, "--external", "all",
               "--payload-file", path)["task"]
    hub(repo, "claim", "--worker-id", "pages", "--role", "reviewer")
    rows, pages = [], []
    for i in range(1, size + 1):
        page = read(run / f"boundary-{i}.json")
        pages.append(page)
        previous = [dict(id=item["id"], state="not_applicable", evidence="tool.py:1")
                    for item in page["assigned_previous_findings"]]
        rows.append(dict(respond(page), page_index=i, previous_findings=previous))
    return repo, dict(task, worker_id="pages"), read(run / "boundary-packet.json"), {"pages": rows}, run, pages


def findings_for(packet, count=5):
    slot = packet["slot"]["slot_id"]
    path = packet["paths"][0]
    rnd = packet["round_number"]
    return [dict(id=f"r{rnd}-{slot}-f{i}", path=path, line=1, priority=2, trigger="触发", impact="影响",
                 evidence=path + ":1") for i in range(1, count + 1)]


def reject(repo, task, body, path, *, staging=False, code="invalid_review_report"):
    before = snapshot(repo, task)
    err = error(submit_raw(repo, task, json.dumps(body, ensure_ascii=False), staging=staging))
    assert err["error"] == code
    if code == "invalid_review_report":
        assert err["details"]["path"] == path and path in err["message"]
    assert snapshot(repo, task) == before
    return err


def regular_bytes(path):
    assert stat.S_ISREG(path.lstat().st_mode), path
    return path.read_bytes()


def entries(directory):
    assert directory.resolve(strict=True) == directory and stat.S_ISDIR(directory.lstat().st_mode)
    return {path.name for path in directory.iterdir()}


def succeed(repo, task, body, *, staging=False):
    raw = json.dumps(body, ensure_ascii=False).encode()
    folder = hub_root(repo) / "tasks" / task["task_id"] / "results"
    name = digest(raw) + ".json"
    for _ in range(2):
        payload(submit_raw(repo, task, raw, staging=staging))
        assert entries(folder) == {name}
        stored = regular_bytes(folder / name)
        row = live(repo, task)
        assert stored == raw and digest(stored) == row["result_sha256"]
        assert row["status"] == row["result_status"] == "done"
        assert row["result_ref"] == f"tasks/{task['task_id']}/results/{name}"
        for key in ("task_id", "worker_id", "attempt"):
            assert encode(row[key]) == encode(task[key])
    return raw


def rewrite_payload(repo, task, mutate):
    root = hub_root(repo)
    with transaction(root) as state:
        live_task = state["active"][task["task_id"]]
        directory = root / "tasks" / task["task_id"]
        path = directory / f"input-{live_task['attempt']}-{live_task['envelope_hash']}.json"
        envelope = json.loads(path.read_text())
        mutate(envelope["shared"]["payload"])
        raw = encode(envelope)
        digest_value = digest(raw)
        (directory / f"input-{live_task['attempt']}-{digest_value}.json").write_bytes(raw)
        live_task["envelope_hash"] = digest_value
        (directory / "task.json").write_text(json.dumps(envelope, ensure_ascii=False))
    task["envelope_hash"] = live_task["envelope_hash"]
    return envelope["shared"]["payload"]


def reseal(packet):
    body = {key: value for key, value in packet.items() if key != "packet_sha256"}
    packet["packet_sha256"] = stamp(body)
    return packet


@pytest.mark.parametrize("staging", [False, True])
def test_four_forms_reject_then_repair(python_exe, tmp_path, staging):
    repo, task, packet, row = clean_slot(tmp_path / "clean")
    bad = dict(row, findings=[dict(id=f"r{packet['round_number']}-{packet['slot']['slot_id']}-f1",
                                   path=packet["paths"][0], line=1, trigger="t", impact="i",
                                   evidence=packet["paths"][0] + ":1")])
    reject(repo, task, bad, "$.findings[0].priority", staging=staging)
    succeed(repo, task, row, staging=staging)
    changed = dict(row, handoff_digest=dict(row["handoff_digest"], exported_changes=["note:1"]))
    assert error(submit_raw(repo, task, json.dumps(changed).encode(), staging=staging))["error"] == "hub_conflict"
    waited = hub(repo, "wait", "--task", task["task_id"], "--timeout", "5")
    assert waited["results"][task["task_id"]] == row
    hub(repo, "release", *ids(task))

    repo, task, packet, row = dirty_slot(tmp_path / "dirty")
    bad = dict(row, findings=[dict(id=f"r{packet['round_number']}-{packet['slot']['slot_id']}-f1",
                                   path=packet["paths"][0], line=1, trigger="t", impact="i",
                                   evidence=packet["paths"][0] + ":1")])
    reject(repo, task, bad, "$.findings[0].priority", staging=staging)
    succeed(repo, task, row, staging=staging)
    hub(repo, "release", *ids(task))

    repo, task, packet, row, _ = single_boundary(python_exe, tmp_path / "single")
    bad = dict(row)
    bad.pop("packet_sha256")
    reject(repo, task, bad, "$.packet_sha256", staging=staging)
    succeed(repo, task, row, staging=staging)
    hub(repo, "release", *ids(task))

    # staging=True 保留原始跨流程多页边界正例（incremental-integration + previous_findings + release）。
    if staging:
        repo, task, packet, body, run, _ = multi_boundary(python_exe, tmp_path / "multi", changed=30)
    else:
        repo, task, packet, body, run, _ = paged_boundary(python_exe, tmp_path / "multi")
    bad = json.loads(json.dumps(body))
    bad["pages"][1].pop("packet_sha256")
    reject(repo, task, bad, "$.pages[1].packet_sha256", staging=staging)
    succeed(repo, task, body, staging=staging)
    assert invoke(repo, "release", *ids(task)).returncode
    for i, page in enumerate(body["pages"], 1):
        save(run / f"reports/boundary-{i}.json", page)
    hub(repo, "release", *ids(task))


def test_wait_timeout_is_wait_own_change(tmp_path):
    repo, task, packet, row = clean_slot(tmp_path)
    bad = dict(row)
    bad.pop("packet_sha256")
    reject(repo, task, bad, "$.packet_sha256")
    waited = hub(repo, "wait", "--task", task["task_id"], "--timeout", ".05")
    assert task["task_id"] not in waited.get("results", {})
    assert waited["tasks"][0]["status"] == "timed_out"
    assert not results(repo, task)


def test_protocol_guards(tmp_path, monkeypatch):
    repo, task, packet, row = clean_slot(tmp_path / "guard")
    for raw in (b"[]", b"null"):
        assert error(submit_raw(repo, task, raw))["error"] == "hub_conflict"
        assert error(submit_raw(repo, task, raw, staging=True))["error"] == "hub_conflict"
        assert live(repo, task)["status"] == "active" and not results(repo, task)
    payload(submit_raw(repo, task, json.dumps({"reason": "later"}), status="blocked"))
    failed_repo = local_repo(tmp_path / "failed")
    failed = take(failed_repo, route(failed_repo, "--external", "all"), "rev")
    payload(report(failed_repo, failed, monkeypatch, "failed"))
    repo, task, packet, row = clean_slot(tmp_path / "auth")
    assert report(repo, dict(task, worker_id="late"), monkeypatch, body=json.dumps(row)).returncode
    assert report(repo, dict(task, attempt=0), monkeypatch, body=json.dumps(row)).returncode
    hub(repo, "pause", *ids(task))
    assert hub(repo, "heartbeat", *auth(task), "--paused") == "paused"
    assert report(repo, task, monkeypatch, body=json.dumps(row)).returncode
    native_repo = replicated(tmp_path / "native")
    native = route(native_repo)
    payload(report(native_repo, native, monkeypatch))
    repo, task, packet, row = clean_slot(tmp_path / "stage")
    outside = tmp_path / "outside.json"
    outside.write_text(json.dumps(row))
    assert invoke(repo, "submit", *auth(task), "--status", "done", "--result-file", outside).returncode
    staging = hub_root(repo) / "tasks" / task["task_id"] / "staging"
    staging.mkdir()
    real = staging / "real.json"
    real.write_text(json.dumps(row))
    alias = staging / "alias.json"
    alias.symlink_to(real)
    assert invoke(repo, "submit", *auth(task), "--status", "done", "--result-file", alias).returncode
    hub(repo, "pause", *ids(task))
    assert live(repo, task)["status"] == "pausing"
    payload(submit_raw(repo, task, json.dumps(row)))
    from support_hub import delivery
    owner, _ = delivery(tmp_path / "owner")
    job = route(owner, kind="design", slot="designer")
    payload(report(owner, job, monkeypatch))


@pytest.mark.parametrize("mutate,path", [
    (lambda row: row["findings"][4].pop("priority"), "$.findings[4].priority"),
    (lambda row: row["findings"][4].__setitem__("priority", True), "$.findings[4].priority"),
    (lambda row: row["findings"][4].__setitem__("priority", 2.0), "$.findings[4].priority"),
    (lambda row: row["findings"][4].__setitem__("priority", "2"), "$.findings[4].priority"),
    (lambda row: row["findings"][4].__setitem__("priority", None), "$.findings[4].priority"),
    (lambda row: row["findings"][4].__setitem__("priority", -1), "$.findings[4].priority"),
    (lambda row: row["findings"][4].__setitem__("priority", 4), "$.findings[4].priority"),
    (lambda row: row["findings"][0].__setitem__("extra", 1), "$.findings[0].extra"),
    (lambda row: row["findings"][0].__setitem__("trigger", "  "), "$.findings[0].trigger"),
    (lambda row: row["findings"][0].__setitem__("line", 0), "$.findings[0].line"),
    (lambda row: row["findings"][0].__setitem__("line", True), "$.findings[0].line"),
    (lambda row: row["findings"][0].__setitem__("line", 1.0), "$.findings[0].line"),
    (lambda row: row.__setitem__("rules_sha256", "0" * 64), "$.rules_sha256"),
    (lambda row: row.__setitem__("slot_id", "other"), "$.slot_id"),
    (lambda row: row.__setitem__("paths", []), "$.paths"),
    (lambda row: row["handoff_digest"].__setitem__("exported_changes", ["x"] * 31), "$.handoff_digest.exported_changes"),
    (lambda row: row["handoff_digest"].__setitem__("boundary_hints", ["x" * 241]), "$.handoff_digest.boundary_hints[0]"),
    (lambda row: row["handoff_digest"].__setitem__("exported_changes", ["  "]), "$.handoff_digest.exported_changes[0]"),
    (lambda row: row.pop("incomplete"), "$.incomplete"),
    (lambda row: row.__setitem__("incomplete", "x"), "$.incomplete"),
    (lambda row: row.__setitem__("incomplete", None), "$.incomplete"),
    (lambda row: row.__setitem__("incomplete", ["x"]), "$.incomplete"),
    (lambda row: row.pop("packet_sha256"), "$.packet_sha256"),
    (lambda row: row.__setitem__("packet_sha256", 1), "$.packet_sha256"),
    (lambda row: row.__setitem__("packet_sha256", "0" * 64), "$.packet_sha256"),
])
def test_slot_field_mutations(tmp_path, mutate, path):
    repo, task, packet, row = clean_slot(tmp_path)
    body = dict(answer(packet), findings=findings_for(packet))
    mutate(body)
    reject(repo, task, body, path)
    good = dict(answer(packet), findings=[dict(findings_for(packet, 1)[0], priority=0)])
    payload(submit_raw(repo, task, json.dumps(good)))


def test_slot_priority_three(tmp_path):
    other = clean_slot(tmp_path)
    payload(submit_raw(other[0], other[1], json.dumps(dict(answer(other[2]), findings=[
        dict(findings_for(other[2], 1)[0], priority=3)]))))


class BoundaryAttempt:
    """只复用本进程内同形态、尚未提交成功的授权。"""

    def __init__(self, shape, worker, root):
        self.shape, self.worker, self.root = shape, worker, root
        self.nodeids = []
        self.task = {}

    def trace(self, event, reason=None):
        print("boundary-attempt", json.dumps(dict(
            event=event, reason=reason, xdist=self.worker, pid=os.getpid(), shape=self.shape,
            worker_id=self.task.get("worker_id"), task_id=self.task.get("task_id"), attempt=self.task.get("attempt"),
            root=str(self.root), nodeids=self.nodeids,
        ), ensure_ascii=False))

    def prepare(self, python_exe):
        if self.shape == "S":
            self.repo, self.task, self.packet, self.good, self.run = single_boundary(python_exe, self.root)
            self.pages = []
            assert self.good["checks"] and self.good["findings"] == []
            assert self.packet["total_pages"] == 1
        else:
            self.repo, self.task, self.packet, self.good, self.run, self.pages = paged_boundary(python_exe, self.root)
            assert len(self.good["pages"]) == len(self.pages) == self.packet["total_pages"] >= 2
        self.directory = hub_root(self.repo) / "tasks" / self.task["task_id"]
        self.original = encode([self.good, self.packet, self.pages])
        self.files = self.snapshot_files()
        self.active = live(self.repo, self.task)
        assert self.active["status"] == "active"
        assert self.active["deadline"] is None and self.active["rejections"] == self.active["failures"] == 0
        for key in ("task_id", "attempt", "worker_id", "deadline", "rejections", "failures", "envelope_hash"):
            assert encode(self.active[key]) == encode(self.task[key])
        assert not {"result_ref", "result_sha256", "result_status", "output_sha"}.intersection(self.active)

    def snapshot_files(self):
        # 先检查磁盘，避免 status 的 transaction 恢复终态 receipt、改变异常现场。
        names = entries(self.directory)
        empty = {name: entries(self.directory / name) for name in ("results", "receipts") if name in names}
        assert not any(empty.values()), empty
        inputs = {name: regular_bytes(self.directory / name) for name in names
                  if name == "task.json" or (name.startswith("input-") and name.endswith(".json"))}
        raw = inputs[f"input-{self.task['attempt']}-{self.task['envelope_hash']}.json"]
        assert digest(raw) == self.task["envelope_hash"]
        assert encode(json.loads(inputs["task.json"])) == raw
        shared = json.loads(raw)["shared"]
        for key in ("task_id", "attempt"):
            assert encode(shared[key]) == encode(self.task[key])
        grant = shared["payload"]
        assert encode(grant["packet"]) == encode(self.packet)
        if self.pages:
            assert grant["boundary_dir"] == str(self.run)
        else:
            assert "boundary_dir" not in grant
        files = {name: digest(data) for name, data in inputs.items()}
        for name in entries(self.run) - {"reports"}:
            files[f"run/{name}"] = digest(regular_bytes(self.run / name))
        for name in entries(self.run / "reports"):
            files[f"reports/{name}"] = digest(regular_bytes(self.run / "reports" / name))
        assert "run/boundary-packet.json" in files
        for index in range(1, len(self.pages) + 1):
            assert f"run/boundary-{index}.json" in files
        return empty, files

    def check(self):
        assert encode([self.good, self.packet, self.pages]) == self.original
        assert self.snapshot_files() == self.files
        assert encode(live(self.repo, self.task)) == encode(self.active)

    def finish(self):
        self.trace("teardown")
        try:
            self.check()
            succeed(self.repo, self.task, deepcopy(self.good))
        except BaseException as exc:
            self.trace("failed", str(exc))
            raise
        self.trace("done")


@pytest.fixture(scope="session")
def boundary_attempts():
    healthy = {}
    yield healthy
    # 某份授权收尾失败时，仍要检查其他健康授权。
    with ExitStack() as stack:
        for attempt in healthy.values():
            stack.callback(attempt.finish)


def swap_pages(body, attempt):
    pages = body["pages"]
    pages[0], pages[1] = pages[1], pages[0]


def omit_priority(body, attempt):
    assigned = attempt.pages[1]["assigned_previous_findings"]
    path = assigned[0]["path"] if assigned else "src/a.py"
    rnd = attempt.pages[1]["round_number"]
    body["pages"][1]["findings"] = [dict(id=f"r{rnd}-boundary-f1", path=path, line=1, trigger="t", impact="i",
                                         evidence=path + ":1")]


def receipt(label, mutate, path, reason):
    return pytest.param(label[0], mutate, path, reason, id=label)


@pytest.mark.parametrize("shape,mutate,path,reason", [
    receipt("S-page", lambda b, a: b.update(page_index=1), "$.page_index", "为额外字段"),
    receipt("S-pages", lambda b, a: b.update(pages=[]), "$.pages", "为额外字段"),
    receipt("S-checks", lambda b, a: b.update(checks=[]), "$.checks", "边界 checks 缺项或重复"),
    receipt("S-dup", lambda b, a: b["checks"].append(b["checks"][0]), "$.checks", "边界 checks 缺项或重复"),
    receipt("S-checkid", lambda b, a: b["checks"][0].update(boundary_id="not-assigned"), "$.checks[0].boundary_id", "边界 checks 缺项或重复"),
    receipt("S-enum", lambda b, a: b["checks"][0].update(result="maybe"), "$.checks[0].result", "不在允许值内"),
    receipt("S-anchor", lambda b, a: b["checks"][0].update(evidence="no-anchor"), "$.checks[0].evidence", "边界检查需要定位证据"),
    receipt("S-finding", lambda b, a: b["checks"][0].update(result="finding"), "$.findings", "边界缺少 finding"),
    receipt("M-extra", lambda b, a: b.update(packet_sha256=a.packet["packet_sha256"]), "$.packet_sha256", "为额外字段"),
    receipt("M-wrong", lambda b, a: b.update(packet_sha256="0" * 64), "$.packet_sha256", "为额外字段"),
    receipt("M-key", lambda b, a: b.update(extra=1), "$.extra", "为额外字段"),
    receipt("M-pages0", lambda b, a: b.pop("pages"), "$.pages", "缺失"),
    receipt("M-pages1", lambda b, a: b.update(pages="oops"), "$.pages", "必须为 array"),
    receipt("M-pages2", lambda b, a: b.update(pages=None), "$.pages", "必须为 array"),
    receipt("M-pages3", lambda b, a: b.update(pages=[]), "$.pages", "分页回执数量不符"),
    receipt("M-short", lambda b, a: b["pages"].pop(), "$.pages", "分页回执数量不符"),
    receipt("M-long", lambda b, a: b["pages"].append(b["pages"][0]), "$.pages", "分页回执数量不符"),
    receipt("M-strpage", lambda b, a: b["pages"].__setitem__(0, "x"), "$.pages[0]", "须为对象"),
    receipt("M-nullpage", lambda b, a: b["pages"].__setitem__(0, None), "$.pages[0]", "须为对象"),
    receipt("M-pairpage", lambda b, a: b["pages"].__setitem__(0, list(b["pages"][0].items())), "$.pages[0]", "须为对象"),
    receipt("M-trueidx", lambda b, a: b["pages"][0].update(page_index=True), "$.pages[0].page_index", "必须为 integer"),
    receipt("M-floatidx", lambda b, a: b["pages"][0].update(page_index=1.0), "$.pages[0].page_index", "必须为 integer"),
    receipt("M-swap", swap_pages, "$.pages[0].page_index", "与授权页序不符"),
    receipt("M-dupage", lambda b, a: b["pages"].__setitem__(1, deepcopy(b["pages"][0])), "$.pages[1].page_index", "与授权页序不符"),
    receipt("M-missfp", lambda b, a: b["pages"][1].pop("packet_sha256"), "$.pages[1].packet_sha256", "缺失"),
    receipt("M-typefp", lambda b, a: b["pages"][1].update(packet_sha256=1), "$.pages[1].packet_sha256", "必须为 string"),
    receipt("M-crossfp", lambda b, a: b["pages"][1].update(packet_sha256=b["pages"][0]["packet_sha256"]), "$.pages[1].packet_sha256", "与授权指纹不符"),
    receipt("M-wrongfp", lambda b, a: b["pages"][1].update(packet_sha256="0" * 64), "$.pages[1].packet_sha256", "与授权指纹不符"),
    receipt("M-pageextra", lambda b, a: b["pages"][1].update(extra=1), "$.pages[1].extra", "为额外字段"),
    receipt("M-pageinc", lambda b, a: b["pages"][1].update(incomplete=["x"]), "$.pages[1].incomplete", "须为空数组"),
    receipt("M-pagepri", omit_priority, "$.pages[1].findings[0].priority", "缺失"),
])
def test_boundary_receipt_reject(request, python_exe, worker_id, tmp_path_factory, boundary_attempts, shape, mutate, path, reason):
    # 先取出，整项通过才放回。任一异常都不会让旧任务被重用或成功提交。
    attempt = boundary_attempts.pop(shape, None)
    if attempt is None:
        attempt = BoundaryAttempt(shape, worker_id, tmp_path_factory.mktemp(f"boundary-{shape}"))
    attempt.nodeids.append(request.node.nodeid)
    try:
        if not attempt.task:
            attempt.prepare(python_exe)
        attempt.check()
        body = deepcopy(attempt.good)
        mutate(body, attempt)
        err = error(submit_raw(attempt.repo, attempt.task, json.dumps(body, ensure_ascii=False)))
        assert err["error"] == "invalid_review_report"
        assert err["details"]["path"] == path
        assert path in err["message"] and reason in err["message"]
        attempt.check()
    except BaseException as exc:
        attempt.trace("invalidated", str(exc))
        raise
    boundary_attempts[shape] = attempt


def test_boundary_release_missing_reports(python_exe, tmp_path):
    repo, task, _, body, _, _ = paged_boundary(python_exe, tmp_path)
    payload(submit_raw(repo, task, json.dumps(body)))
    assert invoke(repo, "release", *ids(task)).returncode


@pytest.mark.parametrize("label,code", [
    pytest.param(label, code, id=label)
    for code, labels in (
        ("hub_path", ("symlink", "dangling", "indexlink", "subdir", "indexdir", "fifo", "relative", "dirlink")),
        ("hub_corrupt", ("missing", "missindex", "extrafile", "json", "mismatch", "reseal", "nodir", "emptydir", "gonedir", "filedir")),
    )
    for label in labels
])
def test_boundary_input_guard(python_exe, tmp_path, label, code):
    # 每项保留独立 tmp_path 现场与独立目录破坏，仍由真实 stage 生成多页边界授权。
    repo, task, _, body, run, _ = paged_boundary(python_exe, tmp_path)
    first, second, index = run / "boundary-1.json", run / "boundary-2.json", run / "boundary-packet.json"
    match label:
        case "symlink" | "indexlink":
            path = first if label == "symlink" else index
            saved = path.rename(run / ("saved.json" if path == first else "saved-index.json"))
            path.symlink_to(saved)
        case "dangling":
            first.unlink()
            first.symlink_to(run / "missing.json")
        case "subdir" | "indexdir":
            path = first if label == "subdir" else index
            path.unlink()
            path.mkdir()
        case "fifo":
            second.unlink()
            os.mkfifo(second)
        case "missing":
            second.unlink()
        case "missindex":
            index.unlink()
        case "extrafile":
            (run / "boundary-9.json").write_text("{}")
        case "json":
            first.write_text("{")
        case "mismatch":
            save(index, dict(read(index), rules_sha256="0" * 64))
        case "reseal":
            save(first, reseal(dict(read(first), rules_sha256="0" * 64)))
        case "relative":
            rewrite_payload(repo, task, lambda payload: payload.update(boundary_dir="relative-run"))
        case "nodir":
            rewrite_payload(repo, task, lambda payload: payload.pop("boundary_dir"))
        case "emptydir":
            rewrite_payload(repo, task, lambda payload: payload.update(boundary_dir=""))
        case "gonedir":
            run.rename(run.with_name(run.name + "-gone"))
        case "filedir":
            run.rename(run.with_name(run.name + "-file"))
            run.write_text("not-a-dir")
        case "dirlink":
            real = run.rename(run.with_name(run.name + "-real"))
            run.symlink_to(real)
    err = error(submit_raw(repo, task, json.dumps(body)))
    assert err["error"] == code
    assert live(repo, task)["status"] == "active" and not results(repo, task)


def test_pages_sha256_index_and_dirty_guards(python_exe, tmp_path):
    repo, task, packet, body, run, pages = paged_boundary(python_exe, tmp_path / "digest")
    stamps = packet["pages"]

    def to_digest(payload):
        index = dict(payload["packet"])
        index.pop("pages")
        index["pages_sha256"] = stamp(stamps)
        payload["packet"] = reseal(index)
        save(run / "boundary-packet.json", payload["packet"])

    rewrite_payload(repo, task, to_digest)
    payload(submit_raw(repo, task, json.dumps(body)))
    repo, task, packet, body, run, pages = paged_boundary(python_exe, tmp_path / "digestbad")
    stamps = packet["pages"]

    def bad_digest(payload):
        index = dict(payload["packet"])
        index.pop("pages")
        index["pages_sha256"] = "0" * 64
        payload["packet"] = reseal(index)
        save(run / "boundary-packet.json", payload["packet"])

    rewrite_payload(repo, task, bad_digest)
    err = error(submit_raw(repo, task, json.dumps(body)))
    assert err["error"] == "hub_corrupt" and live(repo, task)["status"] == "active" and not results(repo, task)

    repo, task, packet, row = dirty_slot(tmp_path / "layer")
    layer = repo.parent / "run" / ("layer-" + packet["layers"][packet["paths"][0]]["worktree"]["oid"])
    layer.rename(layer.with_suffix(".saved"))
    err = error(submit_raw(repo, task, json.dumps(row)))
    assert err["error"] and live(repo, task)["status"] == "active" and not results(repo, task)
    layer.with_suffix(".saved").rename(layer)
    (repo / "src/service.py").write_text("drift\n")
    err = error(submit_raw(repo, task, json.dumps(row)))
    assert err["error"] and live(repo, task)["status"] == "active" and not results(repo, task)
