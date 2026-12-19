"""同机 Hub 测试共用的 CLI、任务与交付 worktree 辅助函数。"""
import io
import json
import sys
from pathlib import Path

from conftest import skill_dir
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
        from mdf_core.hub.envelope import snapshot
        root = repo.parent / ("run-" + snapshot(repo)[:12] + ("-single" if changes.get("single_incremental") else ""))
        opts = [] if (repo / "changes/unreleased/service-health/delivery.json").exists() else ["--against", sha(repo)]
        if opts:
            changes["single_incremental"] = True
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


def report(repo, task, monkeypatch, status="done", body="{}", output=None):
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


def writer(owner, task, monkeypatch, *, split=False):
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
    assert report(work, task, monkeypatch, output=sha(owner)).returncode
    payload(report(work, task, monkeypatch, output=sha(work)))
    assert hub(owner, "wait", "--task", task["task_id"])["tasks"][0]["status"] == "done_pending_accept"
    assert "hub_busy" in invoke(owner, "dispatch", "--kind", label, "--slot", task["slot"],
                                "--payload-file", inputs(owner, round="again"), "--no-external").stderr
    hub(owner, "release", *ids(task))
    return work
