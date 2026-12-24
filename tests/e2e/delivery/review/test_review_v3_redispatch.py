"""v3 force 同请求重派、已观察边界页缺失、锁内终检与两轮共享链端到端测试。"""
from __future__ import annotations

from contextlib import contextmanager
import json
import os
from pathlib import Path

import pytest

from mdf_core.foundation.errors import MDFError
from mdf_core.hub import store
from mdf_core.hub.store import transaction
from mdf_core.lifecycle import target_integration
from mdf_core.lifecycle.delivery_state import digest
from mdf_core.reviewing import attempt, history, local_context, preservation, replay
from mdf_core.workspace import clear_commits
from mdf_core.workspace.gitutil import git_common_dir
from mdf_test_support import git, mdf, payload
from support_delivery import commit
from support_github_flow import error_of
from support_review import adjudicate
from test_review_integration import (
    complete,
    consolidate,
    finish_pages,
    incoming,
    integrate,
    prepare,
    respond,
    verify,
)
from test_review_packets import stage
from test_review_recheck import (
    answer,
    finish,
    integrate as integrate_recheck,
    packet,
    prepare_materials,
    read,
    record,
    reviewed,
    save,
    sha,
)
from .test_review_recheck_blockers import advance_target
from .test_review_recovery import B, old_receipts, repair_receipts, root, supplement
from .test_review_recovery_switch import switch_bound_repair
from .test_review_rule_history import dispatch, files, note, sign, with_rules


def _write_clear_state(repo: Path, state: dict[str, str]) -> None:
    path = clear_commits.state_file(repo)
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(json.dumps(state), encoding="utf-8")


def _restore_file(path: Path, raw: bytes, st: os.stat_result) -> None:
    path.write_bytes(raw)
    os.utime(path, ns=(st.st_atime_ns, st.st_mtime_ns))


def _prepare_pre_switch(exe: str, work: Path):
    """构造到保存 review-stop.json 为止的待切换现场，尚未执行首次 preservation.isolate。"""
    repo, run = root(exe, work, "verify")
    finding = old_receipts(exe, repo, run, B)
    p = sha(repo)
    send, base = supplement(exe, repo, work, run, "verify", finding, B)
    (repo / B).write_text("approved\n", encoding="utf-8")
    git(repo, "add", B)
    send("check", work="fix")
    commit(repo)
    base["head"] = sha(repo)
    send("bind", work="fix")
    child = run / "repair"
    payload(packet(exe, repo, child, "--against", p, "--single-incremental"))
    send("settle", work="fix", result="stopped")
    repair_receipts(exe, repo, child, B, finding)
    before = files(run)
    old = read(run / "plan.json")
    with (repo / "AGENTS.md").open("a", encoding="utf-8") as stream:
        stream.write("\n隔离终检规则边界。\n")
    commit(repo)
    head = sha(repo)
    stop = dict(
        stopped=True,
        identity=old["delivery"],
        plan_sha256=old["plan_sha256"],
        head=head,
        reason="规则变化",
        evidence="原任务已停止，无在途槽",
    )
    archive = run.parent / ("abandoned-" + digest(stop))
    save(run.parent / "review-stop.json", stop)
    return repo, run, archive, before, work / "before.log"


