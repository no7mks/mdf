"""#104 v3 Record 单次有序归约、两轮独立取证、末层延迟汇总与反例测试。"""
import json
import os
from pathlib import Path

import pytest

from mdf_core.foundation.errors import MDFError
from mdf_core.reviewing import local_context, planning, record_publish, replay
from mdf_core.reviewing.history import instance_pointer, pointer_file, receipt_digest
from mdf_core.reviewing.prepare import delivery_of
from mdf_core.workspace import clear_commits
from mdf_test_support import git, mdf, payload
from support_delivery import commit
from support_github_flow import error_of
from support_review import adjudicate, new_id
from test_review_packets import answer, boundary, make_run, read, record, repair_chain, save, stage
from test_review_recheck import packet, sha


def _make_multipage_layer(python_exe, repo, layer, *, with_finding=False):
    """在 2 槽 sharded 层构造两页边界输入并落盘逐页回执，不写聚合 boundary.json。"""
    for file in sorted(layer.glob("shard-*.json")):
        pkt = read(file)
        row = answer(pkt)
        if row["slot_id"] == "r1":
            if with_finding:
                row["findings"].append(dict(
                    id=new_id(pkt), priority=2, line=1, path="src/file00.py",
                    trigger="输入", impact="越界", evidence="src/file00.py:1",
                ))
            for name in row["handoff_digest"]:
                row["handoff_digest"][name] = ["证" + "\x01" * 210] * 30
        save(layer / f"reports/{row['slot_id']}.json", row)
    staged = payload(stage(python_exe, repo, layer))["result"]
    assert staged["boundary_required"] is True and staged["pages"] == 2
    for i in (1, 2):
        page_pkt = read(layer / f"boundary-{i}.json")
        save(layer / f"reports/boundary-{i}.json", dict(boundary(page_pkt), page_index=i))
    summary = layer / "reports/boundary.json"
    assert not summary.exists()
    return summary


def test_record_v3_two_pass_ordered_reduction_and_verify_run_contract(python_exe, tmp_path, monkeypatch):
    """多层 repair 链走共享两轮有序归约：Pass A 经真实单层 verify_run，Pass B 独立取证，plan_review 每层仅一次。"""
    repo, run, leaf = repair_chain(python_exe, tmp_path, 2)
    left = read(run / "plan.json")["left"]
    head = sha(repo)
    expected_layers = [run.resolve(), (run / "repair").resolve(), leaf.resolve()]

    visits = []
    orig_verify = local_context.verify_run

    def spy_verify(target_repo, root, **kwargs):
        visits.append(Path(root).resolve())
        return orig_verify(target_repo, root, **kwargs)

    plans = []
    orig_plan = planning.plan_review

    def spy_plan(*args, **kwargs):
        plans.append(args[0])
        return orig_plan(*args, **kwargs)

    hook_roots = []
    with monkeypatch.context() as patch:
        patch.setattr(local_context, "verify_run", spy_verify)
        patch.setattr(planning, "plan_review", spy_plan)
        outcome = local_context.verify_record_chain(
            repo, left, head, None, run, expected_clear=None, check_clear=True,
            layer_hook=lambda layer: hook_roots.append(layer.root.resolve()),
        )

    assert visits == expected_layers
    assert hook_roots == expected_layers
    assert len(plans) == 3
    assert [layer.root.resolve() for layer in outcome.pass_a.layers] == expected_layers
    assert [layer.root.resolve() for layer in outcome.pass_b.layers] == expected_layers
    assert outcome.leaf_dir.resolve() == leaf.resolve()
    assert outcome.pointer is None and outcome.pass_b.expected_parent is None
    assert outcome.pending_summary is None
    assert clear_commits.load(repo, "code_review") is None

    assert payload(record(python_exe, repo, run))["result"] == {"recorded": True}
    ptr = instance_pointer(repo, delivery_of(repo))
    assert ptr["root"] == str(run.resolve()) and ptr["last"] == str(leaf.resolve())


def test_record_v3_leaf_pending_summary_deferred_write_and_receipt_digest(python_exe, tmp_path, monkeypatch):
    """末层多页汇总在只读两轮取证阶段绝不落盘，仅在 publish_record 锁内写入、前后验原件并重算 receipt_digest。"""
    repo, layer = make_run(python_exe, tmp_path)
    summary = _make_multipage_layer(python_exe, repo, layer, with_finding=False)

    left = read(layer / "plan.json")["left"]
    head = sha(repo)
    outcome = local_context.verify_record_chain(
        repo, left, head, None, layer, expected_clear=None, check_clear=True,
    )
    assert outcome.pending_summary is not None
    assert outcome.pending_summary[0].resolve() == summary.resolve()
    assert not summary.exists()
    replay.verify_chain_originals(repo, outcome, summary_written=False)

    checks = []
    orig_verify_originals = replay.verify_chain_originals

    def spy_originals(target_repo, out, *, summary_written=False):
        checks.append(summary_written)
        return orig_verify_originals(target_repo, out, summary_written=summary_written)

    with monkeypatch.context() as patch:
        patch.setattr(replay, "verify_chain_originals", spy_originals)
        assert payload(record(python_exe, repo, layer))["result"] == {"recorded": True}
    assert checks == [False, True]
    assert summary.is_file()
    ptr = instance_pointer(repo, delivery_of(repo))
    checksum, last, _ = receipt_digest(layer.resolve())
    assert ptr["receipts_sha256"] == checksum and str(last) == ptr["last"]
    assert payload(record(python_exe, repo, layer))["result"] == {"recorded": True}


