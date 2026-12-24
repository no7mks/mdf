"""#104 v3 Record 单次有序归约、两轮独立取证、末层延迟汇总与反例测试。"""
import contextvars
import copy
import fcntl
import json
import os
import shutil
import stat
from pathlib import Path

import pytest

from mdf_core.foundation.errors import MDFError
from mdf_core.lifecycle.delivery_state import digest
from mdf_core.reviewing import local_context, planning, prepare, record_publish, replay
from mdf_core.reviewing.history import instance_pointer, pointer_file, receipt_digest
from mdf_core.reviewing.prepare import delivery_of
from mdf_core.reviewing.rechecks import chain_path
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


def test_record_v3_restores_adjudicated_leaf_summary(python_exe, tmp_path):
    repo, layer = make_run(python_exe, tmp_path)
    summary = _make_multipage_layer(python_exe, repo, layer, with_finding=True)
    assert adjudicate(python_exe, repo, layer)["decision"] == "pass"
    verdict = layer / "adjudications.json"
    original, expected = verdict.read_bytes(), read(summary)
    summary.unlink()
    assert payload(record(python_exe, repo, layer))["result"] == {"recorded": True}
    assert read(summary) == expected and verdict.read_bytes() == original
    assert clear_commits.load(repo, "code_review") == sha(repo)


def test_first_repair_checks_parent_after_exclusive_summary(python_exe, tmp_path, monkeypatch):
    repo, parent = make_run(python_exe, tmp_path)
    summary = _make_multipage_layer(python_exe, repo, parent, with_finding=True)
    adjudicate(python_exe, repo, parent)
    expected = read(summary)
    summary.unlink()
    tip = sha(repo)
    (repo / "src/file00.py").write_text("fixed = 2\n")
    commit(repo)
    child = parent / "repair"
    receipt = parent / "reports/r1.json"
    moved = tmp_path / "moved.json"
    write = record_publish._write_summary_exclusive

    def dispatch():
        return packet(python_exe, repo, child, "--against", tip, "--single-incremental")

    def compete(path, value):
        save(path, {"winner": True})
        winner.append(path.stat().st_ino)
        write(path, value)

    winner = []
    with monkeypatch.context() as patch:
        patch.setattr(record_publish, "_write_summary_exclusive", compete)
        assert "拒绝覆盖赢家" in dispatch().stderr
    assert not child.exists() and read(summary) == {"winner": True} and winner == [summary.stat().st_ino]
    summary.unlink()

    def drop_receipt(path, value):
        write(path, value)
        receipt.rename(moved)

    with monkeypatch.context() as patch:
        patch.setattr(record_publish, "_write_summary_exclusive", drop_receipt)
        denied = dispatch()
    assert denied.returncode and "无法读取记录: r1.json" in denied.stderr
    assert read(summary) == expected and not child.exists()
    moved.rename(receipt)
    payload(dispatch())
    assert (child / "plan.json").is_file()


def test_first_repair_rechecks_git_after_parent_summary(python_exe, tmp_path, monkeypatch):
    repo, parent = make_run(python_exe, tmp_path)
    attrs = tmp_path / "outside.attributes"
    attrs.write_text("")
    git(repo, "config", "--local", "core.attributesFile", str(attrs))
    summary = _make_multipage_layer(python_exe, repo, parent, with_finding=True)
    adjudicate(python_exe, repo, parent)
    expected = read(summary)
    summary.unlink()
    tip = sha(repo)
    # 只让子轮新增的路径切换为 binary，父轮 diff 不受影响。
    (repo / "src/file00.py").rename(repo / "src/renamed.py")
    commit(repo)
    child = parent / "repair"
    args = (python_exe, repo, child, "--against", tip, "--single-incremental")
    write = record_publish._write_summary_exclusive

    def change_diff(path, value):
        write(path, value)
        attrs.write_text("src/renamed.py -diff\n")

    with monkeypatch.context() as patch:
        patch.setattr(record_publish, "_write_summary_exclusive", change_diff)
        denied = packet(*args)
    assert denied.returncode and error_of(denied)["error"] == "invalid_review_report"
    assert not child.exists() and read(summary) == expected
    attrs.write_text("")
    summary.unlink()
    payload(packet(*args))
    slot = read(child / "shard-r1.json")["slot"]
    assert read(summary) == expected and "src/renamed.py" in slot["paths"] and not slot["binary"]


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

    raw_summary = parent_summary.read_bytes()
    summary_stamp = parent_summary.stat()
    parent_summary.unlink()
    denied = record(python_exe, repo, parent_dir)
    err = error_of(denied)
    assert denied.returncode == 1
    assert err["error"] == "invalid_delivery"
    assert err["message"] == "无法读取记录: boundary.json"
    assert err["details"] is None
    assert not parent_summary.exists()
    assert clear_commits.load(repo, "code_review") is None
    assert not pointer_file(repo, delivery_of(repo)).exists()
    assert not record_publish.journal_path(repo).exists()

    parent_summary.write_bytes(raw_summary)
    os.utime(parent_summary, ns=(summary_stamp.st_atime_ns, summary_stamp.st_mtime_ns))
    assert payload(record(python_exe, repo, parent_dir))["result"] == {"recorded": True}
    assert instance_pointer(repo, delivery_of(repo))["root"] == str(parent_dir.resolve())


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