def test_switch_redispatch_a_to_b_and_late_b_injections(python_exe, tmp_path, monkeypatch):
    """规则切换后同请求 --force：覆盖 A→B 漂移、B 末段原件终检、双异常首错与合法放行。"""
    exe = python_exe
    repo, run, _, archive, before, events, orig_events, head, _ = switch_bound_repair(exe, tmp_path, False)
    force = (exe, repo, run, "--force")
    initial_run = files(run)
    payload(packet(*force))
    assert files(run) == initial_run and files(archive) == before

    log = tmp_path / "before.log"
    orig_log, orig_log_st = log.read_bytes(), log.stat()
    shard = run / "shard-r1.json"
    orig_shard, orig_shard_st = shard.read_bytes(), shard.stat()
    stop_file = run.parent / "review-stop.json"
    orig_stop, orig_stop_st = stop_file.read_bytes(), stop_file.stat()
    switch_file = run.parent / ".review-switch.json"
    orig_switch, orig_switch_st = switch_file.read_bytes(), switch_file.stat()
    parent_receipt = run.parent / "reports" / "r1.json"
    orig_parent_receipt, orig_parent_st = parent_receipt.read_bytes(), parent_receipt.stat()
    attrs = git_common_dir(repo) / "info" / "attributes"
    attrs_existed = attrs.exists()
    orig_attrs = attrs.read_bytes() if attrs_existed else None
    clear_file = clear_commits.state_file(repo)
    orig_clear_bytes = clear_file.read_bytes()
    old_clear = clear_commits.load(repo, "code_review")
    assert old_clear and old_clear != head

    def run_injected(target_mod, target_attr: str, mutate, restore, *, expect_ok: bool = False, match: str | None = None):
        orig_fn = getattr(target_mod, target_attr)
        fired = False

        def wrapped(*args, **kwargs):
            nonlocal fired
            if not fired:
                fired = True
                mutate()
            return orig_fn(*args, **kwargs)

        try:
            with monkeypatch.context() as patch:
                patch.setattr(target_mod, target_attr, wrapped)
                res = packet(*force)
            assert fired
            if expect_ok:
                assert res.returncode == 0, res.stderr
            else:
                assert res.returncode != 0
                if match:
                    assert match in res.stderr, res.stderr
        finally:
            restore()
        assert files(run) == initial_run and files(archive) == before
        if not expect_ok:
            payload(packet(*force))

    # A → B 故障注入（位于 reverify_redispatch 入口）。
    run_injected(
        replay, "reverify_redispatch",
        lambda: log.write_bytes(b"changed-ab"),
        lambda: _restore_file(log, orig_log, orig_log_st),
        match="before.log",
    )
    run_injected(
        replay, "reverify_redispatch",
        lambda: (log.write_bytes(b"changed-dual"), shard.write_bytes(b"{}")),
        lambda: (_restore_file(log, orig_log, orig_log_st), _restore_file(shard, orig_shard, orig_shard_st)),
        match="复现日志缺失或变化",
    )
    run_injected(
        replay, "reverify_redispatch",
        lambda: save(stop_file, {**read(stop_file), "reason": "tampered"}),
        lambda: _restore_file(stop_file, orig_stop, orig_stop_st),
    )
    run_injected(
        replay, "reverify_redispatch",
        lambda: save(switch_file, {**read(switch_file), "plan_sha256": "0" * 64}),
        lambda: _restore_file(switch_file, orig_switch, orig_switch_st),
    )
    run_injected(
        replay, "reverify_redispatch",
        lambda: save(parent_receipt, {}),
        lambda: _restore_file(parent_receipt, orig_parent_receipt, orig_parent_st),
    )

    def swap_inode():
        copy = run.parent / "reports" / "r1.tmp"
        copy.write_bytes(orig_parent_receipt)
        os.utime(copy, ns=(orig_parent_st.st_atime_ns, orig_parent_st.st_mtime_ns))
        copy.replace(parent_receipt)

    run_injected(
        replay, "reverify_redispatch",
        swap_inode,
        lambda: _restore_file(parent_receipt, orig_parent_receipt, orig_parent_st),
    )
    run_injected(
        replay, "reverify_redispatch",
        lambda: (run / "repair").mkdir(),
        lambda: (run / "repair").rmdir(),
    )

    def mutate_attrs():
        attrs.parent.mkdir(parents=True, exist_ok=True)
        attrs.write_text("*.py text=auto\n", encoding="utf-8")

    def restore_attrs():
        if attrs_existed and orig_attrs is not None:
            attrs.write_bytes(orig_attrs)
        else:
            attrs.unlink(missing_ok=True)

    run_injected(replay, "reverify_redispatch", mutate_attrs, restore_attrs)
    run_injected(
        replay, "reverify_redispatch",
        lambda: _write_clear_state(repo, {"code_review": head}),
        lambda: clear_file.write_bytes(orig_clear_bytes),
    )
    # 兄弟键 verify_smoke 改动不误拒。
    run_injected(
        replay, "reverify_redispatch",
        lambda: _write_clear_state(repo, {"code_review": old_clear, "verify_smoke": head}),
        lambda: clear_file.write_bytes(orig_clear_bytes),
        expect_ok=True,
    )

    # journal 合法追加后缀不误拒，篡改前缀须拒绝。
    def append_legal_suffix():
        data = read(events)
        extra_event = {
            "key": "suffix-probe",
            "event": {"action": "open", "stage": "code-review", "head": head, "source_ref": "s", "time": 1},
            "content": digest({"s": 1}),
            "result": {},
        }
        rows = [*data["events"], extra_event]
        save(events, {"events": rows, "sha256": digest(rows)})

    def tamper_prefix():
        data = read(events)
        rows = list(data["events"])
        rows[0] = {**rows[0], "event": {**rows[0]["event"], "source_ref": "tampered"}}
        save(events, {"events": rows, "sha256": digest(rows)})

    run_injected(replay, "reverify_redispatch", append_legal_suffix, lambda: events.write_bytes(orig_events), expect_ok=True)
    run_injected(replay, "reverify_redispatch", tamper_prefix, lambda: events.write_bytes(orig_events))

    # B 末段返回前原件终检（位于 replay.verify_originals 前）。
    run_injected(
        replay, "verify_originals",
        lambda: log.write_bytes(b"late-before"),
        lambda: _restore_file(log, orig_log, orig_log_st),
        match="before.log",
    )
    run_injected(
        replay, "verify_originals",
        lambda: shard.write_bytes(b"{}"),
        lambda: _restore_file(shard, orig_shard, orig_shard_st),
    )
    run_injected(
        replay, "verify_originals",
        lambda: (log.write_bytes(b"late-dual"), shard.write_bytes(b"{}")),
        lambda: (_restore_file(log, orig_log, orig_log_st), _restore_file(shard, orig_shard, orig_shard_st)),
        match="复现日志缺失或变化",
    )
    run_injected(
        replay, "verify_originals",
        lambda: _write_clear_state(repo, {"code_review": head}),
        lambda: clear_file.write_bytes(orig_clear_bytes),
    )