def test_record_v3_leaf_pending_summary_refuses_winner_and_prewrite_drift(python_exe, tmp_path, monkeypatch):
    """写末层汇总前发现原件漂移或并发赢家已写 boundary.json 时，拒绝覆盖并保持 clear 不推进。"""
    repo, layer = make_run(python_exe, tmp_path)
    summary = _make_multipage_layer(python_exe, repo, layer, with_finding=False)

    r1 = layer / "reports/r1.json"
    stamp = r1.stat()
    orig_verify_chain = local_context.verify_record_chain

    def drift_after_pass_b(*args, **kwargs):
        out = orig_verify_chain(*args, **kwargs)
        os.utime(r1, ns=(stamp.st_atime_ns, stamp.st_mtime_ns + 1_000_000))
        return out

    with monkeypatch.context() as patch:
        patch.setattr(local_context, "verify_record_chain", drift_after_pass_b)
        denied = record(python_exe, repo, layer)
    assert denied.returncode == 1 and error_of(denied)["error"] == "invalid_review_report"
    assert not summary.exists() and clear_commits.load(repo, "code_review") is None
    os.utime(r1, ns=(stamp.st_atime_ns, stamp.st_mtime_ns))

    winner_body = {"forged": "winner"}
    winner_ino = {}

    def race_winner_before_summary(*args, **kwargs):
        out = orig_verify_chain(*args, **kwargs)
        summary.write_text(json.dumps(winner_body) + "\n", encoding="utf-8")
        winner_ino["ino"] = summary.lstat().st_ino
        return out

    with monkeypatch.context() as patch:
        patch.setattr(local_context, "verify_record_chain", race_winner_before_summary)
        denied_winner = record(python_exe, repo, layer)
    assert denied_winner.returncode == 1 and error_of(denied_winner)["error"] == "invalid_review_report"
    assert summary.lstat().st_ino == winner_ino["ino"] and read(summary) == winner_body
    assert clear_commits.load(repo, "code_review") is None

    with pytest.raises(MDFError, match="拒绝覆盖赢家"):
        record_publish._write_summary_exclusive(summary, {"other": 1})
    assert summary.lstat().st_ino == winner_ino["ino"] and read(summary) == winner_body


def test_record_v3_historical_layer_missing_multipage_summary_rejected_readonly(python_exe, tmp_path):
    """历史父层缺少多页 boundary.json 时，Record 拒绝补写并保持历史层严格只读。"""
    repo, parent_dir = make_run(python_exe, tmp_path)
    parent_summary = _make_multipage_layer(python_exe, repo, parent_dir, with_finding=True)
    adjudicate(python_exe, repo, parent_dir)
    assert parent_summary.is_file()

    tip = sha(repo)
    (repo / "src/file00.py").write_text("hist_fixed = 2\n")
    commit(repo)
    child_dir = parent_dir / "repair"
    payload(packet(python_exe, repo, child_dir, "--against", tip, "--single-incremental"))
    for file in sorted(child_dir.glob("shard-*.json")):
        pkt = read(file)
        save(child_dir / f"reports/{pkt['slot']['slot_id']}.json", answer(pkt))
    assert not payload(stage(python_exe, repo, child_dir))["result"]["boundary_required"]

    parent_summary.unlink()
    denied = record(python_exe, repo, parent_dir)
    assert denied.returncode == 1 and error_of(denied)["error"] == "invalid_review_report"
    assert not parent_summary.exists() and clear_commits.load(repo, "code_review") is None