def _finish_single_layer(python_exe, repo, layer):
    for file in sorted(layer.glob("shard-*.json")):
        pkt = read(file)
        save(layer / f"reports/{pkt['slot']['slot_id']}.json", answer(pkt))
    assert not payload(stage(python_exe, repo, layer))["result"]["boundary_required"]


def _start_round_two(python_exe, repo, prev_leaf, text="round2_v3 = 1\n"):
    (repo / "src/file00.py").write_text(text)
    commit(repo)
    nxt = prev_leaf / "next"
    payload(packet(python_exe, repo, nxt))
    _finish_single_layer(python_exe, repo, nxt)
    return nxt


def _crash_after_clear(monkeypatch, repo, run, python_exe):
    orig_write = clear_commits._write

    def crash(path, state):
        orig_write(path, state)
        if path == clear_commits.state_file(repo):
            raise SystemExit(9)

    with monkeypatch.context() as patch:
        patch.setattr(clear_commits, "_write", crash)
        result = record(python_exe, repo, run)
    assert result.returncode == 9


def _forge_old_chain_journal(repo, orig_body, mutated_old_target):
    body = copy.deepcopy(orig_body)
    for item in body["targets"]:
        if item["role"] == "old_chain":
            item["target"] = mutated_old_target
            item["target_sha256"] = digest(mutated_old_target)
    ptr_target = next(item["target"] for item in body["targets"] if item["role"] == "pointer")
    op_id = record_publish._compute_op_id(
        body["identity"], body["repo"], body["left"], body["head"],
        body["run_dir"], body["clear"]["expected"], ptr_target, body["targets"],
    )
    marker = record_publish.done_marker_path(repo, op_id)
    staged = record_publish.stage_dir(repo, op_id)
    body["op_id"] = op_id
    body["done_marker"] = str(marker)
    body["stage_dir"] = str(staged)
    staged.mkdir(parents=True, exist_ok=True)
    for item in body["targets"]:
        record_publish._write_private_json(staged / item["staged"], item["target"])
    record_publish._write_private_json(marker, dict(
        op_id=op_id, head=body["head"], clear_expected=body["clear"]["expected"],
        sha256=digest([op_id, body["head"], body["clear"]["expected"]]),
    ))
    record_publish._write_private_json(record_publish.journal_path(repo), dict(body=body, sha256=digest(body)))
    return marker, staged


def test_record_v3_observes_each_recheck_edge_once_per_pass(python_exe, tmp_path, monkeypatch):
    from mdf_core.reviewing import rechecks
    from test_review_recheck import finish, recheck, reviewed

    repo, _, parent = reviewed(python_exe, tmp_path)
    markers = []
    for n in range(3):
        left = sha(repo)
        (repo / "src/own.py").write_text(f"recheck = {n}\n")
        commit(repo)
        parent, _ = recheck(python_exe, repo, left, parent)
        markers.append(parent / "recheck.json")
    (repo / "src/own.py").write_text("ordinary = 1\n")
    commit(repo)
    nxt = parent / "next"
    payload(packet(python_exe, repo, nxt))
    finish(python_exe, repo, nxt)
    seen = []
    read_original = rechecks.read_recorded_json

    def observe(path, session, **kwargs):
        if path.name == "recheck.json":
            seen.append((session.phase, path))
        return read_original(path, session, **kwargs)

    with monkeypatch.context() as patch:
        patch.setattr(rechecks, "read_recorded_json", observe)
        assert payload(record(python_exe, repo, nxt))["result"] == {"recorded": True}
    assert seen == [(phase, marker) for phase in ("A", "B") for marker in markers]


