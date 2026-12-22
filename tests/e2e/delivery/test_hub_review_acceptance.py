"""审查验收分界、共用入口路径与完整报告诊断。"""
import json

from support_review import adjudicate
from mdf_test_support import mdf, payload
from support_delivery import commit
from support_hub import hub, sha
from support_review import passing
from test_hub_review_receipts import error, multi_boundary, paged_boundary, submit_raw
from test_incremental_plan import started
from test_review_integration import incoming, integrate, prepare, respond
from test_review_packets import answer, boundary, make_run, read, save, stage


def cli_error(result):
    assert result.returncode and result.stdout == ""
    return json.loads(result.stderr.strip().splitlines()[-1])


def test_acceptance_boundary_untouched_and_merge(python_exe, tmp_path, monkeypatch):
    repo, run = make_run(python_exe, tmp_path / "clean")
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
    assigned = packet["assigned_previous_findings"]
    assert assigned and assigned[0]["untouched_path"]
    saved = read(follow / "plan.json")
    path = tmp_path / "clean-dispatch.json"
    save(path, dict(delivery_slug="service-health", round="clean-next", instructions="复审", run_dir=str(follow),
                    single_incremental=True, **{k: saved[k] for k in ("left", "head", "snapshot_digest", "plan_sha256")}))
    task = hub(repo, "dispatch", "--kind", "code-review", "--slot", "reviewer-1", "--external", "all",
               "--payload-file", path)["task"]
    hub(repo, "claim", "--worker-id", "clean", "--role", "reviewer")
    row = answer(packet)
    row["previous_findings"][0]["evidence"] = "src/file00.py:1"
    payload(submit_raw(repo, dict(task, worker_id="clean"), json.dumps(row)))
    save(follow / "reports/r1.json", row)
    assert "untouched_path" in stage(python_exe, repo, follow).stderr

    dirty_repo, dirty_run = make_run(python_exe, tmp_path / "dirty")
    for key in ("r1", "r2"):
        row = answer(read(dirty_run / f"shard-{key}.json"))
        if key == "r1":
            row["findings"].append(dict(id="r1-r1-f1", priority=1, path="src/file00.py", line=1, trigger="读取",
                                        impact="错误", evidence="src/file00.py:1"))
        save(dirty_run / f"reports/{key}.json", row)
    assert not payload(stage(python_exe, dirty_repo, dirty_run))["result"]["boundary_required"]
    adjudicate(python_exe, dirty_repo, dirty_run, downgrade=True)
    (dirty_repo / "changes/unreleased/service-health/code-review.md").write_text("# 终稿\n")
    commit(dirty_repo)
    payload(mdf(python_exe, "review-record", "--repo", str(dirty_repo), "--against",
                read(dirty_run / "plan.json")["left"], "--head", sha(dirty_repo), "--run-dir", str(dirty_run)))
    (dirty_repo / "src/file01.py").write_text("dirty-fix\n")
    dirty_follow = dirty_run / "next"
    payload(mdf(python_exe, "review-packet", "--repo", str(dirty_repo), "--output-dir", str(dirty_follow)))
    dirty_packet = read(dirty_follow / "shard-r1.json")
    assert "layers" in dirty_packet and dirty_packet["assigned_previous_findings"]
    saved = read(dirty_follow / "plan.json")
    path = tmp_path / "dirty-dispatch.json"
    save(path, dict(delivery_slug="service-health", round="dirty-next", instructions="复审", run_dir=str(dirty_follow),
                    **{k: saved[k] for k in ("left", "head", "snapshot_digest", "plan_sha256")}))
    dirty_task = hub(dirty_repo, "dispatch", "--kind", "code-review", "--slot", "reviewer-1", "--external", "all",
                     "--payload-file", path)["task"]
    hub(dirty_repo, "claim", "--worker-id", "dirty", "--role", "reviewer")
    dirty_row = answer(dirty_packet)
    dirty_row["previous_findings"][0]["evidence"] = "src/file00.py:1"
    err = error(submit_raw(dirty_repo, dict(dirty_task, worker_id="dirty"), json.dumps(dirty_row)))
    assert err["error"] == "invalid_review_report" and err["details"]["path"] == "$.previous_findings[0].evidence"

    _, merge_repo, _ = started(python_exe, tmp_path / "merge")
    tip = sha(merge_repo)
    paths = tmp_path / "merge-review.json"
    save(paths, dict(paths=[], action="focused", interaction=dict(unknown_merges=[tip]), merges=[dict(commit=tip)]))
    merge_run = tmp_path / "merge-run"
    payload(mdf(python_exe, "review-packet", "--repo", str(merge_repo), "--paths-file", str(paths),
                "--output-dir", str(merge_run)))
    save(merge_run / "reports/r1.json", answer(read(merge_run / "shard-r1.json")))
    assert payload(stage(python_exe, merge_repo, merge_run))["result"]["boundary_required"]
    saved = read(merge_run / "plan.json")
    dispatch = tmp_path / "merge-dispatch.json"
    body = dict(delivery_slug="service-health", round="merge", instructions="边界", run_dir=str(merge_run),
                **{k: saved[k] for k in ("left", "head", "snapshot_digest", "plan_sha256")})
    if saved["plan"]["single_incremental"]:
        body["single_incremental"] = True
    save(dispatch, body)
    slot = "reviewer-" + str(len(saved["plan"]["slots"]) + 1)
    task = hub(merge_repo, "dispatch", "--kind", "code-review-boundary", "--slot", slot, "--external", "all",
               "--payload-file", dispatch)["task"]
    hub(merge_repo, "claim", "--worker-id", "merge", "--role", "reviewer")
    packet = read(merge_run / "boundary-packet.json")
    row = respond(packet)
    short = dict(row, checks=[dict(row["checks"][0], evidence=tip[:7])])
    err = error(submit_raw(merge_repo, dict(task, worker_id="merge"), json.dumps(short)))
    assert err["error"] == "invalid_review_report" and err["details"]["path"] == "$.checks[0].evidence"
    payload(submit_raw(merge_repo, dict(task, worker_id="merge"), json.dumps(row)))