def test_bound_integration_single_and_multipage_redispatch_boundaries(python_exe, tmp_path):
    """已绑定合流单页与多页重派：区分未进入边界与已观察缺页，保留合法回执更新与恢复指引。"""
    exe = python_exe

    # --- 1. 单页合流：未生成边界可合法更新回执；已观察 boundary-packet 缺失须以 invalid_delivery 拒绝 ---
    one_dir = tmp_path / "single"
    one_dir.mkdir()
    other, repo, full = prepare(exe, one_dir, 1)
    incoming(other, 1, 1)
    _, opts = integrate(exe, repo, one_dir)
    run = full / "next"
    payload(packet(exe, repo, run, *opts))

    # 未进入 boundary 前写入并更新未验回执 r1.json，重派必须合法通过。
    r1_path = run / "reports" / "r1.json"
    r1_body = answer(read(run / "shard-r1.json"))
    save(r1_path, r1_body)
    payload(packet(exe, repo, run, *opts))
    save(r1_path, {**r1_body, "findings": []})
    payload(packet(exe, repo, run, *opts))

    # 进入单页 boundary 后，observed 已登记 boundary-packet.json。
    staged = payload(stage(exe, repo, run))["result"]
    assert staged["boundary_required"] is True and staged["pages"] == 1
    bp = run / "boundary-packet.json"
    orig_bp = bp.read_bytes()
    payload(packet(exe, repo, run, *opts))

    # 移走已观察的单页 boundary-packet.json（one-missing-start）：须报 invalid_delivery、文件名与恢复指引。
    bp.unlink()
    denied = packet(exe, repo, run, *opts)
    assert denied.returncode
    err = error_of(denied)
    assert err["error"] == "invalid_delivery"
    assert "无法读取记录: boundary-packet.json" in err["message"]
    assert "--stage boundary" in err["message"]
    bp.write_bytes(orig_bp)
    payload(packet(exe, repo, run, *opts))

    # 单页边界输入损坏、额外 boundary-9、损坏 reports/boundary.json 与未知回执。
    save(bp, {})
    bad_bp = packet(exe, repo, run, *opts)
    assert bad_bp.returncode and "边界输入失效" in bad_bp.stderr and "--stage boundary" in bad_bp.stderr
    bp.write_bytes(orig_bp)

    extra_bp = run / "boundary-9.json"
    save(extra_bp, {})
    bad_set = packet(exe, repo, run, *opts)
    assert bad_set.returncode and "边界输入文件集合不符" in bad_set.stderr and "--stage boundary" in bad_set.stderr
    extra_bp.unlink()

    bad_report = run / "reports" / "boundary.json"
    save(bad_report, {})
    assert packet(exe, repo, run, *opts).returncode
    bad_report.unlink()

    unknown_report = run / "reports" / "extra.json"
    save(unknown_report, {})
    assert packet(exe, repo, run, *opts).returncode
    unknown_report.unlink()

    save(bad_report, respond(read(bp)))
    payload(packet(exe, repo, run, *opts))

    # --- 2. 多页合流（2 页）：缺失 boundary-2、损坏 boundary-2、合法部分回执与损坏部分回执 ---
    many_dir = tmp_path / "multi"
    many_dir.mkdir()
    other2, repo2, full2 = prepare(exe, many_dir, 1)
    incoming(other2, 1, 1)
    _, opts2 = integrate(exe, repo2, many_dir)
    old = full2 / "next"
    payload(packet(exe, repo2, old, *opts2))
    finish_pages(exe, repo2, old)
    prev_file = old / "reports" / "boundary.json"
    prev = read(prev_file)
    findings = [
        dict(id=f"r2-boundary-f{i}", priority=2, path="src/new0.py", line=1, trigger="触发", impact="后果", evidence="src/new0.py:1 " + "x" * 70000)
        for i in (1, 2)
    ]
    prev["findings"] = findings
    save(prev_file, prev)
    adjudicate(exe, repo2, old)
    payload(verify(exe, repo2, old))
    consolidate(repo2)
    assert payload(complete(exe, repo2))["completed"]

    incoming(other2, 1, 1, suffix="fix")
    _, opts2 = integrate(exe, repo2, many_dir)
    multi = old / "next"
    payload(packet(exe, repo2, multi, *opts2))
    save(multi / "reports" / "r1.json", answer(read(multi / "shard-r1.json")))
    assert payload(stage(exe, repo2, multi))["result"]["pages"] == 2
    payload(packet(exe, repo2, multi, *opts2))

    page2 = multi / "boundary-2.json"
    orig_page2 = page2.read_bytes()
    page2.unlink()
    missing_p2 = packet(exe, repo2, multi, *opts2)
    assert missing_p2.returncode
    err2 = error_of(missing_p2)
    assert err2["error"] == "invalid_delivery"
    assert "无法读取记录: boundary-2.json" in err2["message"]
    assert "--stage boundary" in err2["message"]

    save(page2, {})
    corrupt_p2 = packet(exe, repo2, multi, *opts2)
    assert corrupt_p2.returncode and "分页输入失效" in corrupt_p2.stderr and "--stage boundary" in corrupt_p2.stderr
    page2.write_bytes(orig_page2)
    payload(packet(exe, repo2, multi, *opts2))

    # 仅提交合法第 1 页部分回执须接受；损坏第 1 页部分回执须拒绝。
    page1_packet = read(multi / "boundary-1.json")
    expected1 = [dict(id=item["id"], state="resolved", evidence="src/newfix0.py:1") for item in page1_packet["assigned_previous_findings"]]
    part1 = multi / "reports" / "boundary-1.json"
    valid_part1 = dict(respond(page1_packet), page_index=1, previous_findings=expected1)
    save(part1, valid_part1)
    payload(packet(exe, repo2, multi, *opts2))
    save(part1, {})
    assert packet(exe, repo2, multi, *opts2).returncode
    save(part1, valid_part1)
    payload(packet(exe, repo2, multi, *opts2))