def test_record_v3_reobserves_git_after_clear_lock_contention(python_exe, tmp_path, monkeypatch):
    repo, run, _ = repair_chain(python_exe, tmp_path, 1)
    attrs = tmp_path / "outside.attributes"
    attrs.write_text("")
    git(repo, "config", "--local", "core.attributesFile", str(attrs))
    journal = record_publish.journal_path(repo)
    flock = fcntl.flock
    attempts = []

    def contend(fd, op):
        if journal.exists() and op == (fcntl.LOCK_EX | fcntl.LOCK_NB) and not attempts:
            attempts.append(op)
            raise BlockingIOError()
        if journal.exists() and op == fcntl.LOCK_EX:
            attempts.append(op)
            attrs.write_text("src/file00.py -diff\n")
        flock(fd, op)

    with monkeypatch.context() as patch:
        patch.setattr(fcntl, "flock", contend)
        denied = record(python_exe, repo, run)
    assert attempts == [fcntl.LOCK_EX | fcntl.LOCK_NB, fcntl.LOCK_EX]
    assert denied.returncode and error_of(denied)["error"] == "invalid_review_report"
    assert not journal.exists() and not pointer_file(repo, delivery_of(repo)).exists()
    assert clear_commits.load(repo, "code_review") is None
    attrs.write_text("")
    assert payload(record(python_exe, repo, run))["result"] == {"recorded": True}


def test_record_v3_keeps_first_expected_clear_across_lock_retry(python_exe, tmp_path, monkeypatch):
    repo, run, layer = repair_chain(python_exe, tmp_path, 0)
    assert payload(record(python_exe, repo, run))["result"] == {"recorded": True}
    data = delivery_of(repo)
    pointer = instance_pointer(repo, data)
    chain = chain_path(repo, data, digest(pointer))
    nxt = _start_round_two(python_exe, repo, layer)
    peer = tmp_path / "peer"
    git(repo, "worktree", "add", "--detach", str(peer), "develop")
    peer_head = sha(peer)
    journal = record_publish.journal_path(repo)
    flock, cleanup = fcntl.flock, record_publish.cleanup_artifacts

    def contend_once(key, expected):
        attempts = []

        def contend(fd, op):
            if journal.exists() and op == (fcntl.LOCK_EX | fcntl.LOCK_NB) and not attempts:
                attempts.append(op)
                raise BlockingIOError()
            flock(fd, op)

        def after_cleanup(*args, **kwargs):
            cleanup(*args, **kwargs)
            if len(attempts) == 1:
                assert not journal.exists()
                assert clear_commits.record(peer, key, peer_head, expected=expected)
                attempts.append(key)

        with monkeypatch.context() as patch:
            patch.setattr(fcntl, "flock", contend)
            patch.setattr(record_publish, "cleanup_artifacts", after_cleanup)
            result = payload(record(python_exe, repo, nxt))["result"]
        assert attempts == [fcntl.LOCK_EX | fcntl.LOCK_NB, key] and not journal.exists()
        return result

    for expected in (pointer["head"], None):
        assert contend_once("code_review", expected) == {"recorded": False, "reason": "clear_changed"}
        assert clear_commits.load(repo, "code_review") == peer_head
        assert read(pointer_file(repo, data)) == pointer and not read(chain)["archived"]
        assert clear_commits.invalidate(peer, "code_review", peer_head, expected=peer_head)

    assert contend_once("verify_smoke", None) == {"recorded": True}
    assert clear_commits.load(repo, "verify_smoke") == peer_head
    assert clear_commits.load(repo, "code_review") == sha(repo)
    assert read(chain)["archived"] and instance_pointer(repo, data)["head"] == sha(repo)


