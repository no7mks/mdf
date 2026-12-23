"""同机 Hub 测试共用的 CLI、任务与交付 worktree 辅助函数。"""
import io
import json
import sys
from pathlib import Path

from conftest import skill_dir
from support_github_flow import error_of
from support_delivery import commit, git, local_repo, mdf, payload, record

CLI = str(skill_dir("mdf") / "scripts/mdf.py")


def invoke(repo, action, *args):
    return mdf(sys.executable, "hub", action, "--repo", str(repo), *map(str, args))


def hub(repo, action, *args):
    return payload(invoke(repo, action, *args))["result"]


def sha(repo):
    return git(repo, "rev-parse", "HEAD").stdout.strip()


def replicated(tmp_path):
    from mdf_core.lifecycle.roster import freeze_roster
    repo = local_repo(tmp_path)
    git(repo, "checkout", "-b", "feature/service-health")
    root = repo / "changes/unreleased/service-health"
    root.mkdir(parents=True, exist_ok=True)
    ledger = dict(branch="feature/service-health", slug="service-health", roster=freeze_roster("feature"), start_commit=sha(repo))
    (root / "delivery.json").write_text(json.dumps(ledger))
    (repo / "src/review.py").write_text("changed = True\n")
    commit(repo)
    return repo


def inputs(repo, *, kind="code-review", **changes):
    data = dict(instance="run1", round="first", instructions="检查本槽实现", delivery_slug="service-health")
    if kind.startswith("code-review"):
        root = repo.parent / "run"
        opts = [] if (repo / "changes/unreleased/service-health/delivery.json").exists() else ["--against", sha(repo)]
        if changes.get("single_incremental"):
            opts.append("--single-incremental")
        from contextlib import redirect_stdout
        from mdf_core.cli import build_parser
        args = build_parser().parse_args(["review-packet", "--repo", str(repo), "--output-dir", str(root), "--force", *opts])
        with redirect_stdout(io.StringIO()):
            args.func(args)
        record = json.loads((root / "plan.json").read_text())
        data.update(run_dir=str(root), **{k: record[k] for k in ("left", "head", "plan_sha256", "snapshot_digest")})
    data.update(changes)
    path = repo.parent / "input.json"
    path.write_text(json.dumps(data))
    return path


def route(repo, *options, kind="code-review", slot="reviewer-1", **changes):
    path = inputs(repo, kind=kind, **changes)
    return hub(repo, "dispatch", "--kind", kind, "--slot", slot, "--payload-file", path, *options)["task"]


def ids(task):
    return ["--task", task["task_id"], "--attempt", str(task["attempt"])]


def auth(task):
    return [*ids(task), "--worker-id", task["worker_id"]]


def envelope_of(repo, task):
    from mdf_core.hub.store import hub_root, read
    root = hub_root(Path(repo).resolve())
    directory = root / "tasks" / task["task_id"]
    if task.get("envelope_hash") and task.get("attempt"):
        return read(directory / f"input-{task['attempt']}-{task['envelope_hash']}.json")
    return read(directory / "task.json")


def done_receipt(repo, task):
    from support_review import shard
    payload = envelope_of(repo, task)["shared"]["payload"]
    packet = payload["packet"]
    if task["kind"] == "code-review":
        row = shard(packet["slot"], packet["rules_sha256"], assigned=packet["assigned_previous_findings"])
        row["packet_sha256"] = packet["packet_sha256"]
        return row
    if "boundary_dir" in payload:
        pages = []
        root = Path(payload["boundary_dir"])
        for i in range(1, packet["total_pages"] + 1):
            page = json.loads((root / f"boundary-{i}.json").read_text())
            pages.append(boundary_receipt(page, page_index=i))
        return {"pages": pages}
    return boundary_receipt(packet)


def boundary_receipt(packet, page_index=None):
    checks = [dict(boundary_id=key, result="ok", evidence="src/file00.py:1") for key in packet["expected_boundary_ids"]]
    previous = [dict(id=item["id"], state="not_applicable", evidence=(item.get("path") or "tool.py") + ":1")
                for item in packet["assigned_previous_findings"]]
    executed = bool(packet["expected_boundary_ids"] or packet["assigned_previous_findings"])
    row = dict(packet_sha256=packet["packet_sha256"], id="boundary", rules_sha256=packet["rules_sha256"], checks=checks,
               executed=executed, independence_degraded=False, findings=[], previous_findings=previous, incomplete=[])
    if page_index is not None:
        row["page_index"] = page_index
    if not executed:
        row.update(executed=False, checks=[], previous_findings=[], findings=[])
    return row