def test_hub_wait_and_prewrite_invalidation_on_skip_and_switch_isolate(python_exe, tmp_path, monkeypatch):
    """skip 锁内对齐与返回前终检，以及 preservation.isolate 首次落盘前终检拦截。"""
    exe = python_exe

    # --- 1. skip：稳定放行、锁等待 clear 漂移拒绝、返回前原件漂移拒绝 ---
    skip_dir = tmp_path / "skip_case"
    skip_dir.mkdir()
    repo, _, full = reviewed(exe, skip_dir)
    skip_root = full / "next"
    assert payload(packet(exe, repo, skip_root))["result"]["skip_review"] is True
    assert not skip_root.exists()

    clear_file = clear_commits.state_file(repo)
    orig_clear = clear_file.read_bytes()
    parent_commit = git(repo, "rev-parse", "HEAD~1").stdout.strip()
    assert parent_commit != clear_commits.load(repo, "code_review")

    entered = False

    @contextmanager
    def mutate_clear_in_lock(folder, *, readonly=False):
        nonlocal entered
        with transaction(folder, readonly=readonly) as state:
            if not entered:
                entered = True
                _write_clear_state(repo, {"code_review": parent_commit})
            yield state

    with monkeypatch.context() as patch:
        patch.setattr(store, "transaction", mutate_clear_in_lock)
        assert packet(exe, repo, skip_root).returncode and entered and not skip_root.exists()
    clear_file.write_bytes(orig_clear)
    assert payload(packet(exe, repo, skip_root))["result"]["skip_review"] is True

    parent_receipt = full / "reports" / "r1.json"
    orig_receipt, orig_receipt_st = parent_receipt.read_bytes(), parent_receipt.stat()
    orig_skip_verify = local_context.verify_originals
    late_fired = False

    def tamper_before_skip_return(*args, **kwargs):
        nonlocal late_fired
        if not late_fired:
            late_fired = True
            save(parent_receipt, {})
        return orig_skip_verify(*args, **kwargs)

    with monkeypatch.context() as patch:
        patch.setattr(local_context, "verify_originals", tamper_before_skip_return)
        assert packet(exe, repo, skip_root).returncode and late_fired and not skip_root.exists()
    _restore_file(parent_receipt, orig_receipt, orig_receipt_st)
    assert payload(packet(exe, repo, skip_root))["result"]["skip_review"] is True

    # --- 2. preservation.isolate：Pass B 完成后首次写入前改 before.log 必须零写入拦截 ---
    iso_dir = tmp_path / "iso_case"
    iso_dir.mkdir()
    iso_repo, iso_run, archive, before, log = _prepare_pre_switch(exe, iso_dir)
    orig_log = log.read_bytes()
    orig_iso_verify = preservation.verify_originals
    iso_fired = False

    def tamper_before_isolate_write(*args, **kwargs):
        nonlocal iso_fired
        if not iso_fired:
            iso_fired = True
            log.write_bytes(b"isolate-late-tamper")
        return orig_iso_verify(*args, **kwargs)

    with monkeypatch.context() as patch:
        patch.setattr(preservation, "verify_originals", tamper_before_isolate_write)
        denied = packet(exe, iso_repo, iso_run, "--force")
    assert iso_fired and denied.returncode
    assert "复现日志缺失或变化" in denied.stderr and "before.log" in denied.stderr
    assert not (iso_run.parent / ".review-switch.json").exists()
    assert not archive.exists()
    assert files(iso_run) == before

    log.write_bytes(orig_log)
    payload(packet(exe, iso_repo, iso_run, "--force"))
    assert archive.is_dir() and files(archive) == before