def test_record_v3_rechecks_originals_and_identity_inside_clear_lock(python_exe, tmp_path, monkeypatch):
    """P1-1: 等待 clear_lock 后移走父回执、切到同 OID detached HEAD 或篡改已写汇总，均在锁内拒绝且不推进状态。"""
    repo, run, _ = repair_chain(python_exe, tmp_path / "wait-parent", 1)
    data = delivery_of(repo)
    branch = data["branch"]
    head = sha(repo)
    jpath = record_publish.journal_path(repo)
    parent_r1 = run / "reports/r1.json"
    raw_r1 = parent_r1.read_bytes()
    r1_stamp = parent_r1.stat()

    def run_with_lock_injection(target_repo, target_run, mutate):
        orig_flock = clear_commits.fcntl.flock
        fired = []
        target_jpath = record_publish.journal_path(target_repo)

        def hook_flock(fd, op):
            orig_flock(fd, op)
            if not fired and op == (fcntl.LOCK_EX | fcntl.LOCK_NB) and target_jpath.is_file():
                fired.append(1)
                mutate()

        with monkeypatch.context() as patch:
            patch.setattr(clear_commits.fcntl, "flock", hook_flock)
            res = record(python_exe, target_repo, target_run)
        assert fired == [1]
        return res

    denied_r1 = run_with_lock_injection(repo, run, lambda: parent_r1.unlink())
    err_r1 = error_of(denied_r1)
    assert denied_r1.returncode == 1 and err_r1["error"] == "invalid_delivery"
    assert err_r1["message"] == "无法读取记录: r1.json"
    assert clear_commits.load(repo, "code_review") is None
    assert not pointer_file(repo, data).exists() and not jpath.exists()
    parent_r1.write_bytes(raw_r1)
    os.utime(parent_r1, ns=(r1_stamp.st_atime_ns, r1_stamp.st_mtime_ns))

    denied_detach = run_with_lock_injection(repo, run, lambda: git(repo, "checkout", "--detach", head))
    assert denied_detach.returncode == 1 and error_of(denied_detach)["error"] == "invalid_review_report"
    assert clear_commits.load(repo, "code_review") is None
    assert not pointer_file(repo, data).exists() and not jpath.exists()
    git(repo, "checkout", branch)

    assert payload(record(python_exe, repo, run))["result"] == {"recorded": True}
    assert clear_commits.load(repo, "code_review") == head

    repo2, layer2 = make_run(python_exe, tmp_path / "wait-summary")
    summary2 = _make_multipage_layer(python_exe, repo2, layer2, with_finding=False)
    data2 = delivery_of(repo2)
    denied_sum = run_with_lock_injection(repo2, layer2, lambda: summary2.unlink())
    assert denied_sum.returncode == 1 and error_of(denied_sum)["error"] == "invalid_review_report"
    assert clear_commits.load(repo2, "code_review") is None
    assert not pointer_file(repo2, data2).exists() and not record_publish.journal_path(repo2).exists()