def test_boundary_untouched_path_and_block_evidence(python_exe, tmp_path):
    from test_incremental_plan import started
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
    assert page["assigned_previous_findings"][0]["untouched_path"]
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
    receipt["previous_findings"] = [dict(id=item["id"], state="resolved", evidence="src/old.py:1")]
    payload(submit_raw(repo, dict(task, worker_id="old"), json.dumps(receipt)))
    save(follow / "reports/boundary.json", receipt)
    assert "untouched_path" in mdf(python_exe, "review-record", "--repo", str(repo), "--against",
                                   read(follow / "plan.json")["left"], "--head", sha(repo),
                                   "--run-dir", str(follow)).stderr

    repo, task, packet, body, run, pages = multi_boundary(python_exe, tmp_path / "multi-old")
    target = next(i for i, page in enumerate(pages) if page["assigned_previous_findings"])
    assigned = pages[target]["assigned_previous_findings"][0]
    body["pages"][target]["previous_findings"] = [
        dict(id=assigned["id"], state="resolved", evidence=(assigned.get("path") or "tool.py") + ":1")]
    payload(submit_raw(repo, task, json.dumps(body)))
    for i, page_row in enumerate(body["pages"], 1):
        save(run / f"reports/boundary-{i}.json", page_row)
    owner = mdf(python_exe, "review-record", "--repo", str(repo), "--against", read(run / "plan.json")["left"],
                "--head", sha(repo), "--run-dir", str(run))
    assert assigned.get("untouched_path") and owner.returncode
    repo, task, packet, body, run, pages = multi_boundary(python_exe, tmp_path / "block")
    blocked = next(page for page in pages if any("block" in edge.get("interaction", {})
                                                 for edge in page.get("boundaries", [])))
    edge = next(edge for edge in blocked["boundaries"] if "block" in edge.get("interaction", {}))
    row = next(item for item in body["pages"] if item["page_index"] == blocked["page_index"])
    check = next(item for item in row["checks"] if item["boundary_id"] == edge["boundary_id"])
    check["evidence"] = "src/unrelated.py:1"
    payload(submit_raw(repo, task, json.dumps(body)))
    for i, page_row in enumerate(body["pages"], 1):
        save(run / f"reports/boundary-{i}.json", page_row)
    assert mdf(python_exe, "review-record", "--repo", str(repo), "--against", read(run / "plan.json")["left"],
               "--head", sha(repo), "--run-dir", str(run)).returncode