def test_verify_chain_two_pass_and_originals_on_switched_repair_chain(python_exe, tmp_path):
    """共享两轮只读接口在含未裁定保全末层的切换链上校验 UNSET/None、活态 clear 与提交前原件。"""
    exe = python_exe
    repo, run, ledger, archive, _, _, _, head, _ = switch_bound_repair(exe, tmp_path, True)
    finish(exe, repo, run, finding=False)

    plan = read(run / "plan.json")
    left = plan["left"]
    data = read(ledger / "delivery.json")
    ptr = history.instance_pointer(repo, data)
    assert ptr is not None
    assert (archive / "repair" / "repair" / "repair" / "plan.json").is_file()
    assert not (archive / "repair" / "repair" / "repair" / "adjudications.json").exists()

    seen: list[replay.LayerOutcome] = []
    outcome = replay.verify_chain_two_pass(
        repo,
        run,
        left=left,
        head=head,
        expected_pointer=ptr,
        aggregate_leaf=True,
        layer_hook=seen.append,
    )
    assert isinstance(outcome, replay.TwoPassChainOutcome)
    assert len(seen) == 1 and seen[0].root == run
    assert outcome.leaf_dir == run
    assert outcome.pointer == ptr
    assert outcome.delivery == plan["delivery"]
    assert outcome.pass_b.layers[0].record["plan_sha256"] == plan["plan_sha256"]
    assert outcome.pass_b.expected_parent == plan["parent"]
    assert outcome.pending_summary is None
    assert not hasattr(outcome, "session") and not hasattr(outcome, "session_b")
    replay.verify_chain_originals(repo, outcome)

    # 显式 expected_pointer=None 要求指针不存在，不能等同于 UNSET。
    with pytest.raises(MDFError):
        replay.verify_chain_two_pass(repo, run, left=left, head=head, expected_pointer=None)
    unset_outcome = replay.verify_chain_two_pass(repo, run, left=left, head=head, expected_pointer=replay.UNSET)
    assert unset_outcome.pointer == ptr

    # before_pass_b 期间改 code_review clear 须拒绝；仅改兄弟键 verify_smoke 须通过。
    clear_file = clear_commits.state_file(repo)
    orig_clear = clear_file.read_bytes()
    old_clear = clear_commits.load(repo, "code_review")
    assert old_clear and old_clear != head

    with pytest.raises(MDFError):
        replay.verify_chain_two_pass(
            repo, run, left=left, head=head, expected_pointer=ptr,
            before_pass_b=lambda: _write_clear_state(repo, {"code_review": head}),
        )
    clear_file.write_bytes(orig_clear)

    sibling_ok = replay.verify_chain_two_pass(
        repo, run, left=left, head=head, expected_pointer=ptr,
        before_pass_b=lambda: _write_clear_state(repo, {"code_review": old_clear, "verify_smoke": head}),
    )
    assert sibling_ok.leaf_dir == run
    clear_file.write_bytes(orig_clear)

    # Pass B 后 verify_chain_originals 校验 code_review clear、兄弟键容忍与 before.log。
    _write_clear_state(repo, {"code_review": head})
    with pytest.raises(MDFError):
        replay.verify_chain_originals(repo, outcome)
    _write_clear_state(repo, {"code_review": old_clear, "verify_smoke": head})
    replay.verify_chain_originals(repo, outcome)
    clear_file.write_bytes(orig_clear)

    log = tmp_path / "before.log"
    orig_log = log.read_bytes()
    log.write_bytes(b"post-b-log-drift")
    with pytest.raises(MDFError, match="复现日志缺失或变化"):
        replay.verify_chain_originals(repo, outcome)
    log.write_bytes(orig_log)
    replay.verify_chain_originals(repo, outcome)