def test_record_v3_recovery_and_idempotent_verify_originals_after_pass_b(python_exe, tmp_path, monkeypatch):
    """P1-1: 恢复与幂等路径在 Pass B 后移走 receipt_digest 不读的 shard 时均拒绝并保留现场，还原后成功。"""
    repo, run, _ = repair_chain(python_exe, tmp_path, 0)
    data = delivery_of(repo)
    ptr_path = pointer_file(repo, data)
    jpath = record_publish.journal_path(repo)
    shard_r1 = run / "shard-r1.json"
    raw_shard = shard_r1.read_bytes()
    shard_stamp = shard_r1.stat()

    _crash_after_clear(monkeypatch, repo, run, python_exe)
    assert jpath.is_file() and not ptr_path.exists()

    orig_verify_chain = local_context.verify_record_chain

    def drop_shard_after_pass_b(*args, **kwargs):
        out = orig_verify_chain(*args, **kwargs)
        if shard_r1.exists():
            shard_r1.unlink()
        return out

    with monkeypatch.context() as patch:
        patch.setattr(local_context, "verify_record_chain", drop_shard_after_pass_b)
        denied_rec = record(python_exe, repo, run)
    assert denied_rec.returncode == 1 and error_of(denied_rec)["error"] == "invalid_delivery"
    assert not ptr_path.exists() and jpath.is_file()

    shard_r1.write_bytes(raw_shard)
    os.utime(shard_r1, ns=(shard_stamp.st_atime_ns, shard_stamp.st_mtime_ns))
    assert payload(record(python_exe, repo, run))["result"] == {"recorded": True}
    assert ptr_path.is_file() and not jpath.exists()

    with monkeypatch.context() as patch:
        patch.setattr(local_context, "verify_record_chain", drop_shard_after_pass_b)
        denied_idem = record(python_exe, repo, run)
    assert denied_idem.returncode == 1 and error_of(denied_idem)["error"] == "invalid_delivery"

    shard_r1.write_bytes(raw_shard)
    os.utime(shard_r1, ns=(shard_stamp.st_atime_ns, shard_stamp.st_mtime_ns))
    assert payload(record(python_exe, repo, run))["result"] == {"recorded": True}


def test_record_v3_recovery_derives_old_chain_target_from_real_chain(python_exe, tmp_path, monkeypatch):
    """P1-2: EXPECTED 旧链恢复仅允许从真实旧链翻 archived，拒绝自洽伪造 links 或 UNCHANGED 跳过归档。"""
    repo, run, layer = repair_chain(python_exe, tmp_path, 0)
    assert payload(record(python_exe, repo, run))["result"] == {"recorded": True}
    data = delivery_of(repo)
    old_ptr = instance_pointer(repo, data)
    old_chain = chain_path(repo, data, digest(old_ptr))
    real_old = read(old_chain)
    assert real_old["archived"] is False and real_old["links"] == []

    nxt = _start_round_two(python_exe, repo, layer)
    _crash_after_clear(monkeypatch, repo, nxt, python_exe)
    jpath = record_publish.journal_path(repo)
    orig_journal_bytes = jpath.read_bytes()
    orig_body = read(jpath)["body"]
    new_chain = Path(next(item["path"] for item in orig_body["targets"] if item["role"] == "new_chain"))
    assert read(old_chain) == real_old and not new_chain.exists()

    forged_links = [{"root": str(nxt.resolve())}]
    for bad_target in (
        dict(real_old, archived=True, links=forged_links, links_sha256=digest(forged_links)),
        dict(real_old, archived=False),
    ):
        forged_marker, forged_stage = _forge_old_chain_journal(repo, orig_body, bad_target)
        try:
            for call in (mdf(python_exe, "review-prepare", "--repo", str(repo)), record(python_exe, repo, nxt)):
                assert call.returncode == 1 and error_of(call)["error"] == "invalid_review_report"
                assert read(old_chain) == real_old
                assert read(pointer_file(repo, data)) == old_ptr
                assert not new_chain.exists() and jpath.is_file()
        finally:
            forged_marker.unlink(missing_ok=True)
            shutil.rmtree(forged_stage, ignore_errors=True)

    jpath.write_bytes(orig_journal_bytes)
    assert payload(record(python_exe, repo, nxt))["result"] == {"recorded": True}
    assert not jpath.exists()
    assert read(old_chain) == dict(real_old, archived=True)
    assert read(pointer_file(repo, data))["root"] == str(nxt.resolve())
    assert new_chain.is_file() and read(new_chain)["archived"] is False and read(new_chain)["links"] == []


