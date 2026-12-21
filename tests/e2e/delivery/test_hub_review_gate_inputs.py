"""补齐审查回执路径、多页输入完整性与 A2/A3/A4 缺口。"""
import json

from support_review import adjudicate
from mdf_core.lifecycle.delivery_state import digest
from mdf_test_support import mdf, payload
from support_delivery import commit
from support_hub import hub, ids, invoke, sha
from test_hub_review_receipts import (
    clean_slot, error, live, multi_boundary, reject, reseal, results, rewrite_payload,
    submit_raw,
)
from test_incremental_plan import started
from test_review_packets import answer, boundary, make_run, read, save, stage


def incremental_slot(python_exe, tmp_path):
    repo, run = make_run(python_exe, tmp_path)
    for key in ("r1", "r2"):
        row = answer(read(run / f"shard-{key}.json"))
        if key == "r1":
            row["findings"].append(dict(id="r1-r1-f1", priority=1, path="src/file00.py", line=1, trigger="读取",
                                        impact="错误", evidence="src/file00.py:1"))
        save(run / f"reports/{key}.json", row)
    assert not payload(stage(python_exe, repo, run))["result"]["boundary_required"]
    adjudicate(python_exe, repo, run)
    (repo / "src/file01.py").write_text("fixed\n")
    commit(repo)
    follow = run / "next"
    payload(mdf(python_exe, "review-packet", "--repo", str(repo), "--output-dir", str(follow), "--against", "HEAD~1",
                "--single-incremental"))
    packet = read(follow / "shard-r1.json")
    saved = read(follow / "plan.json")
    path = tmp_path / "dispatch.json"
    save(path, dict(delivery_slug="service-health", round="next", instructions="复审", run_dir=str(follow),
                    single_incremental=True, **{k: saved[k] for k in ("left", "head", "snapshot_digest", "plan_sha256")}))
    task = hub(repo, "dispatch", "--kind", "code-review", "--slot", "reviewer-1", "--external", "all",
               "--payload-file", path)["task"]
    hub(repo, "claim", "--worker-id", "rev", "--role", "reviewer")
    return repo, dict(task, worker_id="rev"), packet, answer(packet)


def old_only_boundary(python_exe, tmp_path):
    _, repo, _ = started(python_exe, tmp_path / "old")
    (repo / "src/old.py").write_text("value = 1\n")
    commit(repo)
    run = tmp_path / "initial"
    payload(mdf(python_exe, "review-packet", "--repo", str(repo), "--output-dir", str(run)))
    item = dict(id="r1-boundary-f1", path="src/old.py", priority=2, line=1, trigger="输入", impact="失败",
                evidence="src/old.py:1")
    row = answer(read(run / "shard-r1.json"))
    row["handoff_digest"]["boundary_hints"] = ["src/old.py:1 配置分发影响不明"]
    save(run / "reports/r1.json", row)
    assert payload(stage(python_exe, repo, run))["result"]["boundary_required"]
    reply = boundary(read(run / "boundary-packet.json"))
    reply["findings"] = [item]
    save(run / "reports/boundary.json", reply)
    adjudicate(python_exe, repo, run)
    payload(mdf(python_exe, "review-record", "--repo", str(repo), "--against", read(run / "plan.json")["left"],
                "--head", sha(repo), "--run-dir", str(run)))
    follow = run / "next"
    payload(mdf(python_exe, "review-packet", "--repo", str(repo), "--output-dir", str(follow)))
    save(follow / "reports/r1.json", answer(read(follow / "shard-r1.json")))
    assert payload(stage(python_exe, repo, follow))["result"]["boundary_required"]
    page = read(follow / "boundary-packet.json")
    saved = read(follow / "plan.json")
    path = tmp_path / "old-dispatch.json"
    body = dict(delivery_slug="service-health", round="old-next", instructions="边界", run_dir=str(follow),
                **{k: saved[k] for k in ("left", "head", "snapshot_digest", "plan_sha256")})
    if saved["plan"]["single_incremental"]:
        body["single_incremental"] = True
    save(path, body)
    slot = "reviewer-" + str(len(saved["plan"]["slots"]) + 1)
    task = hub(repo, "dispatch", "--kind", "code-review-boundary", "--slot", slot, "--external", "all",
               "--payload-file", path)["task"]
    hub(repo, "claim", "--worker-id", "old", "--role", "reviewer")
    receipt = boundary(page)
    receipt["previous_findings"] = [dict(id=item["id"], state="not_applicable", evidence="src/old.py:1")]
    return repo, dict(task, worker_id="old"), page, receipt


def fail_input(repo, task, body, mutate, restore, code):
    mutate()
    try:
        err = error(submit_raw(repo, task, json.dumps(body)))
        assert err["error"] == code
        assert live(repo, task)["status"] == "active" and not results(repo, task)
    finally:
        restore()


def sync_index(repo, task, run, packet, pages):
    stamps = [page["packet_sha256"] for page in pages]
    if "pages" in packet:
        packet = reseal(dict(packet, pages=stamps))
    else:
        packet = reseal(dict(packet, pages_sha256=digest(stamps)))
    save(run / "boundary-packet.json", packet)
    rewrite_payload(repo, task, lambda payload: payload.__setitem__("packet", packet))
    return packet


