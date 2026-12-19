"""手动运行：python3 -m pytest tests/e2e/delivery/live_hub_owner.py，需要已登录的 Codex CLI。"""
import json
import os
import re
import signal
import subprocess
import sys
import time
from contextlib import contextmanager
from pathlib import Path

from conftest import skill_dir
from support_delivery import git, local_repo, payload
from support_hub import replicated, CLI, hub, inputs, report


@contextmanager
def owner(repo, instruction, *, native=False):
    refs = skill_dir("mdf") / "references"
    deliver = (refs / "deliver.md").read_text().split("## 决策树")[0]
    review = (refs / "code-review.md").read_text().split("### 派发")[1].split("### resolve-base")[0]
    rules = (refs / "hub.md").read_text()
    source = repo / "src/service.py"
    source.write_text(source.read_text().replace("    return True", '    """返回服务健康状态。"""\n    return True'))
    task_input = inputs(repo, instructions="只读审查 src/service.py 的 docstring 改动并交卷。")
    # 记录 owner 及其 adapter 的实际 Hub argv；用户 Worker 仍走原 CLI。
    cli = repo.parent / "owner_mdf.py"
    cli.write_text("import json, os, sys\n"
                   f"with open({str(repo.parent / 'hub-calls.jsonl')!r}, 'a') as log:\n"
                   "    print(json.dumps(sys.argv[1:]), file=log)\n"
                   f"os.execv(sys.executable, [sys.executable, '-B', {CLI!r}, *sys.argv[1:]])\n")
    prompt = (f"你是本次交付的 owner。执行以下真实的 reviewer 派发步骤，到收到报告为止。\n"
              f"当前仓库 {repo}，CLI 为 {sys.executable} -B {cli}，payload 已准备在 {task_input}。\n"
              f"{instruction}\n以下是当前 Skill 对此步骤的指令：\n{deliver}\n{review}\n{rules}")
    trace = repo.parent / "owner.jsonl"
    with trace.open("w") as out, trace.with_suffix(".stderr").open("w") as err:
        proc = subprocess.Popen(["codex", "exec", "--ignore-user-config", "--json", "-s", "workspace-write",
                                 "-C", str(repo), prompt], stdin=subprocess.DEVNULL, stdout=out, stderr=err, start_new_session=True)
        try:
            yield proc
            assert proc.wait(timeout=240) == 0, trace
        finally:
            if proc.poll() is None:
                os.killpg(proc.pid, signal.SIGKILL)
                proc.wait()


def calls(repo):
    events = [json.loads(line) for line in (repo.parent / "owner.jsonl").read_text().splitlines()]
    assert any(e["type"] == "turn.completed" for e in events)
    items = [e["item"] for e in events if e["type"] == "item.completed"]
    # Codex exec 的 JSONL 有 shell 调用。原生 spawn 的回执在相同 thread 的 rollout。
    thread = next(e["thread_id"] for e in events if e["type"] == "thread.started")
    sessions = Path(os.environ.get("CODEX_HOME", Path.home() / ".codex")) / "sessions"
    log, = sessions.glob(f"*/*/*/*-{thread}.jsonl")
    records = [json.loads(line)["payload"] for line in log.read_text().splitlines()]
    spawns = {r["call_id"] for r in records if r.get("type") == "function_call" and r.get("name") == "spawn_agent"}
    receipts = [r["output"] for r in records if r.get("type") == "function_call_output" and r["call_id"] in spawns]
    assert len(receipts) == len(spawns)
    return items, receipts


def test_external_owner_waits_for_user_workers(tmp_path, monkeypatch):
    repo = replicated(tmp_path)
    cmd = [sys.executable, CLI, "hub", "claim", "--repo", str(repo), "--role", "reviewer-2", "--worker-id", "w2", "--wait", "--timeout", "240"]
    worker = subprocess.Popen(cmd, stdout=subprocess.PIPE)
    try:
        deadline = time.monotonic() + 240
        while not hub(repo, "workers"):
            assert worker.poll() is None and time.monotonic() < deadline
            time.sleep(.1)
        with owner(repo, "本轮两个槽 reviewer-1 和 reviewer-2，用户指定 --external reviewer --yolo。等待预算 180 秒。") as proc:
            grant = json.loads(worker.communicate(timeout=180)[0])["result"]["shared"]
            assert (grant["slot"], grant["attempt"]) == ("reviewer-2", 1)
            second = dict(grant, worker_id="w2")
            from support_hub import done_receipt
            payload(report(repo, second, monkeypatch, body=json.dumps(done_receipt(repo, second))))
            while True:
                active = hub(repo, "status")["active"].values()
                first = next((t for t in active if t["slot"] == "reviewer-1"), None)
                if first and first["deadline"] is not None:
                    break
                assert proc.poll() is None and time.monotonic() < deadline
                time.sleep(.2)
            assert first["status"] == "queued" and first["attempt"] == 1 and first["worker_id"] is None
            late = hub(repo, "claim", "--role", "reviewer-1", "--worker-id", "w1")["shared"]
            assert (late["task_id"], late["attempt"], late["input_digest"]) == (first["task_id"], 1, first["input_digest"])
            payload(report(repo, dict(first, worker_id="w1"), monkeypatch,
                           body=json.dumps(done_receipt(repo, dict(first, worker_id="w1")))))
    finally:
        if worker.poll() is None:
            worker.kill()
        worker.communicate()
    items, spawns = calls(repo)
    assert not spawns
    argv = [json.loads(line) for line in (tmp_path / "hub-calls.jsonl").read_text().splitlines()]
    actions = [args[1] for args in argv if args[:1] == ["hub"] and "--help" not in args and "-h" not in args]
    assert "dispatch" in actions and "wait" in actions, argv
    assert set(actions) <= {"status", "workers", "dispatch", "wait", "release"}, argv
    commands = [item["command"] for item in items if item["type"] == "command_execution"]
    assert not any(re.search(r"\bhub\s+(serve|claim|takeover|fallback)\b|\bagent\s+--print\b|\bcodex\s+exec\b", cmd)
                   for cmd in commands), commands


def test_native_owner_launches_reviewer(tmp_path):
    repo = local_repo(tmp_path)
    with owner(repo, "本轮仅派 reviewer-1。请使用宿主原生 subagent 工具执行 reviewer 审查并通过 Hub 交卷。", native=True):
        pass
    _, starts = calls(repo)
    assert len(starts) == 1 and ({"task_name", "agent_id"} & json.loads(starts[0]).keys()), starts
    status = json.loads((repo / ".mdf/tmp/hub/state.json").read_text())["state"]
    tasks = [*status["active"].values(), *status["history"].values()]
    assert len(tasks) == 1
    assert (tasks[0]["worker_id"], tasks[0]["attempt"], tasks[0]["status"]) == ("native", 1, "done")