def test_shared_cli_paths_and_report_roots(python_exe, tmp_path):
    repo, run = make_run(python_exe, tmp_path / "stage")
    packet = read(run / "shard-r1.json")
    bad = answer(packet)
    bad["findings"] = [dict(id="r1-r1-f1", path=packet["paths"][0], line=1, trigger="t", impact="i",
                            evidence=packet["paths"][0] + ":1")]
    save(run / "reports/r1.json", bad)
    save(run / "reports/r2.json", answer(read(run / "shard-r2.json")))
    err = cli_error(stage(python_exe, repo, run))
    assert err["error"] == "invalid_review_report" and err["details"]["path"] == "$.findings[0].priority"
    save(run / "reports/r1.json", answer(packet, True))
    assert payload(stage(python_exe, repo, run))["result"]["boundary_required"]
    boundary_packet = read(run / "boundary-packet.json")
    missing = boundary(boundary_packet)
    missing.pop("packet_sha256")
    save(run / "reports/boundary.json", missing)
    err = cli_error(mdf(python_exe, "review-record", "--repo", str(repo), "--against", read(run / "plan.json")["left"],
                        "--head", sha(repo), "--run-dir", str(run)))
    assert err["error"] == "invalid_review_report" and err["details"]["path"] == "$.packet_sha256"

    repo, task, packet, body, run, pages = paged_boundary(python_exe, tmp_path / "record")
    save(run / "reports/boundary-1.json", dict(body["pages"][0], page_index=2))
    save(run / "reports/boundary-2.json", body["pages"][1])
    err = cli_error(mdf(python_exe, "review-record", "--repo", str(repo), "--against", read(run / "plan.json")["left"],
                        "--head", sha(repo), "--run-dir", str(run)))
    assert err["error"] == "invalid_review_report" and err["details"]["path"] == "$.pages[0].page_index"

    ctx = tmp_path / "context.json"
    report_file = tmp_path / "report.json"
    payload(mdf(python_exe, "review-context", "--repo", str(repo), "--against", "HEAD~1", "--output-file", str(ctx)))
    context = json.loads(ctx.read_text())
    value = passing(context)
    report_file.write_text(json.dumps(value))
    assert payload(mdf(python_exe, "review-report-check", "--context-file", str(ctx),
                       "--report-file", str(report_file)))["result"]["valid"]
    for raw in ("[]", "null"):
        report_file.write_text(raw)
        err = cli_error(mdf(python_exe, "review-report-check", "--context-file", str(ctx),
                            "--report-file", str(report_file)))
        assert err["error"] == "invalid_review_report" and err["details"]["path"] == "$"
    value["shard_reports"][0]["findings"] = [dict(id="r1-r1-f1", path=context["paths"][0], line=1, trigger="t",
                                                  impact="i", evidence=context["paths"][0] + ":1")]
    report_file.write_text(json.dumps(value))
    err = cli_error(mdf(python_exe, "review-report-check", "--context-file", str(ctx), "--report-file", str(report_file)))
    assert err["error"] == "invalid_review_report"
    assert err["details"]["path"] == "$.shard_reports[0].findings[0].priority"


def test_fact_and_superseded_nested_paths(python_exe, tmp_path):
    from mdf_core.reviewing.fact_context import fact_context
    from mdf_core.reviewing.fact_report import validate_fact_report
    from mdf_core.foundation.errors import MDFError
    from support_delivery import local_repo
    repo = local_repo(tmp_path / "fact")
    base = sha(repo)
    ctx = fact_context(repo, base)
    report = {k: ctx[k] for k in ("schema_version", "mode", "operation", "against", "worktree_sha256", "rules_sha256",
                                  "context_sha256", "paths", "implementation_paths", "document_paths",
                                  "related_documents")}
    report.update(findings=[], incomplete=[], warnings=[
        {"index": i, "disposition": "accepted", "evidence": "内部常量，无可观察契约"}
        for i, _ in enumerate(ctx["audit"]["warnings"])],
        decision="changes_requested" if ctx["audit"]["findings"] else "pass")
    assert validate_fact_report(ctx, report)["decision"] in {"pass", "changes_requested"}
    pending = dict(report, incomplete=["事实页尚未复核"], decision="needs-review", document_paths=[])
    assert validate_fact_report(ctx, pending)["decision"] == "needs-review"
    broken = dict(report, findings=[dict(path="src/service.py", line=1, trigger="t", impact="i",
                                         evidence="src/service.py:1")])
    try:
        validate_fact_report(ctx, broken)
        raise AssertionError("缺字段应失败")
    except MDFError as err:
        assert err.code == "invalid_review_report" and err.details["path"].startswith("$.findings[0].")

    other, repo, full = prepare(python_exe, tmp_path / "super", 1)
    incoming(other, 26, 1)
    _, opts = integrate(python_exe, repo, tmp_path / "super")
    old = full / "next"
    payload(mdf(python_exe, "review-packet", "--repo", str(repo), "--output-dir", str(old), *opts))
    packet = read(old / "shard-r1.json")
    row = answer(packet)
    row["findings"] = [dict(id="r2-r1-f1", path=packet["paths"][0], line=1, trigger="输入", impact="失败",
                            evidence=packet["paths"][0] + ":1")]
    save(old / "reports/r1.json", row)
    incoming(other, 1, 0, suffix="again")
    _, opts = integrate(python_exe, repo, tmp_path / "super")
    err = cli_error(mdf(python_exe, "review-packet", "--repo", str(repo), "--output-dir", str(old / "next"), *opts))
    assert err["error"] == "invalid_review_report" and "priority" in err["details"]["path"]