def test_a2_handoff_and_previous_findings(python_exe, tmp_path):
    repo, task, packet, row = clean_slot(tmp_path / "bound")
    good = dict(answer(packet), handoff_digest=dict(exported_changes=["x" * 240] * 30, boundary_hints=["y" * 240] * 30))
    payload(submit_raw(repo, task, json.dumps(good)))
    repo, task, packet, row = incremental_slot(python_exe, tmp_path / "prev")
    assert packet["assigned_previous_findings"]
    bad = json.loads(json.dumps(row))
    bad["previous_findings"][0]["id"] = "r1-r1-f9"
    reject(repo, task, bad, "$.previous_findings[0].id")
    bad = json.loads(json.dumps(row))
    bad["previous_findings"][0]["state"] = "reopened"
    reject(repo, task, bad, "$.findings")
    bad = json.loads(json.dumps(row))
    old = packet["assigned_previous_findings"][0]
    bad["previous_findings"][0]["state"] = "reopened"
    bad["findings"] = [dict(id=old["id"], path=old["path"], line=1, priority=old["priority"] - 1 or 1,
                            trigger="复开", impact="仍在", evidence=old["path"] + ":1")]
    if bad["findings"][0]["priority"] == old["priority"]:
        bad["findings"][0]["priority"] = 0 if old["priority"] else 1
    reject(repo, task, bad, "$.findings[0].priority")
    payload(submit_raw(repo, task, json.dumps(row)))


def test_a3_old_items_ids_and_release_mismatch(python_exe, tmp_path):
    repo, task, packet, row = old_only_boundary(python_exe, tmp_path / "oldonly")
    assert packet["assigned_previous_findings"] and not packet["expected_boundary_ids"]
    payload(submit_raw(repo, task, json.dumps(row)))
    repo, task, packet, row = old_only_boundary(python_exe, tmp_path / "oldneg")
    reject(repo, task, dict(row, executed=False), "$.executed")
    repo, task, packet, row = old_only_boundary(python_exe, tmp_path / "oldchecks")
    reject(repo, task, dict(row, checks=[dict(boundary_id="extra", result="ok", evidence="src/old.py:1")]), "$.checks")

    repo, task, packet, body, run, pages = multi_boundary(python_exe, tmp_path / "cross")
    target = next(i for i, page in enumerate(pages) if page["assigned_previous_findings"])
    other = 0 if target else 1
    bad = json.loads(json.dumps(body))
    stolen = bad["pages"][target]["previous_findings"][0]
    if bad["pages"][other]["previous_findings"]:
        bad["pages"][other]["previous_findings"][0] = stolen
        reject(repo, task, bad, f"$.pages[{other}].previous_findings[0].id")
    else:
        bad["pages"][other]["previous_findings"] = [stolen]
        reject(repo, task, bad, f"$.pages[{other}].previous_findings")
    bad = json.loads(json.dumps(body))
    path = pages[0]["assigned_previous_findings"][0]["path"] if pages[0]["assigned_previous_findings"] else "tool.py"
    rnd = pages[0]["round_number"]
    bad["pages"][0]["findings"] = [dict(id=f"r{rnd}-boundary-f1", path=path, line=1, priority=2, trigger="t",
                                        impact="i", evidence=path + ":1")]
    bad["pages"][1]["findings"] = [dict(id=f"r{rnd}-boundary-f3", path=path, line=1, priority=2, trigger="t",
                                        impact="i", evidence=path + ":1")]
    reject(repo, task, bad, "$.pages[1].findings[0].id")
    good = json.loads(json.dumps(body))
    assigned = pages[target]["assigned_previous_findings"][0]
    good["pages"][target]["previous_findings"][0]["state"] = "reopened"
    good["pages"][target]["findings"] = [
        dict(id=assigned["id"], path=assigned["path"], line=1, priority=assigned["priority"], trigger="复开",
             impact="仍在", evidence=assigned["path"] + ":1"),
        dict(id=f"r{pages[target]['round_number']}-boundary-f1", path=assigned["path"], line=1, priority=2,
             trigger="新", impact="影响", evidence=assigned["path"] + ":1")]
    payload(submit_raw(repo, task, json.dumps(good)))
    for i, page_row in enumerate(good["pages"], 1):
        save(run / f"reports/boundary-{i}.json", page_row)
    save(run / "reports/boundary-1.json", dict(good["pages"][0], independence_degraded=True))
    assert invoke(repo, "release", *ids(task)).returncode
    save(run / "reports/boundary-1.json", good["pages"][0])
    hub(repo, "release", *ids(task))