def test_record_v3_prepare_local_consistent_across_concurrent_publish(python_exe, tmp_path, monkeypatch):
    """P1-3: prepare.local 读 clear 与 pointer 之间发生完整并发发布或崩溃恢复，不得暴露混态。"""
    repo, run, _ = repair_chain(python_exe, tmp_path / "full-race", 0)
    head = sha(repo)
    before = payload(mdf(python_exe, "review-prepare", "--repo", str(repo), "--against", head, "--single-incremental"))["result"]
    assert before["clear_commit"] is None and before["skip_review"] is True

    orig_ptr = prepare.instance_pointer
    calls = []
    in_concurrent = False

    def complete_record_mid_read(target_repo, data):
        nonlocal in_concurrent
        if in_concurrent or record_publish._RECOVERING.get() or record_publish._PUBLISHING.get():
            return orig_ptr(target_repo, data)
        calls.append(len(calls) + 1)
        if len(calls) == 1:
            in_concurrent = True
            try:
                done = contextvars.Context().run(lambda: payload(record(python_exe, repo, run))["result"])
            finally:
                in_concurrent = False
            assert done == {"recorded": True}
            assert not record_publish.journal_path(repo).exists()
        return orig_ptr(target_repo, data)

    with monkeypatch.context() as patch:
        patch.setattr(prepare, "instance_pointer", complete_record_mid_read)
        after = payload(mdf(python_exe, "review-prepare", "--repo", str(repo), "--against", head, "--single-incremental"))["result"]
    assert calls == [1, 2]
    assert after["clear_commit"] == head and after["skip_review"] is False

    repo2, run2, _ = repair_chain(python_exe, tmp_path / "crash-race", 0)
    head2 = sha(repo2)
    calls2 = []
    in_concurrent2 = False

    def crash_record_mid_read(target_repo, data):
        nonlocal in_concurrent2
        if in_concurrent2 or record_publish._RECOVERING.get() or record_publish._PUBLISHING.get():
            return orig_ptr(target_repo, data)
        calls2.append(len(calls2) + 1)
        if len(calls2) == 1:
            in_concurrent2 = True
            try:
                contextvars.Context().run(lambda: _crash_after_clear(monkeypatch, repo2, run2, python_exe))
            finally:
                in_concurrent2 = False
            assert record_publish.journal_path(repo2).is_file()
        return orig_ptr(target_repo, data)

    with monkeypatch.context() as patch:
        patch.setattr(prepare, "instance_pointer", crash_record_mid_read)
        recovered = payload(mdf(python_exe, "review-prepare", "--repo", str(repo2), "--against", head2, "--single-incremental"))["result"]
    assert calls2 == [1, 2]
    assert recovered["clear_commit"] == head2 and recovered["skip_review"] is False
    assert not record_publish.journal_path(repo2).exists()
    assert pointer_file(repo2, delivery_of(repo2)).is_file()


