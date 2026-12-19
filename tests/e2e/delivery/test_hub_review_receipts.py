"""Hub 首次审查 done 交卷的回执校验、输入完整性与失败原子性。"""
import io
import json
import os
import sys
from pathlib import Path

import pytest

from mdf_core.hub.store import digest, encode, hub_root, transaction
from mdf_core.lifecycle.delivery_state import digest as stamp
from mdf_test_support import mdf, payload
from support_delivery import local_repo
from support_hub import auth, envelope_of, hub, ids, invoke, report, replicated, route, take
from test_review_integration import incoming, integrate, prepare, respond
from test_review_packets import answer, boundary, make_run, read, save, stage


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


def single_boundary(python_exe, tmp_path):
    repo, run = make_run(python_exe, tmp_path)
    save(run / "reports/r1.json", answer(read(run / "shard-r1.json"), True))
    save(run / "reports/r2.json", answer(read(run / "shard-r2.json")))
    assert payload(stage(python_exe, repo, run))["result"]["boundary_required"]
    saved = read(run / "plan.json")
    path = tmp_path / "dispatch.json"
    save(path, dict(delivery_slug="service-health", round="first", instructions="边界", run_dir=str(run),
                    **{k: saved[k] for k in ("left", "head", "snapshot_digest", "plan_sha256")}))
    task = hub(repo, "dispatch", "--kind", "code-review-boundary", "--slot", "reviewer-3", "--external", "all",
               "--payload-file", path)["task"]
    hub(repo, "claim", "--worker-id", "bound", "--role", "reviewer")
    packet = read(run / "boundary-packet.json")
    return repo, dict(task, worker_id="bound"), packet, boundary(packet), run


def multi_boundary(python_exe, tmp_path):
    other, repo, full = prepare(python_exe, tmp_path, 0, large_old=True)
    incoming(other, 101, 0)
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


def succeed(repo, task, body, *, staging=False):
    raw = json.dumps(body, ensure_ascii=False).encode()
    payload(submit_raw(repo, task, raw, staging=staging))
    stored = results(repo, task)[0].read_bytes()
    assert stored == raw and digest(stored) == live(repo, task)["result_sha256"]
    payload(submit_raw(repo, task, raw, staging=staging))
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

    repo, task, packet, body, run, _ = multi_boundary(python_exe, tmp_path / "multi")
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
    other = clean_slot(tmp_path / "p3")
    payload(submit_raw(other[0], other[1], json.dumps(dict(answer(other[2]), findings=[
        dict(findings_for(other[2], 1)[0], priority=3)]))))