def test_a4_paths_types_and_sealed_metadata(python_exe, tmp_path):
    repo, task, packet, body, run, pages = multi_boundary(python_exe, tmp_path / "a4")
    originals = {path.name: path.read_bytes() for path in run.glob("boundary-*.json")}

    def restore_disk():
        for name, raw in originals.items():
            (run / name).write_bytes(raw)
        for path in run.glob("boundary-*.json"):
            if path.name not in originals:
                path.unlink()

    disk = read(run / "boundary-packet.json")
    fail_input(repo, task, body, lambda: save(run / "boundary-packet.json", dict(disk, total_pages=float(disk["total_pages"]))),
               restore_disk, "hub_corrupt")

    def ancestor():
        parent = run.parent
        real = parent.with_name(parent.name + "-real")
        parent.rename(real)
        parent.symlink_to(real)

    def restore_ancestor():
        parent = run.parent
        if parent.is_symlink():
            real = parent.with_name(parent.name + "-real")
            parent.unlink()
            real.rename(parent)

    fail_input(repo, task, body, ancestor, restore_ancestor, "hub_path")
    fail_input(repo, task, body,
               lambda: rewrite_payload(repo, task, lambda payload: payload.__setitem__("boundary_dir", str(repo / "src"))),
               lambda: rewrite_payload(repo, task, lambda payload: payload.__setitem__("boundary_dir", str(run))),
               "hub_path")
    visible = repo / ".mdf/tmp/visible-boundary"
    visible.mkdir(parents=True, exist_ok=True)
    gitignore = repo / ".gitignore"
    original_ignore = gitignore.read_text()

    def unignore():
        gitignore.write_text(original_ignore.replace("/.mdf/tmp/\n", "/.mdf/tmp/*\n")
                             + "!/.mdf/tmp/visible-boundary/\n!/.mdf/tmp/visible-boundary/**\n")
        rewrite_payload(repo, task, lambda payload: payload.__setitem__("boundary_dir", str(visible.resolve())))

    def restore_ignore():
        gitignore.write_text(original_ignore)
        rewrite_payload(repo, task, lambda payload: payload.__setitem__("boundary_dir", str(run)))

    fail_input(repo, task, body, unignore, restore_ignore, "hub_path")
    page = run / "boundary-1.json"
    page_mode = page.stat().st_mode
    fail_input(repo, task, body, lambda: page.chmod(0), lambda: page.chmod(page_mode), "hub_corrupt")
    fail_input(repo, task, body,
               lambda: rewrite_payload(repo, task, lambda payload: payload.__setitem__("boundary_dir", None)),
               lambda: rewrite_payload(repo, task, lambda payload: payload.__setitem__("boundary_dir", str(run))),
               "hub_corrupt")
    fail_input(repo, task, body,
               lambda: rewrite_payload(repo, task, lambda payload: payload.__setitem__("boundary_dir", 123)),
               lambda: rewrite_payload(repo, task, lambda payload: payload.__setitem__("boundary_dir", str(run))),
               "hub_corrupt")

    def sealed_mismatch(field, value, digest_mode=False):
        current = dict(packet)
        if digest_mode:
            stamps = current.pop("pages")
            current["pages_sha256"] = digest(stamps)
            current = reseal(current)
            save(run / "boundary-packet.json", current)
            rewrite_payload(repo, task, lambda payload: payload.__setitem__("packet", current))
        page_row = read(run / "boundary-1.json")
        page_row[field] = value
        save(run / "boundary-1.json", reseal(page_row))
        updated = [read(run / f"boundary-{i}.json") for i in range(1, current["total_pages"] + 1)]
        sync_index(repo, task, run, current, updated)

    def restore_all():
        restore_disk()

        def reset(payload):
            payload["packet"] = packet
            payload["boundary_dir"] = str(run)

        rewrite_payload(repo, task, reset)

    for field, value in (("page_index", 9), ("total_pages", 9), ("rules_sha256", "0" * 64), ("plan_sha256", "1" * 64)):
        fail_input(repo, task, body, lambda f=field, v=value: sealed_mismatch(f, v), restore_all, "hub_corrupt")
        fail_input(repo, task, body, lambda f=field, v=value: sealed_mismatch(f, v, True), restore_all, "hub_corrupt")

    def drift_task_rules():
        current = dict(packet)
        current["rules_sha256"] = "0" * 64
        current = reseal(current)
        save(run / "boundary-packet.json", current)
        for i in range(1, current["total_pages"] + 1):
            page_row = read(run / f"boundary-{i}.json")
            page_row["rules_sha256"] = "0" * 64
            save(run / f"boundary-{i}.json", reseal(page_row))
        updated = [read(run / f"boundary-{i}.json") for i in range(1, current["total_pages"] + 1)]
        sync_index(repo, task, run, current, updated)

    fail_input(repo, task, body, drift_task_rules, restore_all, "hub_corrupt")

    def drop_page_field():
        page_row = read(run / "boundary-1.json")
        page_row.pop("expected_boundary_ids")
        save(run / "boundary-1.json", reseal(page_row))
        updated = [read(run / f"boundary-{i}.json") for i in range(1, packet["total_pages"] + 1)]
        sync_index(repo, task, run, packet, updated)

    fail_input(repo, task, body, drop_page_field, restore_all, "hub_corrupt")
    payload(submit_raw(repo, task, json.dumps(body)))