def test_record_v3_existing_target_replace_guard_and_normal_publish_final_check(python_exe, tmp_path, monkeypatch):
    """P1-4: 现有目标替换前复核保护并发赢家（异值拒绝、同值保 inode/mode），普通发布清理前终检保护全组。"""
    repo, run, layer = repair_chain(python_exe, tmp_path / "other-winner", 0)
    assert payload(record(python_exe, repo, run))["result"] == {"recorded": True}
    data = delivery_of(repo)
    old_ptr = instance_pointer(repo, data)
    ptr_path = pointer_file(repo, data).resolve()
    nxt = _start_round_two(python_exe, repo, layer)

    winner_body = dict(old_ptr, head="0" * 40)
    winner_ino = {}
    orig_temp = record_publish._open_business_temp

    def swap_other_during_temp(parent, tag):
        if Path(parent).resolve() == ptr_path.parent and not winner_ino:
            tmp = ptr_path.with_suffix(".winner")
            tmp.write_text(json.dumps(winner_body, indent=2) + "\n", encoding="utf-8")
            os.replace(tmp, ptr_path)
            winner_ino["ino"] = ptr_path.lstat().st_ino
        return orig_temp(parent, tag)

    with monkeypatch.context() as patch:
        patch.setattr(record_publish, "_open_business_temp", swap_other_during_temp)
        denied = record(python_exe, repo, nxt)
    assert denied.returncode == 1 and error_of(denied)["error"] == "invalid_review_report"
    assert ptr_path.lstat().st_ino == winner_ino["ino"] and read(ptr_path) == winner_body
    assert record_publish.journal_path(repo).is_file()

    repo_s, run_s, layer_s = repair_chain(python_exe, tmp_path / "same-winner", 0)
    assert payload(record(python_exe, repo_s, run_s))["result"] == {"recorded": True}
    data_s = delivery_of(repo_s)
    ptr_path_s = pointer_file(repo_s, data_s).resolve()
    nxt_s = _start_round_two(python_exe, repo_s, layer_s)
    placed = {}

    def swap_same_during_temp(parent, tag):
        if Path(parent).resolve() == ptr_path_s.parent and not placed:
            staged_ptr = Path(read(record_publish.journal_path(repo_s))["body"]["stage_dir"]) / "pointer.json"
            tmp = ptr_path_s.with_suffix(".same")
            tmp.write_bytes(staged_ptr.read_bytes())
            os.chmod(tmp, 0o644)
            os.replace(tmp, ptr_path_s)
            info = ptr_path_s.lstat()
            placed["ino"] = info.st_ino
            placed["mode"] = stat.S_IMODE(info.st_mode)
        return orig_temp(parent, tag)

    with monkeypatch.context() as patch:
        patch.setattr(record_publish, "_open_business_temp", swap_same_during_temp)
        assert payload(record(python_exe, repo_s, nxt_s))["result"] == {"recorded": True}
    after_info = ptr_path_s.lstat()
    assert after_info.st_ino == placed["ino"] and stat.S_IMODE(after_info.st_mode) == placed["mode"] == 0o644
    assert not record_publish.journal_path(repo_s).exists()

    repo3, run3, _ = repair_chain(python_exe, tmp_path / "corrupt-new-chain", 0)
    data3 = delivery_of(repo3)
    orig_business = record_publish._write_business_json
    tampered = []

    def tamper_new_chain_after_link(path, value, *, exclusive=False, tag="pub"):
        written = orig_business(path, value, exclusive=exclusive, tag=tag)
        p = Path(path)
        if p.parent.parent.name == "review-rechecks" and not tampered:
            tampered.append(p)
            p.write_text(json.dumps({"tampered": True}) + "\n", encoding="utf-8")
        return written

    with monkeypatch.context() as patch:
        patch.setattr(record_publish, "_write_business_json", tamper_new_chain_after_link)
        denied3 = record(python_exe, repo3, run3)
    assert denied3.returncode == 1 and error_of(denied3)["error"] == "invalid_review_report"
    assert not pointer_file(repo3, data3).exists() and record_publish.journal_path(repo3).is_file()

    repo4, run4, _ = repair_chain(python_exe, tmp_path / "corrupt-after-pointer", 0)
    data4 = delivery_of(repo4)
    ptr_path4 = pointer_file(repo4, data4).resolve()
    seen_chain = []

    def tamper_new_chain_after_pointer(path, value, *, exclusive=False, tag="pub"):
        written = orig_business(path, value, exclusive=exclusive, tag=tag)
        p = Path(path).resolve()
        if p.parent.parent.name == "review-rechecks":
            seen_chain.append(p)
        elif p == ptr_path4 and seen_chain:
            seen_chain[0].write_text(json.dumps({"tampered_final": True}) + "\n", encoding="utf-8")
        return written

    with monkeypatch.context() as patch:
        patch.setattr(record_publish, "_write_business_json", tamper_new_chain_after_pointer)
        denied4 = record(python_exe, repo4, run4)
    assert denied4.returncode == 1 and error_of(denied4)["error"] == "invalid_review_report"
    assert record_publish.journal_path(repo4).is_file()


def test_record_v3_rejects_unregistered_next_recheck_without_writing_summary(python_exe, tmp_path):
    """P1-5: 当前待发布根含未登记 next/recheck.json 时拒绝且不补写多页汇总，清理后正常录并兼容历史合法 next。"""
    repo, layer = make_run(python_exe, tmp_path)
    summary = _make_multipage_layer(python_exe, repo, layer, with_finding=False)
    data = delivery_of(repo)
    unregistered_next = layer / "next"
    unregistered_next.mkdir()
    save(unregistered_next / "recheck.json", {"unregistered": True})

    denied = record(python_exe, repo, layer)
    err = error_of(denied)
    assert denied.returncode == 1 and err["error"] == "invalid_review_report"
    assert "末端 next 留有未计入的验收标记" in err["message"]
    assert not summary.exists()
    assert clear_commits.load(repo, "code_review") is None
    assert not pointer_file(repo, data).exists() and not record_publish.journal_path(repo).exists()

    shutil.rmtree(unregistered_next)
    assert payload(record(python_exe, repo, layer))["result"] == {"recorded": True}
    assert summary.is_file()

    nxt = _start_round_two(python_exe, repo, layer)
    assert payload(record(python_exe, repo, nxt))["result"] == {"recorded": True}
    assert instance_pointer(repo, data)["root"] == str(nxt.resolve())