def test_boundary_independent_parent_confirmation_single_drift_and_two_layer_chain(python_exe, tmp_path, monkeypatch):
    """未切换 --stage boundary 独立二次验父：单层拦截父 shard 原位篡改且零写入，双层连续 Record 合法合流不误拒。"""
    exe = python_exe

    # --- 1. 单页合流：在最外层 attempt.authorize 入口原位改坏 full/shard-r1.json，须拒绝且不写 boundary 或 pending ---
    one_dir = tmp_path / "single"
    one_dir.mkdir()
    other, repo, full = prepare(exe, one_dir, 1)
    incoming(other, 1, 1)
    _, opts = integrate(exe, repo, one_dir)
    run = full / "next"
    payload(packet(exe, repo, run, *opts))
    save(run / "reports" / "r1.json", answer(read(run / "shard-r1.json")))

    pending_path = target_integration.state_path(repo, "feature/service-health")
    before_pending, before_pending_st = pending_path.read_bytes(), pending_path.lstat()
    parent_shard = full / "shard-r1.json"
    orig_shard, orig_shard_st = parent_shard.read_bytes(), parent_shard.lstat()
    orig_authorize = attempt.authorize
    fired = False

    def tamper_parent_shard_at_authorize(*args, **kwargs):
        nonlocal fired
        if not fired:
            fired = True
            parent_shard.write_bytes(b"{}")
        return orig_authorize(*args, **kwargs)

    try:
        with monkeypatch.context() as patch:
            patch.setattr(attempt, "authorize", tamper_parent_shard_at_authorize)
            denied = stage(exe, repo, run)
        assert fired and denied.returncode != 0
        err = error_of(denied)
        assert err["error"] == "invalid_review_report"
        assert "分片输入被修改" in err["message"]
        assert not (run / "boundary-packet.json").exists()
        assert pending_path.read_bytes() == before_pending
        assert pending_path.lstat().st_ino == before_pending_st.st_ino
    finally:
        _restore_file(parent_shard, orig_shard, orig_shard_st)

    staged = payload(stage(exe, repo, run))["result"]
    assert staged["boundary_required"] is True and staged["pages"] == 1

    # --- 2. 合法两层链（full -> Q=full/next -> Q/next）：无注入执行 --stage boundary 必须通过 ---
    two_dir = tmp_path / "double"
    two_dir.mkdir()
    repo2, ledger2, full2 = reviewed(exe, two_dir)
    (repo2 / "src/own.py").write_text("second-round\n", encoding="utf-8")
    commit(repo2)
    q_dir = full2 / "next"
    payload(packet(exe, repo2, q_dir))
    finish(exe, repo2, q_dir)
    assert payload(record(exe, repo2, q_dir))["result"]["recorded"]

    origin2 = two_dir / "repo"
    prepare_materials(exe, repo2, ledger2)
    payload(mdf(exe, "consolidate", "--repo", str(repo2)))
    git(origin2, "checkout", "-q", "develop")
    (origin2 / "AGENTS.md").write_text((origin2 / "AGENTS.md").read_text(encoding="utf-8") + "\n# auth note\n", encoding="utf-8")
    commit(origin2, "docs: authorize note")
    git(origin2, "checkout", "-q", "master")
    _, opts2 = integrate_recheck(exe, repo2, two_dir)
    run2 = q_dir / "next"
    payload(packet(exe, repo2, run2, *opts2))
    save(run2 / "reports" / "r1.json", answer(read(run2 / "shard-r1.json")))
    staged2 = payload(stage(exe, repo2, run2))["result"]
    assert staged2["boundary_required"] is False
    assert payload(packet(exe, repo2, run2, "--stage", "verify"))["result"]["valid"]