def test_boundary_and_input_guards(python_exe, tmp_path):
    repo, task, packet, row, _ = single_boundary(python_exe, tmp_path / "page")
    reject(repo, task, dict(row, page_index=1), "$.page_index")
    repo, task, packet, row, _ = single_boundary(python_exe, tmp_path / "pages")
    reject(repo, task, dict(row, pages=[]), "$.pages")
    repo, task, packet, row, _ = single_boundary(python_exe, tmp_path / "checks")
    reject(repo, task, dict(row, checks=[]), "$.checks")
    repo, task, packet, row, _ = single_boundary(python_exe, tmp_path / "dup")
    reject(repo, task, dict(row, checks=row["checks"] + row["checks"][:1]), "$.checks")
    repo, task, packet, row, _ = single_boundary(python_exe, tmp_path / "checkid")
    bad = json.loads(json.dumps(row))
    bad["checks"][0]["boundary_id"] = "not-assigned"
    reject(repo, task, bad, "$.checks[0].boundary_id")
    repo, task, packet, row, _ = single_boundary(python_exe, tmp_path / "enum")
    bad = json.loads(json.dumps(row))
    bad["checks"][0]["result"] = "maybe"
    reject(repo, task, bad, "$.checks[0].result")
    repo, task, packet, row, _ = single_boundary(python_exe, tmp_path / "anchor")
    bad = json.loads(json.dumps(row))
    bad["checks"][0]["evidence"] = "no-anchor"
    reject(repo, task, bad, "$.checks[0].evidence")
    repo, task, packet, row, _ = single_boundary(python_exe, tmp_path / "finding")
    bad = json.loads(json.dumps(row))
    bad["checks"][0]["result"] = "finding"
    reject(repo, task, bad, "$.findings")
    repo, task, packet, body, run, pages = multi_boundary(python_exe, tmp_path / "extra")
    reject(repo, task, dict(body, packet_sha256=packet["packet_sha256"]), "$.packet_sha256")
    repo, task, packet, body, run, pages = multi_boundary(python_exe, tmp_path / "wrong")
    reject(repo, task, dict(body, packet_sha256="0" * 64), "$.packet_sha256")
    repo, task, packet, body, run, pages = multi_boundary(python_exe, tmp_path / "key")
    reject(repo, task, dict(body, extra=1), "$.extra")
    for index, (mutated, path) in enumerate((({}, "$.pages"), ({"pages": "oops"}, "$.pages"),
                                             ({"pages": None}, "$.pages"), ({"pages": []}, "$.pages"))):
        repo, task, packet, body, run, pages = multi_boundary(python_exe, tmp_path / f"pages{index}")
        reject(repo, task, mutated, path)
    repo, task, packet, body, run, pages = multi_boundary(python_exe, tmp_path / "short")
    reject(repo, task, {"pages": body["pages"][:-1]}, "$.pages")
    repo, task, packet, body, run, pages = multi_boundary(python_exe, tmp_path / "long")
    reject(repo, task, {"pages": body["pages"] + body["pages"][:1]}, "$.pages")
    repo, task, packet, body, run, pages = multi_boundary(python_exe, tmp_path / "strpage")
    bad = json.loads(json.dumps(body))
    bad["pages"][0] = "x"
    reject(repo, task, bad, "$.pages[0]")
    repo, task, packet, body, run, pages = multi_boundary(python_exe, tmp_path / "nullpage")
    bad = json.loads(json.dumps(body))
    bad["pages"][0] = None
    reject(repo, task, bad, "$.pages[0]")
    repo, task, packet, body, run, pages = multi_boundary(python_exe, tmp_path / "pairpage")
    bad = json.loads(json.dumps(body))
    bad["pages"][0] = list(bad["pages"][0].items())
    reject(repo, task, bad, "$.pages[0]")
    repo, task, packet, body, run, pages = multi_boundary(python_exe, tmp_path / "trueidx")
    bad = json.loads(json.dumps(body))
    bad["pages"][0]["page_index"] = True
    reject(repo, task, bad, "$.pages[0].page_index")
    repo, task, packet, body, run, pages = multi_boundary(python_exe, tmp_path / "floatidx")
    bad = json.loads(json.dumps(body))
    bad["pages"][0]["page_index"] = 1.0
    reject(repo, task, bad, "$.pages[0].page_index")
    repo, task, packet, body, run, pages = multi_boundary(python_exe, tmp_path / "swap")
    bad = json.loads(json.dumps(body))
    bad["pages"][0], bad["pages"][1] = bad["pages"][1], bad["pages"][0]
    reject(repo, task, bad, "$.pages[0].page_index")
    repo, task, packet, body, run, pages = multi_boundary(python_exe, tmp_path / "dupage")
    bad = json.loads(json.dumps(body))
    bad["pages"][1] = json.loads(json.dumps(bad["pages"][0]))
    reject(repo, task, bad, "$.pages[1].page_index")
    repo, task, packet, body, run, pages = multi_boundary(python_exe, tmp_path / "missfp")
    bad = json.loads(json.dumps(body))
    bad["pages"][1].pop("packet_sha256")
    reject(repo, task, bad, "$.pages[1].packet_sha256")
    repo, task, packet, body, run, pages = multi_boundary(python_exe, tmp_path / "typefp")
    bad = json.loads(json.dumps(body))
    bad["pages"][1]["packet_sha256"] = 1
    reject(repo, task, bad, "$.pages[1].packet_sha256")
    repo, task, packet, body, run, pages = multi_boundary(python_exe, tmp_path / "crossfp")
    bad = json.loads(json.dumps(body))
    bad["pages"][1]["packet_sha256"] = bad["pages"][0]["packet_sha256"]
    reject(repo, task, bad, "$.pages[1].packet_sha256")
    repo, task, packet, body, run, pages = multi_boundary(python_exe, tmp_path / "wrongfp")
    bad = json.loads(json.dumps(body))
    bad["pages"][1]["packet_sha256"] = "0" * 64
    reject(repo, task, bad, "$.pages[1].packet_sha256")
    repo, task, packet, body, run, pages = multi_boundary(python_exe, tmp_path / "pageextra")
    bad = json.loads(json.dumps(body))
    bad["pages"][1]["extra"] = 1
    reject(repo, task, bad, "$.pages[1].extra")
    repo, task, packet, body, run, pages = multi_boundary(python_exe, tmp_path / "pageinc")
    bad = json.loads(json.dumps(body))
    bad["pages"][1]["incomplete"] = ["x"]
    reject(repo, task, bad, "$.pages[1].incomplete")
    repo, task, packet, body, run, pages = multi_boundary(python_exe, tmp_path / "pagepri")
    bad = json.loads(json.dumps(body))
    path = pages[1]["assigned_previous_findings"][0]["path"] if pages[1]["assigned_previous_findings"] else "tool.py"
    bad["pages"][1]["findings"] = [dict(id="r2-boundary-f1", path=path, line=1, trigger="t", impact="i",
                                        evidence=path + ":1")]
    reject(repo, task, bad, "$.pages[1].findings[0].priority")
    repo, task, packet, body, run, pages = multi_boundary(python_exe, tmp_path / "release")
    payload(submit_raw(repo, task, json.dumps(body)))
    assert invoke(repo, "release", *ids(task)).returncode

    def fail_input(label, mutate, code):
        repo, task, packet, body, run, pages = multi_boundary(python_exe, tmp_path / label)
        mutate(repo, task, run)
        err = error(submit_raw(repo, task, json.dumps(body)))
        assert err["error"] == code
        assert live(repo, task)["status"] == "active" and not results(repo, task)

    fail_input("symlink", lambda repo, task, run: ((run / "boundary-1.json").rename(run / "saved.json"),
                                                   (run / "boundary-1.json").symlink_to(run / "saved.json")), "hub_path")
    fail_input("dangling", lambda repo, task, run: ((run / "boundary-1.json").unlink(),
                                                    (run / "boundary-1.json").symlink_to(run / "missing.json")), "hub_path")
    fail_input("indexlink", lambda repo, task, run: ((run / "boundary-packet.json").rename(run / "saved-index.json"),
                                                     (run / "boundary-packet.json").symlink_to(run / "saved-index.json")),
               "hub_path")
    fail_input("subdir", lambda repo, task, run: ((run / "boundary-1.json").unlink(), (run / "boundary-1.json").mkdir()),
               "hub_path")
    fail_input("indexdir", lambda repo, task, run: ((run / "boundary-packet.json").unlink(),
                                                    (run / "boundary-packet.json").mkdir()), "hub_path")
    fail_input("fifo", lambda repo, task, run: ((run / "boundary-2.json").unlink(), os.mkfifo(run / "boundary-2.json")),
               "hub_path")
    fail_input("missing", lambda repo, task, run: (run / "boundary-2.json").unlink(), "hub_corrupt")
    fail_input("missindex", lambda repo, task, run: (run / "boundary-packet.json").unlink(), "hub_corrupt")
    fail_input("extrafile", lambda repo, task, run: (run / "boundary-9.json").write_text("{}"), "hub_corrupt")
    fail_input("json", lambda repo, task, run: (run / "boundary-1.json").write_text("{"), "hub_corrupt")
    fail_input("mismatch", lambda repo, task, run: save(run / "boundary-packet.json", dict(read(run / "boundary-packet.json"),
                                                                                         rules_sha256="0" * 64)),
               "hub_corrupt")

    def reseal_page(repo, task, run):
        page = read(run / "boundary-1.json")
        page["rules_sha256"] = "0" * 64
        save(run / "boundary-1.json", reseal(page))

    fail_input("reseal", reseal_page, "hub_corrupt")

    def relative_dir(repo, task, run):
        rewrite_payload(repo, task, lambda payload: payload.__setitem__("boundary_dir", "relative-run"))

    fail_input("relative", relative_dir, "hub_path")

    def missing_dir_field(repo, task, run):
        rewrite_payload(repo, task, lambda payload: payload.pop("boundary_dir"))

    fail_input("nodir", missing_dir_field, "hub_corrupt")

    def empty_dir_field(repo, task, run):
        rewrite_payload(repo, task, lambda payload: payload.__setitem__("boundary_dir", ""))

    fail_input("emptydir", empty_dir_field, "hub_corrupt")

    def gone_dir(repo, task, run):
        run.rename(run.with_name(run.name + "-gone"))

    fail_input("gonedir", gone_dir, "hub_corrupt")

    def file_dir(repo, task, run):
        gone = run.with_name(run.name + "-file")
        run.rename(gone)
        run.write_text("not-a-dir")

    fail_input("filedir", file_dir, "hub_corrupt")

    def dir_symlink(repo, task, run):
        real = run.with_name(run.name + "-real")
        run.rename(real)
        run.symlink_to(real)

    fail_input("dirlink", dir_symlink, "hub_path")


def test_pages_sha256_index_and_dirty_guards(python_exe, tmp_path):
    repo, task, packet, body, run, pages = multi_boundary(python_exe, tmp_path / "digest")
    stamps = packet["pages"]

    def to_digest(payload):
        index = dict(payload["packet"])
        index.pop("pages")
        index["pages_sha256"] = stamp(stamps)
        payload["packet"] = reseal(index)
        save(run / "boundary-packet.json", payload["packet"])

    rewrite_payload(repo, task, to_digest)
    payload(submit_raw(repo, task, json.dumps(body)))
    repo, task, packet, body, run, pages = multi_boundary(python_exe, tmp_path / "digestbad")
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