def test_record_v3_expected_clear_consistency_and_sibling_key_isolation(python_exe, tmp_path, monkeypatch):
    """expected_clear（含显式 None）在首读、B 结束与 publish/CAS 三处一致；兄弟键写入不受影响。"""
    repo, run, _ = repair_chain(python_exe, tmp_path, 1)
    data = delivery_of(repo)
    left = read(run / "plan.json")["left"]
    head = sha(repo)
    peer = tmp_path / "peer-clear"
    smoke_peer = tmp_path / "smoke-clear"
    git(repo, "worktree", "add", "--detach", str(peer), head)
    git(repo, "worktree", "add", "--detach", str(smoke_peer), left)

    def inject_code_review_between_passes():
        assert clear_commits.record(peer, "code_review", head, expected=None) is True

    with pytest.raises(MDFError, match="clear_commit 在取证期间已变化"):
        local_context.verify_record_chain(
            repo, left, head, None, run, expected_clear=None, check_clear=True,
            before_pass_b=inject_code_review_between_passes,
        )
    assert clear_commits.load(repo, "code_review") == head

    clear_commits.state_file(repo).unlink()
    orig_verify_chain = local_context.verify_record_chain

    def inject_code_review_after_pass_b(*args, **kwargs):
        out = orig_verify_chain(*args, **kwargs)
        assert clear_commits.record(peer, "code_review", head, expected=None) is True
        return out

    with monkeypatch.context() as patch:
        patch.setattr(local_context, "verify_record_chain", inject_code_review_after_pass_b)
        rejected = payload(record(python_exe, repo, run))["result"]
    assert rejected == {"recorded": False, "reason": "clear_changed"}
    assert not pointer_file(repo, data).exists()

    clear_commits.state_file(repo).unlink()
    sibling_written = []

    def write_sibling_between_passes():
        if not sibling_written:
            assert clear_commits.record(smoke_peer, "verify_smoke", left, expected=None) is True
            sibling_written.append(left)

    orig_two_pass = replay.verify_chain_two_pass

    def wrap_two_pass(*args, before_pass_b=None, **kwargs):
        def combined():
            write_sibling_between_passes()
            if before_pass_b is not None:
                before_pass_b()
        return orig_two_pass(*args, before_pass_b=combined, **kwargs)

    with monkeypatch.context() as patch:
        patch.setattr(replay, "verify_chain_two_pass", wrap_two_pass)
        assert payload(record(python_exe, repo, run))["result"] == {"recorded": True}
    state = read(clear_commits.state_file(repo))
    assert state == {"code_review": head, "verify_smoke": left}


def test_record_v3_ab_drift_counterexamples(python_exe, tmp_path):
    """A->B 窗口内的关键原件与否定事实漂移：JSON true/1、mtime、新出现 pointer、未登记子 repair 与直接父篡改均拒绝。"""
    repo, run, leaf = repair_chain(python_exe, tmp_path, 1)
    data = delivery_of(repo)
    left = read(run / "plan.json")["left"]
    head = sha(repo)
    r1 = run / "reports/r1.json"
    raw_r1 = r1.read_bytes()
    stamp_r1 = r1.stat()
    ptr_path = pointer_file(repo, data)
    trailing_repair = leaf / "repair"

    cases = [
        ("mtime", lambda: os.utime(r1, ns=(stamp_r1.st_atime_ns, stamp_r1.st_mtime_ns + 1_000_000)),
         lambda: (r1.write_bytes(raw_r1), os.utime(r1, ns=(stamp_r1.st_atime_ns, stamp_r1.st_mtime_ns)))),
        ("json_bool_vs_int", lambda: save(r1, dict(read(r1), findings=[dict(read(r1)["findings"][0], line=True)])),
         lambda: (r1.write_bytes(raw_r1), os.utime(r1, ns=(stamp_r1.st_atime_ns, stamp_r1.st_mtime_ns)))),
        ("pointer_appeared", lambda: (ptr_path.parent.mkdir(parents=True, exist_ok=True), save(ptr_path, {"head": head})),
         lambda: ptr_path.unlink(missing_ok=True)),
        ("unregistered_child_repair", lambda: trailing_repair.mkdir(parents=True, exist_ok=True),
         lambda: trailing_repair.rmdir() if trailing_repair.exists() else None),
    ]
    for label, mutate, cleanup in cases:
        try:
            with pytest.raises(MDFError, match=".") as exc:
                local_context.verify_record_chain(
                    repo, left, head, None, run, expected_clear=None, check_clear=True,
                    before_pass_b=mutate,
                )
            assert exc.value.code == "invalid_review_report", label
        finally:
            cleanup()

    assert payload(record(python_exe, repo, run))["result"] == {"recorded": True}
    old_ptr = instance_pointer(repo, data)

    (repo / "src/file00.py").write_text("round2_ab = 1\n")
    commit(repo)
    nxt = leaf / "next"
    payload(packet(python_exe, repo, nxt))
    for file in sorted(nxt.glob("shard-*.json")):
        pkt = read(file)
        save(nxt / f"reports/{pkt['slot']['slot_id']}.json", answer(pkt))
    assert not payload(stage(python_exe, repo, nxt))["result"]["boundary_required"]

    nxt_left = read(nxt / "plan.json")["left"]
    nxt_head = sha(repo)
    try:
        with pytest.raises(MDFError) as exc:
            local_context.verify_record_chain(
                repo, nxt_left, nxt_head, old_ptr, nxt, expected_clear=old_ptr["head"], check_clear=True,
                before_pass_b=lambda: save(r1, dict(read(r1), packet_sha256="0" * 64)),
            )
        assert exc.value.code == "invalid_review_report"
    finally:
        r1.write_bytes(raw_r1)
        os.utime(r1, ns=(stamp_r1.st_atime_ns, stamp_r1.st_mtime_ns))

    assert payload(record(python_exe, repo, nxt))["result"] == {"recorded": True}