def test_bound_redispatch_validates_observed_revision_and_interrupted_append(python_exe, tmp_path):
    from support_review import submit_verdict

    other, repo, full = prepare(python_exe, tmp_path, 1)
    incoming(other, 1, 1, suffix="0")
    _, opts = integrate(python_exe, repo, tmp_path)
    run = full / "next"
    payload(packet(python_exe, repo, run, *opts))
    finish_pages(python_exe, repo, run, finding=True)
    pending = target_integration.state_path(repo, "feature/service-health")
    verdict = run / "adjudications.json"
    original, state = verdict.read_bytes(), pending.read_bytes()
    changed = read(verdict)
    changed["revisions"][0]["request"]["basis"] = "改写已观察的依据"
    save(verdict, changed)
    before, stamp = files(run), pending.stat()
    denied = packet(python_exe, repo, run, *opts)
    assert denied.returncode and "已观察裁定前缀变化" in denied.stderr
    assert files(run) == before and pending.read_bytes() == state
    assert (pending.stat().st_ino, pending.stat().st_mtime_ns) == (stamp.st_ino, stamp.st_mtime_ns)

    verdict.write_bytes(original)
    row = read(verdict)["revisions"][0]
    request = dict(row["request"], previous_sha256=row["sha256"], basis="复核可选诊断路径")
    request["adjudications"][0]["reason"] = "该路径仅影响诊断展示，主流程仍能完成"
    payload(submit_verdict(python_exe, repo, run, request))
    pending.write_bytes(state)  # 模拟写完裁定、尚未更新 observed 时中断。
    before, stamp = files(run), pending.stat()
    payload(packet(python_exe, repo, run, *opts))
    assert files(run) == before and pending.read_bytes() == state
    assert (pending.stat().st_ino, pending.stat().st_mtime_ns) == (stamp.st_ino, stamp.st_mtime_ns)


def test_bound_integration_repair_redispatch_preserves_observed_and_pending_inode(python_exe, tmp_path):
    """已绑定合流 repair 重派：保留未交与首次交卷合法路径，拒绝已观察回执/裁定/verification 丢失且不写 pending。"""
    exe = python_exe
    other, repo, full = prepare(exe, tmp_path, 1)
    incoming(other, 1, 1, suffix="0")
    _, opts = integrate(exe, repo, tmp_path)
    run = full / "next"
    payload(packet(exe, repo, run, *opts))
    finish_pages(exe, repo, run, finding=True)

    pending_path = target_integration.state_path(repo, "feature/service-health")

    def pending_meta() -> tuple[bytes, int, int]:
        st = pending_path.lstat()
        return pending_path.read_bytes(), st.st_ino, st.st_mtime_ns

    # 1. owner 上已观察的 adjudications.json 丢失须拒绝，且 pending 内容/inode/mtime 均不变。
    owner_meta = pending_meta()
    verdict_file = run / "adjudications.json"
    verdict_backup = tmp_path / "owner-adjudications.backup.json"
    verdict_file.rename(verdict_backup)
    denied_adj = packet(exe, repo, run, *opts)
    assert denied_adj.returncode != 0 and "已观察裁定缺失" in denied_adj.stderr
    assert pending_meta() == owner_meta
    verdict_backup.rename(verdict_file)
    payload(packet(exe, repo, run, *opts))
    assert pending_meta() == owner_meta

    # 2. 发布无 2B 的合流 repair：未交槽位与首次交卷重派均合法且不改写 pending。
    old = sha(repo)
    (repo / "src/new00.py").write_text("fixed\n", encoding="utf-8")
    commit(repo)
    repair_dir = run / "repair"
    repair_opts = ("--against", old, "--single-incremental")
    payload(packet(exe, repo, repair_dir, *repair_opts))
    assert not read(repair_dir / "plan.json")["plan"]["boundaries"]

    before_submit_meta = pending_meta()
    payload(packet(exe, repo, repair_dir, *repair_opts))
    assert pending_meta() == before_submit_meta

    r1_path = repair_dir / "reports" / "r1.json"
    save(r1_path, answer(read(repair_dir / "shard-r1.json")))
    payload(packet(exe, repo, repair_dir, *repair_opts))
    assert pending_meta() == before_submit_meta

    # 3. 执行 --stage boundary 后 repair/reports/r1.json 进入 observed；稳定重派与移走拒绝/恢复重试均须保 pending 原样。
    staged = payload(stage(exe, repo, repair_dir))["result"]
    assert staged["boundary_required"] is False
    assert "repair/reports/r1.json" in read(pending_path)["observed"]
    observed_meta = pending_meta()

    payload(packet(exe, repo, repair_dir, *repair_opts))
    assert pending_meta() == observed_meta

    r1_backup = tmp_path / "repair-r1.backup.json"
    r1_path.rename(r1_backup)
    denied_r1 = packet(exe, repo, repair_dir, *repair_opts)
    assert denied_r1.returncode != 0
    assert error_of(denied_r1)["error"] == "invalid_review_report"
    assert "已观察回执缺失" in denied_r1.stderr
    assert pending_meta() == observed_meta

    r1_backup.rename(r1_path)
    payload(packet(exe, repo, repair_dir, *repair_opts))
    assert pending_meta() == observed_meta

    # 4. --stage verify 后 owner/verification.json 进入 observed；移走须拒绝，恢复重试通过且 pending 不变。
    payload(verify(exe, repo, run))
    assert "verification.json" in read(pending_path)["observed"]
    verified_meta = pending_meta()
    verif_path = run / "verification.json"
    verif_backup = tmp_path / "owner-verification.backup.json"
    verif_path.rename(verif_backup)
    denied_verif = packet(exe, repo, repair_dir, *repair_opts)
    assert denied_verif.returncode != 0 and "已观察验收记录缺失" in denied_verif.stderr
    assert pending_meta() == verified_meta
    verif_backup.rename(verif_path)
    payload(packet(exe, repo, repair_dir, *repair_opts))
    assert pending_meta() == verified_meta