def test_record_v3_cli_maps_concurrent_clear_change_between_passes_to_clear_changed(python_exe, tmp_path, monkeypatch):
    """P2-6: 已有 pointer 的增量轮在 A->B 间被 peer 推进共享 clear 时，CLI 保留 clear_changed 信封，内部仍拒绝。"""
    repo, run, layer = repair_chain(python_exe, tmp_path, 0)
    assert payload(record(python_exe, repo, run))["result"] == {"recorded": True}
    data = delivery_of(repo)
    old_ptr = instance_pointer(repo, data)
    old_chain = chain_path(repo, data, digest(old_ptr))
    nxt = _start_round_two(python_exe, repo, layer)
    nxt_left = read(nxt / "plan.json")["left"]
    head2 = sha(repo)

    peer = tmp_path / "peer-clear-p2"
    git(repo, "worktree", "add", "-b", "feature/peer-p2", str(peer), "develop")
    (peer / "src/peer_p2.py").write_text("peer = 2\n")
    commit(peer)
    peer_head = sha(peer)

    orig_two_pass = replay.verify_chain_two_pass
    injected = []

    def inject_peer_clear_between_passes(*args, before_pass_b=None, **kwargs):
        def combined():
            if not injected:
                assert clear_commits.record(peer, "code_review", peer_head, expected=old_ptr["head"]) is True
                injected.append(peer_head)
            if before_pass_b is not None:
                before_pass_b()
        return orig_two_pass(*args, before_pass_b=combined, **kwargs)

    with monkeypatch.context() as patch:
        patch.setattr(replay, "verify_chain_two_pass", inject_peer_clear_between_passes)
        cli_res = payload(record(python_exe, repo, nxt))["result"]
    assert injected == [peer_head]
    assert cli_res == {"recorded": False, "reason": "clear_changed"}
    assert read(pointer_file(repo, data)) == old_ptr
    assert read(old_chain)["archived"] is False
    assert clear_commits.load(repo, "code_review") == peer_head
    assert not record_publish.journal_path(repo).exists()

    with pytest.raises(MDFError, match="clear_commit 在取证期间已变化") as exc:
        local_context.verify_record_chain(
            repo, nxt_left, head2, old_ptr, nxt, expected_clear=old_ptr["head"], check_clear=True,
        )
    assert exc.value.code == "invalid_review_report"


def test_record_v3_fixed_reads_end_before_pass_b_and_publication(python_exe, tmp_path, monkeypatch):
    from mdf_core.reviewing.evidence import current_session
    from mdf_core.workspace import gitutil

    repo, run, _ = repair_chain(python_exe, tmp_path, 1)
    head = sha(repo)
    seen = []
    original = gitutil.run_probe

    def observe(args, **kwargs):
        session = current_session(repo)
        seen.append((session.phase if session else None, args))
        return original(args, **kwargs)

    with monkeypatch.context() as patch:
        patch.setattr(gitutil, "_supports_objectmode", lambda *_: False)
        patch.setattr(gitutil, "run_probe", observe)
        assert payload(record(python_exe, repo, run))["result"] == {"recorded": True}
    # 入口与 A 共享固定 module 正文，B 重新读取。两轮均从本轮带 size 的原始树投影测量输入。
    assert [phase for phase, args in seen if "show" in args and args[-1].endswith(":.mdf/modules.yaml")] == [None, "B"]
    assert [phase for phase, args in seen if args[-3:] == ["ls-tree", "-rlz", head]] == ["A", "B"]
    assert not any("--full-tree" in args for _, args in seen)
    # 同一发布计划只取一次身份，锁内和落盘后各自重新确认。
    assert [phase for phase, args in seen if "config" in args and args[-1].endswith(".mdf-instance")] == [None, "A", "B", None, None, None]
    assert clear_commits.load(repo, "code_review") == head