def report(repo, task, monkeypatch, status="done", body="{}", output=None):
    if status == "done" and body == "{}" and task.get("kind") in ("code-review", "code-review-boundary"):
        body = json.dumps(done_receipt(repo, task), ensure_ascii=False)
    monkeypatch.setattr(sys, "stdin", io.StringIO(body))
    extra = ["--output-sha", output] if output else []
    return invoke(repo, "submit", *auth(task), "--status", status, "--result-file", "-", *extra)


def take(repo, task, wid):
    grant = hub(repo, "claim", "--role", task["role"], "--worker-id", wid)
    assert grant["shared"]["task_id"] == task["task_id"]
    return dict(task, worker_id=wid)


def delivery(tmp_path, *, devs=1, pr=False, flags=()):
    repo = local_repo(tmp_path)
    obj = tmp_path / "obj.md"
    obj.write_text("# 目标\n\n- needs_design: yes\n\n## 步骤\n\n- [x] design\n- [ ] write-tests\n\n- [ ] implement\n- [ ] converge\n")
    started = payload(mdf(sys.executable, "start", "--repo", str(repo), "--kind", "feature",
                          "--proposal", "prp-0001", "--objectives-file", str(obj), "--dev", str(devs), *flags))
    owner = Path(started["worktree"])
    root = owner / "changes/unreleased/service-health"
    if pr:
        manifest = owner / ".mdf/manifest.yaml"
        manifest.write_text(manifest.read_text() + "closeout:\n  mode: pr\n  provider: github\n")
    (root / "design.md").write_text("# 设计\n\n[objectives.md](./objectives.md)\n")
    policy = tmp_path / "policy.json"
    policy.write_text(json.dumps({"protected_paths": ["tests/"], "suites": ["billing"]}))
    payload(record(sys.executable, owner, "design", "--policy-file", str(policy)))
    commit(owner)
    return owner, root


def assert_occupied(response):
    error = error_of(response)
    assert error["error"] == "hub_busy" and "worktree 已占用" in error["message"]


def writer(owner, task, monkeypatch, *, split=False):
    from mdf_core.hub.store import hub_root, task_dir
    work = Path(task["local"]["target"])
    merge = hub(work, "prepare", *auth(task))
    git(work, "merge", "--no-ff", "-m", "chore: 合入设计", merge["merge"])
    hub(work, "prepared", *auth(task))
    obj = work / "changes/unreleased/service-health/objectives.md"
    label = task["kind"]
    obj.write_text(obj.read_text().replace("[ ] " + label, "[x] " + label))
    if task["role"] == "dev":
        if split:
            commit(work)
        (work / "src/feature.py").write_text("value = 42\n")
    else:
        (work / "tests").mkdir(exist_ok=True)
        (work / "tests/test_example.py").write_text("def test_value(): assert True\n")
    commit(work)
    wrong, actual = sha(owner), sha(work)
    assert wrong != actual
    key, root = task["task_id"], hub_root(owner)
    results = task_dir(root, key) / "results"
    before = hub(owner, "status")
    active = before["active"][key]
    assert active["prepared"] and active["status"] == "active" and auth(active) == auth(task)
    assert not {"result_ref", "output_sha", "result_status", "result_sha256"} & active.keys()
    error = error_of(report(work, task, monkeypatch, output=wrong))
    assert error["error"] == "hub_conflict" and "须交接实际 HEAD" in error["message"]
    assert not list(results.glob("*")) and hub(owner, "status") == before

    submitted = payload(report(work, task, monkeypatch, output=actual))["result"]
    assert auth(submitted) == auth(task) and submitted["output_sha"] == actual
    assert submitted["status"] == "done_pending_accept" and submitted["result_status"] == "done"
    result, = results.iterdir()
    assert result == root / submitted["result_ref"] and result.read_bytes() == b"{}"
    waited = hub(owner, "wait", "--task", key)
    assert waited["tasks"] == [submitted] and waited["results"][key] == {}
    assert_occupied(invoke(owner, "dispatch", "--kind", label, "--slot", task["slot"],
                           "--payload-file", inputs(owner, kind=label, round="again"), "--no-external"))
    assert hub(owner, "release", *ids(task))["outcome"] == "accepted"
    released = hub(owner, "status")
    assert key not in released["active"]
    pin = released["pins"][str(work)]
    assert pin["sha"] == actual and pin["task_id"] == key
    return work