def test_parent_verification_and_design_originals_enter_final_check(python_exe, tmp_path, monkeypatch):
    """已验父轮 verification.json 与已绑定 design 原件进入 A/B 登记与终检，且空 verification 结构化拒绝。"""
    exe = python_exe
    repo, ledger, full, rule = with_rules(exe, tmp_path, ["design"], "./.agents/design.md")
    root, _ = dispatch(exe, repo, full)
    payload(packet(exe, repo, root, "--stage", "recheck"))
    left = sha(repo)
    rule.write_text("# 新标题\n", encoding="utf-8")
    note(repo, ledger)
    sign(exe, repo, ledger, left, tmp_path)
    prepare_materials(exe, repo, ledger)
    payload(mdf(exe, "consolidate", "--repo", str(repo)))
    advance_target(tmp_path / "repo", "one")
    _, opts = integrate_recheck(exe, repo, tmp_path)
    run = root / "next"
    payload(packet(exe, repo, run, *opts))
    finish(exe, repo, run)
    start = sha(repo)
    rule.write_text("# 另一标题\n", encoding="utf-8")
    commit(repo)
    tail_statement = sign(exe, repo, ledger, start, tmp_path)
    payload(packet(exe, repo, run, "--stage", "verify"))
    payload(mdf(exe, "consolidate", "--repo", str(repo), "--incremental"))
    assert payload(complete(exe, repo))["completed"]
    advance_target(tmp_path / "repo", "two")
    _, opts2 = integrate_recheck(exe, repo, tmp_path)
    run2 = run / "next"
    payload(packet(exe, repo, run2, *opts2))

    verif_path = run / "verification.json"
    audit_path = Path(read(tail_statement)["audit"])
    orig_verif, orig_verif_st = verif_path.read_bytes(), verif_path.lstat()
    orig_audit, orig_audit_st = audit_path.read_bytes(), audit_path.lstat()
    orig_stmt, orig_stmt_st = tail_statement.read_bytes(), tail_statement.lstat()
    initial_run2 = files(run2)

    def inject_and_check(target_attr: str, target_file: Path, orig_bytes: bytes, orig_st: os.stat_result, expected_msg: str):
        orig_fn = getattr(replay, target_attr)
        fired = False

        def wrapped(*args, **kwargs):
            nonlocal fired
            if not fired:
                fired = True
                target_file.write_bytes(b"{}")
            return orig_fn(*args, **kwargs)

        try:
            with monkeypatch.context() as patch:
                patch.setattr(replay, target_attr, wrapped)
                denied = packet(exe, repo, run2, *opts2)
            assert fired and denied.returncode != 0
            err = error_of(denied)
            assert err["error"] == "invalid_review_report"
            assert expected_msg in err["message"]
            assert files(run2) == initial_run2
        finally:
            _restore_file(target_file, orig_bytes, orig_st)
        payload(packet(exe, repo, run2, *opts2))
        assert files(run2) == initial_run2

    # 1. Pass B 前父 verification.json 原位写成 {}：须结构化报 invalid_review_report，不得 KeyError。
    inject_and_check("reverify_redispatch", verif_path, orig_verif, orig_verif_st, "上一轮合流回执已变化")
    # 2. 终检 verify_originals 前父 verification.json 原位写成 {}：须被终检拦截。
    inject_and_check("verify_originals", verif_path, orig_verif, orig_verif_st, "上一轮合流回执已变化")
    # 3. 终检 verify_originals 前已绑定仓外 design audit 原位写成 {}：须被终检拦截。
    inject_and_check("verify_originals", audit_path, orig_audit, orig_audit_st, "须恢复仓外原件")
    # 4. 终检 verify_originals 前已绑定 design statement 原位写成 {}：须被终检拦截。
    inject_and_check("verify_originals", tail_statement, orig_stmt, orig_stmt_st, "须恢复 design 交接原件")
