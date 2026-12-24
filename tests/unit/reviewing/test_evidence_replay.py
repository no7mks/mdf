"""v3 单次观察会话、真实边义务、活态 clear 与提交前原件清单单元测试。"""
from __future__ import annotations

import hashlib
import json
import os
from pathlib import Path

import pytest

from mdf_core.foundation.errors import MDFError
from mdf_core.lifecycle.delivery_state import digest, write_json
from mdf_core.reviewing.evidence import (
    EvidenceSession,
    current_session,
    json_equal,
    pause_session,
    read_recorded_json,
    require_same_evidence,
    verify_originals,
)
from mdf_core.reviewing.evidence_verify import file_stamp, missing_for_edge
from mdf_core.workspace import clear_commits
from mdf_core.workspace.gitutil import git_common_dir
from mdf_test_support import git


def _init_repo(path: Path) -> tuple[Path, str, str]:
    repo = path / "repo"
    repo.mkdir()
    git(repo, "init", "-b", "master")
    (repo / "src").mkdir()
    (repo / "src" / "a.py").write_text("x = 1\n", encoding="utf-8")
    git(repo, "add", "src/a.py")
    git(repo, "commit", "-m", "feat: 初始提交")
    c1 = git(repo, "rev-parse", "HEAD").stdout.strip()
    (repo / "src" / "a.py").write_text("x = 2\n", encoding="utf-8")
    git(repo, "add", "src/a.py")
    git(repo, "commit", "-m", "feat: 第二次提交")
    c2 = git(repo, "rev-parse", "HEAD").stdout.strip()
    return repo, c1, c2


def _seed_layer_files(folder: Path, *, plan_sha: str = "p1", with_boundary: bool = False) -> None:
    (folder / "reports").mkdir(parents=True, exist_ok=True)
    write_json(folder / "plan.json", {"plan_sha256": plan_sha})
    write_json(folder / "shard-r1.json", {"slot_id": "r1"})
    write_json(folder / "reports" / "r1.json", {"slot_id": "r1", "findings": []})
    if with_boundary:
        write_json(folder / "boundary-packet.json", {"packet_sha256": "bp"})


def _record_layer_git_facts(session: EvidenceSession, left: str, head: str, *, need_ancestor: bool = False) -> None:
    session.tree_rlz(left, lambda: {"src/a.py": ("100644", "b1")})
    session.tree_rlz(head, lambda: {"src/a.py": ("100644", "b2")})
    session.changed_paths(left, head, lambda: {"src/a.py"})
    session.source_modules(head, lambda: (None, "modules"))
    if need_ancestor:
        session.is_ancestor(left, head, "replace", lambda: (0, ""))


def test_session_view_separation_env_and_pass_isolation(tmp_path, monkeypatch):
    repo, c1, c2 = _init_repo(tmp_path)
    calls = {"replace": 0, "no_replace": 0, "default": 0, "explicit": 0}

    with EvidenceSession(repo, phase="A", two_pass=True) as session_a:
        assert current_session(repo) is session_a
        assert session_a.commit_oid("HEAD", "replace", lambda: (calls.__setitem__("replace", calls["replace"] + 1) or c2)) == c2
        assert session_a.commit_oid("HEAD", "no-replace", lambda: (calls.__setitem__("no_replace", calls["no_replace"] + 1) or c2)) == c2
        # 同轮同视图命中缓存，不同视图严格分离。
        assert session_a.commit_oid("HEAD", "replace", lambda: (calls.__setitem__("replace", calls["replace"] + 1) or c1)) == c2
        assert calls["replace"] == 1 and calls["no_replace"] == 1

        def load_default(commits):
            calls["default"] += 1
            return {c: {"src/a.py": {"old": "0", "new": "1"}} for c in commits}

        def load_explicit(pairs):
            calls["explicit"] += 1
            return {pair.split()[0]: {"src/a.py": {"old": "2", "new": "3"}} for pair in pairs}

        d1 = session_a.diff_tree_default({c2}, load_default)
        e1 = session_a.diff_tree_explicit({f"{c2} {c1}"}, load_explicit)
        assert d1[c2]["src/a.py"]["new"] == "1"
        assert e1[c2]["src/a.py"]["new"] == "3"
        assert calls["default"] == 1 and calls["explicit"] == 1

        with pause_session():
            assert current_session(repo) is None
        assert current_session(repo) is session_a

        monkeypatch.setenv("MDF_V3_ENV_PROBE", "changed")
        assert current_session(repo) is None
        monkeypatch.delenv("MDF_V3_ENV_PROBE")
        assert current_session(repo) is session_a

    # Pass B 必须重新执行 loader，绝不复用 Pass A 会话，且发现值变化须拒绝。
    b_calls = 0
    with EvidenceSession(repo, phase="B", two_pass=True) as session_b:
        def load_b():
            nonlocal b_calls
            b_calls += 1
            return c1

        session_b.commit_oid("HEAD", "replace", load_b)
        session_b.commit_oid("HEAD", "no-replace", lambda: c2)
        session_b.diff_tree_default({c2}, load_default)
        session_b.diff_tree_explicit({f"{c2} {c1}"}, load_explicit)
    assert b_calls == 1
    with pytest.raises(MDFError):
        require_same_evidence(session_a, session_b, exact=True)


def test_json_equal_distinguishes_bool_from_int():
    assert json_equal(True, True) is True
    assert json_equal(False, False) is True
    assert json_equal(1, 1) is True
    assert json_equal(0, 0) is True
    assert json_equal(True, 1) is False
    assert json_equal(False, 0) is False
    assert json_equal({"ok": True, "n": [1, False]}, {"ok": 1, "n": [1, False]}) is False
    assert json_equal({"ok": True, "n": [1, False]}, {"ok": True, "n": [True, False]}) is False
    assert json_equal({"ok": True, "n": [1, False]}, {"ok": True, "n": [1, False]}) is True


def test_edge_obligation_rejects_unbacked_declaration(tmp_path):
    repo, c1, c2 = _init_repo(tmp_path)
    run = tmp_path / "run"
    _seed_layer_files(run, with_boundary=True)
    log_path = tmp_path / "before.log"
    log_path.write_bytes(b"fail-log")
    stop_path = tmp_path / "review-stop.json"
    write_json(stop_path, {"stopped": True})

    # 1. entry 缺 live_clear 与 git_attributes：只写 record_edge 必须被拦截。
    with EvidenceSession(repo, phase="A", two_pass=True) as s:
        s.commit_oid("HEAD", "no-replace", lambda: c2)
        s.live_clean(lambda: True)
        s.live_delivery(lambda: None)
        s.record_edge("entry", str(run), None, head=c2)
        with pytest.raises(AssertionError, match="live_clear"):
            s.assert_obligations()
        s.live_clear("code_review", lambda: None)
        with pytest.raises(AssertionError, match="git_attributes"):
            s.assert_obligations()
        s.record_git_attributes()
        s.assert_obligations()

    # 2. recovery_binding 去掉真实 log / journal_prefix / window_commits 仍调用 record_edge 须拦截。
    with EvidenceSession(repo, phase="A", two_pass=True) as s:
        s.record_edge(
            "recovery_binding",
            f"{run}:{run}",
            str(run),
            journal_path=str(tmp_path / "events.json"),
            run=str(run),
            parent_plan_sha256="p1",
            log_path=str(log_path),
            window_h=c1,
            window_r=c2,
            window_commits=((c1, c2),),
        )
        missing = missing_for_edge(s, s._edges[0])
        assert set(missing) == {"journal_prefix", "external_log", "parent_stamp", "window_commits"}
        with pytest.raises(AssertionError, match="recovery_binding"):
            s.assert_obligations()

    # 3. preserved_switch / preserved_leaf / redispatch_target 未真实读取均须拦截。
    with EvidenceSession(repo, phase="A", two_pass=True) as s:
        s.record_edge(
            "preserved_switch",
            str(run),
            str(tmp_path),
            stop_file=str(stop_path),
            tail_dir=str(run),
            chain_dirs=(str(run),),
            old_head=c1,
            new_head=c2,
        )
        assert set(missing_for_edge(s, s._edges[0])) == {
            "stop_proof", "archive_inventory", "switch_rule_diff", "preserved_chain",
        }
        with pytest.raises(AssertionError, match="preserved_switch"):
            s.assert_obligations()

    with EvidenceSession(repo, phase="A", two_pass=True) as s:
        s.record_edge("preserved_leaf", str(run), None, left=c1, head=c2, dirty=False, is_repair=False)
        assert "unadjudicated_tail" in missing_for_edge(s, s._edges[0])
        with pytest.raises(AssertionError, match="preserved_leaf"):
            s.assert_obligations()

    with EvidenceSession(repo, phase="A", two_pass=True) as s:
        s.record_edge("redispatch_target", str(run), str(tmp_path), left=c1, head=c2, dirty=False)
        assert {"existing_plan", "existing_shards", "existing_boundary_or_absent", "no_successors"} <= set(
            missing_for_edge(s, s._edges[0])
        )
        with pytest.raises(AssertionError, match="redispatch_target"):
            s.assert_obligations()


def test_dual_layer_edge_obligation_forbids_cross_node_fact_leakage(tmp_path):
    """双层反例：保留另一节点的同类事实，去掉本层真实消费仍须拒绝。"""
    repo, c1, c2 = _init_repo(tmp_path)
    (repo / "src" / "a.py").write_text("x = 3\n", encoding="utf-8")
    git(repo, "add", "src/a.py")
    git(repo, "commit", "-m", "feat: 第三次提交")
    c3 = git(repo, "rev-parse", "HEAD").stdout.strip()

    layer1 = tmp_path / "layer1"
    layer2 = layer1 / "repair"
    _seed_layer_files(layer1, plan_sha="p1", with_boundary=True)
    _seed_layer_files(layer2, plan_sha="p2", with_boundary=True)
    write_json(layer1 / "recheck.json", {"ok": True})
    write_json(layer2 / "recheck.json", {"ok": True})
    chain1 = tmp_path / "chain1.json"
    chain2 = tmp_path / "chain2.json"
    write_json(chain1, {"links": []})
    write_json(chain2, {"links": []})
    log1 = tmp_path / "log1.log"
    log2 = tmp_path / "log2.log"
    log1.write_bytes(b"one")
    log2.write_bytes(b"two")
    stop1 = tmp_path / "stop1.json"
    stop2 = tmp_path / "stop2.json"
    write_json(stop1, {"stopped": True})
    write_json(stop2, {"stopped": True})

    def populate_layer1(session: EvidenceSession) -> None:
        read_recorded_json(layer1 / "plan.json", session, consumer="full_root")
        read_recorded_json(layer1 / "shard-r1.json", session, consumer="shard_files")
        read_recorded_json(layer1 / "reports" / "r1.json", session, consumer="receipt_files")
        read_recorded_json(layer1 / "boundary-packet.json", session, consumer="recovery_binding")
        read_recorded_json(layer1 / "recheck.json", session, consumer="recheck_link")
        read_recorded_json(stop1, session, consumer="preserved_switch")
        session.record_dir_identity(layer1, consumer="full_root")
        session.record_dir_members(layer1, "shard-*.json", ["shard-r1.json"], consumer="shard_files")
        session.record_dir_members(layer1, "boundary-*.json", ["boundary-packet.json"], consumer="receipt_files")
        session.record_dir_members(layer1 / "reports", "*.json", ["r1.json"], consumer="receipt_files")
        session.record_absence("no_adjudications", str(layer1 / "adjudications.json"), consumer="full_root")
        session.record_absence("no_repair", str(layer1 / "repair"), consumer="full_root")
        session.set_chain_state(chain1, file_stamp(chain1))
        session.record_external_log(log1, hashlib.sha256(b"one").hexdigest(), parent_plan_sha256="p1", run=str(layer1))
        session.record_journal_prefix(tmp_path / "events.json", str(layer1), "p1", 1, "sha1")
        _record_layer_git_facts(session, c1, c2, need_ancestor=True)
        session.commits_between(c1, c2, lambda: [[c2, c1]])
        session.delta(c1, c2, lambda: "d12")
        session.ordinary_changes(c1, c2, lambda: [])
        session.reachable(("--no-merges", c2, f"^{c1}"), lambda: {c2})
        session.record_edge("full_root", str(layer1), None, left=c1, head=c2, dirty=False)

    # 1. repair：layer1 的 git_facts 已存在，layer2 缺自身 (c2, c3) 端点事实 -> 须拒绝。
    with EvidenceSession(repo, phase="A", two_pass=True) as s:
        populate_layer1(s)
        read_recorded_json(layer2 / "plan.json", s, consumer="repair")
        read_recorded_json(layer2 / "shard-r1.json", s, consumer="shard_files")
        read_recorded_json(layer2 / "reports" / "r1.json", s, consumer="receipt_files")
        s.record_dir_identity(layer2, consumer="repair")
        s.record_dir_members(layer2, "shard-*.json", ["shard-r1.json"], consumer="shard_files")
        s.record_dir_members(layer2, "boundary-*.json", [], consumer="receipt_files")
        s.record_dir_members(layer2 / "reports", "*.json", ["r1.json"], consumer="receipt_files")
        s.record_edge("repair", str(layer2), str(layer1), left=c2, head=c3, dirty=False)
        with pytest.raises(AssertionError, match="repair_window"):
            s.assert_obligations()

    # 2. recheck_link：chain1 已记录，layer2 缺自身 chain2 与 reachable(c2..c3) -> 须拒绝。
    with EvidenceSession(repo, phase="A", two_pass=True) as s:
        populate_layer1(s)
        read_recorded_json(layer2 / "recheck.json", s, consumer="recheck_link")
        read_recorded_json(layer2 / "reports" / "r1.json", s, consumer="recheck_link")
        s.record_dir_members(layer2 / "reports", "*.json", ["r1.json"], consumer="recheck_link")
        s.record_edge("recheck_link", str(layer2), str(layer1), chain_path=str(chain2), left=c2, checked_head=c3)
        with pytest.raises(AssertionError, match="chain_file"):
            s.assert_obligations()

    # 3. recovery_binding：layer1 绑定已记录，layer2 缺自身 journal_prefix / log2 / window_commits -> 须拒绝。
    with EvidenceSession(repo, phase="A", two_pass=True) as s:
        populate_layer1(s)
        s.record_edge(
            "recovery_binding",
            f"{layer2}:{layer2}",
            str(layer2),
            journal_path=str(tmp_path / "events.json"),
            run=str(layer2),
            parent_plan_sha256="p2",
            log_path=str(log2),
            window_h=c2,
            window_r=c3,
            window_commits=((c2, c3),),
        )
        assert set(missing_for_edge(s, s._edges[-1])) == {
            "journal_prefix", "external_log", "parent_stamp", "window_commits",
        }
        with pytest.raises(AssertionError, match="recovery_binding"):
            s.assert_obligations()

    # 4. preserved_switch：layer1 事实完整，layer2 缺自身 tail_dir/no_repair 与 stop2 -> 须拒绝。
    with EvidenceSession(repo, phase="A", two_pass=True) as s:
        populate_layer1(s)
        s.record_edge(
            "preserved_switch",
            str(layer2),
            str(layer1),
            stop_file=str(stop2),
            tail_dir=str(layer2),
            chain_dirs=(str(layer2),),
            old_head=c2,
            new_head=c3,
        )
        assert "preserved_chain" in missing_for_edge(s, s._edges[-1])
        with pytest.raises(AssertionError, match="preserved_switch"):
            s.assert_obligations()


def test_same_name_journal_prefix_and_external_log_isolation(tmp_path, monkeypatch):
    """同名目录新旧两条补审绑定（before.log 与 second.log）按前缀独立校验，合法后缀不误拒。"""
    repo, _, c2 = _init_repo(tmp_path)
    jpath = tmp_path / "events.json"
    before_log = tmp_path / "before.log"
    second_log = tmp_path / "second.log"
    before_log.write_bytes(b"old-repro-log")
    second_log.write_bytes(b"new-repro-log")
    run_str = str(tmp_path / "full" / "next")

    events = [
        {"key": "old-bind", "run": run_str, "event": {"action": "bind", "plan": "old"}},
        {"key": "new-bind", "run": run_str, "event": {"action": "bind", "plan": "new"}},
    ]
    write_json(jpath, {"events": events, "sha256": digest(events)})

    with EvidenceSession(repo, phase="B", two_pass=True) as session_b:
        session_b.record_external_log(
            before_log, hashlib.sha256(b"old-repro-log").hexdigest(), parent_plan_sha256="old_plan", run=run_str
        )
        session_b.record_external_log(
            second_log, hashlib.sha256(b"new-repro-log").hexdigest(), parent_plan_sha256="new_plan", run=run_str
        )
        session_b.record_journal_prefix(jpath, run_str, "old_plan", 1, digest(events[:1]))
        session_b.record_journal_prefix(jpath, run_str, "new_plan", 2, digest(events[:2]))
        originals = session_b.export_originals(head=c2, delivery=None)

    from mdf_core.reviewing import recovery
    load = recovery.load
    reads = []

    def observe(path):
        reads.append(path)
        return load(path)

    monkeypatch.setattr(recovery, "load", observe)
    verify_originals(repo, originals, require_clean=True)
    assert reads == [jpath]

    # 合法追加后缀事件（前缀不变）必须通过。
    with_suffix = [*events, {"key": "later", "event": {"action": "open"}}]
    write_json(jpath, {"events": with_suffix, "sha256": digest(with_suffix)})
    verify_originals(repo, originals, require_clean=True)
    assert reads == [jpath, jpath]

    # 篡改前缀必须拒绝。
    tampered = [{"key": "old-bind", "run": run_str, "event": {"action": "bind", "plan": "mutated"}}, *with_suffix[1:]]
    write_json(jpath, {"events": tampered, "sha256": digest(tampered)})
    with pytest.raises(MDFError, match="补审绑定变化"):
        verify_originals(repo, originals, require_clean=True)
    write_json(jpath, {"events": with_suffix, "sha256": digest(with_suffix)})

    # 分别篡改 before.log 与 second.log 均须拒绝，恢复后通过。
    before_log.write_bytes(b"corrupted-old")
    with pytest.raises(MDFError, match="复现日志缺失或变化"):
        verify_originals(repo, originals, require_clean=True)
    before_log.write_bytes(b"old-repro-log")

    second_log.write_bytes(b"corrupted-new")
    with pytest.raises(MDFError, match="复现日志缺失或变化"):
        verify_originals(repo, originals, require_clean=True)
    second_log.write_bytes(b"new-repro-log")
    verify_originals(repo, originals, require_clean=True)


def test_live_clear_comparison_precommit_and_sibling_key_tolerance(tmp_path):
    repo, c1, c2 = _init_repo(tmp_path)
    state_file = clear_commits.state_file(repo)

    def write_clear(mapping: dict[str, str]) -> None:
        state_file.parent.mkdir(parents=True, exist_ok=True)
        state_file.write_text(json.dumps(mapping), encoding="utf-8")

    # 1. None -> c1 漂移须被 A/B 比较拦截。
    with EvidenceSession(repo, phase="A", two_pass=True) as sa:
        assert sa.live_clear("code_review", lambda: clear_commits.load(repo, "code_review")) is None
    write_clear({"code_review": c1})
    with EvidenceSession(repo, phase="B", two_pass=True) as sb:
        assert sb.live_clear("code_review", lambda: clear_commits.load(repo, "code_review")) == c1
    with pytest.raises(MDFError):
        require_same_evidence(sa, sb, exact=True)

    # 2. c1 -> c2 与 c1 -> None 须拦截；兄弟键 verify_smoke 改动须放行。
    with EvidenceSession(repo, phase="A", two_pass=True) as sa:
        assert sa.live_clear("code_review", lambda: clear_commits.load(repo, "code_review")) == c1
    write_clear({"code_review": c1, "verify_smoke": c2})
    with EvidenceSession(repo, phase="B", two_pass=True) as sb:
        assert sb.live_clear("code_review", lambda: clear_commits.load(repo, "code_review")) == c1
        originals = sb.export_originals(head=c2, delivery=None)
    require_same_evidence(sa, sb, exact=True)
    verify_originals(repo, originals, require_clean=True)

    write_clear({"code_review": c2, "verify_smoke": c2})
    with EvidenceSession(repo, phase="B", two_pass=True) as sb2:
        assert sb2.live_clear("code_review", lambda: clear_commits.load(repo, "code_review")) == c2
    with pytest.raises(MDFError):
        require_same_evidence(sa, sb2, exact=True)
    with pytest.raises(MDFError):
        verify_originals(repo, originals, require_clean=True)

    write_clear({"verify_smoke": c1})
    with EvidenceSession(repo, phase="B", two_pass=True) as sb3:
        assert sb3.live_clear("code_review", lambda: clear_commits.load(repo, "code_review")) is None
    with pytest.raises(MDFError):
        require_same_evidence(sa, sb3, exact=True)
    with pytest.raises(MDFError):
        verify_originals(repo, originals, require_clean=True)

    # 恢复 code_review=c1（兄弟键仍不同）后提交前复核通过。
    write_clear({"code_review": c1, "verify_smoke": c1})
    verify_originals(repo, originals, require_clean=True)


def test_verify_originals_pointer_absence_pending_summary_and_log_priority(tmp_path):
    repo, _, c2 = _init_repo(tmp_path)
    run = tmp_path / "run"
    _seed_layer_files(run, plan_sha="p1")
    reports = run / "reports"
    summary_path = reports / "boundary.json"
    ptr = git_common_dir(repo) / "mdf" / "review-runs" / "absent.json"
    log_path = tmp_path / "before.log"
    log_path.write_bytes(b"orig-log")
    sealed_body = {"executed": True, "checks": [], "findings": [], "packet_sha256": "abc"}

    with EvidenceSession(repo, phase="B", two_pass=True) as sb:
        read_recorded_json(run / "plan.json", sb, consumer="plan_file")
        read_recorded_json(run / "shard-r1.json", sb, consumer="shard_files")
        read_recorded_json(reports / "r1.json", sb, consumer="receipt_files")
        sb.record_dir_identity(run, consumer="plan_file")
        sb.record_dir_members(reports, "*.json", ["r1.json"], consumer="receipt_files")
        sb.record_absence("file_absent", str(summary_path), consumer="receipt_files")
        sb.set_pointer_state(ptr, None)
        sb.record_external_log(log_path, hashlib.sha256(b"orig-log").hexdigest(), parent_plan_sha256="p1", run=str(run))
        originals = sb.export_originals(head=c2, delivery=None)

    verify_originals(repo, originals, pending_summary=(summary_path, sealed_body), summary_written=False)

    # 1. 原先不存在的指针若在提交前被并发创建，必须拒绝。
    write_json(ptr, {"head": c2})
    with pytest.raises(MDFError):
        verify_originals(repo, originals, pending_summary=(summary_path, sealed_body), summary_written=False)
    ptr.unlink()

    # 2. 并发赢家抢先落盘 reports/boundary.json：summary_written=False 须拒绝覆盖赢家。
    orig_reports_st = reports.lstat()
    write_json(summary_path, sealed_body)
    with pytest.raises(MDFError):
        verify_originals(repo, originals, pending_summary=(summary_path, sealed_body), summary_written=False)
    # 写入自身精确 sealed_body 后 summary_written=True 通过；若含 1 vs True 篡改须拒绝。
    verify_originals(repo, originals, pending_summary=(summary_path, sealed_body), summary_written=True)
    write_json(summary_path, {**sealed_body, "executed": 1})
    with pytest.raises(MDFError):
        verify_originals(repo, originals, pending_summary=(summary_path, sealed_body), summary_written=True)
    summary_path.unlink()
    os.utime(reports, ns=(orig_reports_st.st_atime_ns, orig_reports_st.st_mtime_ns))

    # 3. 双异常顺序：before.log 与 shard-r1.json 同时损坏，须先报复现日志。
    shard_path = run / "shard-r1.json"
    orig_shard = shard_path.read_bytes()
    orig_shard_st = shard_path.lstat()
    log_path.write_bytes(b"bad-log")
    shard_path.write_bytes(b'{"slot_id": "tampered"}')
    with pytest.raises(MDFError, match="复现日志缺失或变化"):
        verify_originals(repo, originals, require_clean=True)
    log_path.write_bytes(b"orig-log")
    shard_path.write_bytes(orig_shard)
    os.utime(shard_path, ns=(orig_shard_st.st_atime_ns, orig_shard_st.st_mtime_ns))
    assert shard_path.lstat().st_ino == orig_shard_st.st_ino
    assert shard_path.lstat().st_mtime_ns == orig_shard_st.st_mtime_ns

    # 4. require_clean=False 允许 dirty 工作区，但修改 shard 原件仍须拒绝。
    (repo / "src" / "a.py").write_text("dirty = True\n", encoding="utf-8")
    with pytest.raises(MDFError):
        verify_originals(repo, originals, require_clean=True)
    verify_originals(repo, originals, require_clean=False)
    shard_path.write_bytes(b'{"slot_id": "tampered"}')
    with pytest.raises(MDFError):
        verify_originals(repo, originals, require_clean=False)


@pytest.mark.parametrize("parent_name,proof_name", [("aaa_parent", "zzz_proof"), ("zzz_parent", "aaa_proof")])
def test_verify_originals_preserves_business_order_proof_and_parent_errors(tmp_path, parent_name, proof_name):
    """终检按 Pass B 业务消费顺序复核受约束材料，不受目录字典序影响。"""
    from mdf_core.reviewing.history import receipt_digest

    repo, c1, c2 = _init_repo(tmp_path)
    parent_dir = tmp_path / parent_name
    _seed_layer_files(parent_dir, plan_sha="p-parent")
    proof_dir = tmp_path / proof_name
    proof_dir.mkdir(parents=True, exist_ok=True)
    proof_file = proof_dir / f"{c2}.json"
    proof_body = {"head": c2, "strict_ok": True}
    write_json(proof_file, proof_body)
    proof_sha = digest(proof_body)
    expected_checksum, expected_last, _ = receipt_digest(parent_dir)

    # 模拟 Pass B 真实业务顺序：先验 material_proof，再验父轮 receipt_digest。
    with EvidenceSession(repo, phase="B", two_pass=True) as sb:
        read_recorded_json(proof_file, sb, consumer="material_proof")
        sb.record_material_proof(
            proof_file,
            proof_sha,
            left=c1,
            head=c2,
            commit=c2,
            missing_next_action="合回后缺历史证明只允许恢复原冻结范围的真实证据",
            stamp=sb._files[str(proof_file)],
        )
        read_recorded_json(parent_dir / "reports" / "r1.json", sb, consumer="receipt_files")
        sb.record_receipt_check(
            parent_dir,
            expected_last=str(expected_last),
            expected_sha256=expected_checksum,
            message="Recheck 回执已变化",
            consumer="recheck_link",
        )
        originals = sb.export_originals(head=c2, delivery=None)

    verify_originals(repo, originals, require_clean=True)

    # 1. merge-final 双异常（父 r1 与 proof 同时缺失）：无论目录字典序如何，须先报 missing_proof 及完整 details。
    backup_dir = tmp_path / "_backup"
    backup_dir.mkdir()
    r1_file = parent_dir / "reports" / "r1.json"
    r1_backup = backup_dir / "r1.json"
    proof_backup = backup_dir / "proof.json"
    orig_r1_st = r1_file.lstat()
    orig_proof_st = proof_file.lstat()
    r1_file.rename(r1_backup)
    proof_file.rename(proof_backup)
    with pytest.raises(MDFError) as exc_info:
        verify_originals(repo, originals, require_clean=True)
    assert exc_info.value.code == "invalid_review_report"
    assert exc_info.value.details == {
        "left": c1,
        "head": c2,
        "commit": c2,
        "path": None,
        "missing_receipt": None,
        "reason": "missing_proof",
        "next_action": "合回后缺历史证明只允许恢复原冻结范围的真实证据",
    }

    # 2. proof-final 单缺失：保留同样结构化 missing_proof（按原 inode/mode/时间恢复 r1）。
    r1_backup.rename(r1_file)
    restored_r1 = r1_file.lstat()
    assert (restored_r1.st_ino, restored_r1.st_mode, restored_r1.st_mtime_ns) == (
        orig_r1_st.st_ino, orig_r1_st.st_mode, orig_r1_st.st_mtime_ns,
    )
    with pytest.raises(MDFError) as exc_info:
        verify_originals(repo, originals, require_clean=True)
    assert exc_info.value.code == "invalid_review_report"
    assert exc_info.value.details["reason"] == "missing_proof"

    # 3. proof_digest 篡改：独立构造篡改件，不覆盖保存件；保留 proof_digest 与恢复原件指引。
    write_json(proof_file, {"head": c2, "strict_ok": False})
    with pytest.raises(MDFError) as exc_info:
        verify_originals(repo, originals, require_clean=True)
    assert exc_info.value.code == "invalid_review_report"
    assert exc_info.value.details["reason"] == "proof_digest"
    assert exc_info.value.details["commit"] == c2
    proof_backup.replace(proof_file)
    restored_proof = proof_file.lstat()
    assert (restored_proof.st_ino, restored_proof.st_mode, restored_proof.st_mtime_ns) == (
        orig_proof_st.st_ino, orig_proof_st.st_mode, orig_proof_st.st_mtime_ns,
    )

    # 4. parent-final 单坏（仅父 r1 缺失）：须报 Recheck 回执已变化而非裸 invalid_delivery。
    r1_file.rename(r1_backup)
    with pytest.raises(MDFError) as exc_info:
        verify_originals(repo, originals, require_clean=True)
    assert exc_info.value.code == "invalid_review_report"
    assert "Recheck 回执已变化" in str(exc_info.value)
    r1_backup.rename(r1_file)
    verify_originals(repo, originals, require_clean=True)


def test_stat_drifted_files_is_local_zero_read_bytes(tmp_path, monkeypatch):
    repo, _, _ = _init_repo(tmp_path)
    root = tmp_path / "root"
    child = root / "repair"
    _seed_layer_files(root, plan_sha="p1")
    _seed_layer_files(child, plan_sha="p2")

    with EvidenceSession(repo, phase="A", two_pass=True) as session:
        read_recorded_json(root / "plan.json", session, consumer="full_root")
        read_recorded_json(root / "shard-r1.json", session, consumer="shard_files")
        read_recorded_json(child / "plan.json", session, consumer="repair")

        def forbid_read_bytes(self):
            raise AssertionError("stat_drifted_files 不得执行 read_bytes")

        monkeypatch.setattr(Path, "read_bytes", forbid_read_bytes)

        # 子层 repair 修改不触发父层本地漂移，且全程零 read_bytes。
        write_json(child / "plan.json", {"plan_sha256": "p2-changed", "extra": 1})
        assert session.stat_drifted_files(root) == []

        # 本层 shard 修改被 O(1) lstat 立即检出，同样零 read_bytes。
        write_json(root / "shard-r1.json", {"slot_id": "r1", "tampered": True})
        assert session.stat_drifted_files(root) == [str(root / "shard-r1.json")]


def test_independent_evaluation_isolates_outer_session_and_single_pass_nodes(tmp_path, monkeypatch):
    """非 two_pass 会话不得跨 Evaluation 共享节点；independent=True 始终隔离外层会话与缓存。"""
    from mdf_core.reviewing import history, local_context

    repo, _, _ = _init_repo(tmp_path)
    run = tmp_path / "run"
    _seed_layer_files(run, plan_sha="p1")
    calls = 0

    def fake_verify_run(target_repo, folder, *, historical=False, aggregate=False):
        nonlocal calls
        calls += 1
        return {"plan_sha256": f"p-{calls}"}, {"decision": "pass"}

    monkeypatch.setattr(local_context, "verify_run", fake_verify_run)
    data = {"branch": "master", "slug": "demo", "start_commit": "0" * 40}
    initial = {"plan_sha256": "p1"}

    # 1. two_pass=False：不同 Evaluation 必须各自独立调用 verify_run，不共享 session._nodes。
    with EvidenceSession(repo, phase="A", two_pass=False):
        first = history.Evaluation()
        with first.reading():
            assert history.rebuild(repo, run, data, initial, "c1")[0]["plan_sha256"] == "p-1"
        second = history.Evaluation()
        with second.reading():
            assert history.rebuild(repo, run, data, initial, "c1")[0]["plan_sha256"] == "p-2"
        third = history.Evaluation()
        with third.reading(independent=True):
            assert current_session(repo) is None
            assert history.rebuild(repo, run, data, initial, "c1")[0]["plan_sha256"] == "p-3"
    assert calls == 3

    # 2. two_pass=True：同轮普通 Evaluation 复用节点，但 independent=True 必须脱离外层会话独立重读。
    with EvidenceSession(repo, phase="A", two_pass=True):
        pass_eval_1 = history.Evaluation()
        with pass_eval_1.reading():
            assert history.rebuild(repo, run, data, initial, "c1")[0]["plan_sha256"] == "p-4"
        pass_eval_2 = history.Evaluation()
        with pass_eval_2.reading():
            assert history.rebuild(repo, run, data, initial, "c1")[0]["plan_sha256"] == "p-4"
        indep = history.Evaluation()
        with indep.reading(independent=True):
            assert current_session(repo) is None
            assert history.rebuild(repo, run, data, initial, "c1")[0]["plan_sha256"] == "p-5"
    assert calls == 5


def test_verify_originals_bound_file_catches_inplace_tamper_and_missing(tmp_path):
    """bound_file 终检覆盖 verification.json 与仓外 design 原件的原位篡改和缺失，并保留原业务消息。"""
    repo, _, c2 = _init_repo(tmp_path)
    run = tmp_path / "run"
    run.mkdir()
    verif_file = run / "verification.json"
    audit_file = tmp_path / "external.audit.json"
    write_json(verif_file, {"valid": True, "receipts_sha256": "abc"})
    write_json(audit_file, {"ok": True, "mode": "against"})

    with EvidenceSession(repo, phase="B", two_pass=True) as sb:
        read_recorded_json(verif_file, sb, consumer="accepted_verification")
        vstamp = sb._files[str(verif_file)]
        sb.record_bound_file(
            verif_file, expected_sha256=vstamp[5], stamp=vstamp,
            message="上一轮合流回执已变化", consumer="accepted_verification",
        )
        read_recorded_json(audit_file, sb, consumer="design_review")
        astamp = sb._files[str(audit_file)]
        sb.record_bound_file(
            audit_file, expected_sha256=astamp[5], stamp=astamp,
            message=f"须恢复仓外原件 {audit_file}", consumer="design_review",
        )
        originals = sb.export_originals(head=c2, delivery=None)

    verify_originals(repo, originals, require_clean=True)

    # 原位改写 verification.json（不换 inode，目录 mtime 不变）必须被终检拦截。
    orig_v, orig_v_st = verif_file.read_bytes(), verif_file.lstat()
    verif_file.write_bytes(b"{}")
    with pytest.raises(MDFError, match="上一轮合流回执已变化"):
        verify_originals(repo, originals, require_clean=True)
    verif_file.write_bytes(orig_v)
    os.utime(verif_file, ns=(orig_v_st.st_atime_ns, orig_v_st.st_mtime_ns))
    verify_originals(repo, originals, require_clean=True)

    # 原位改写与移走仓外 audit 原件均须被终检拦截，同盘恢复后通过。
    orig_a, orig_a_st = audit_file.read_bytes(), audit_file.lstat()
    audit_file.write_bytes(b"{}")
    with pytest.raises(MDFError, match="须恢复仓外原件"):
        verify_originals(repo, originals, require_clean=True)
    audit_file.write_bytes(orig_a)
    os.utime(audit_file, ns=(orig_a_st.st_atime_ns, orig_a_st.st_mtime_ns))
    verify_originals(repo, originals, require_clean=True)

    backup = tmp_path / "audit.backup.json"
    audit_file.rename(backup)
    with pytest.raises(MDFError, match="须恢复仓外原件"):
        verify_originals(repo, originals, require_clean=True)
    backup.rename(audit_file)
    verify_originals(repo, originals, require_clean=True)


def test_review_environment_checks_all_contents_and_mapping_replacement(tmp_path, monkeypatch):
    from mdf_core.workspace import gitutil

    key = "MDF_REVIEW_OTHER_VALUE"
    monkeypatch.setenv(key, "first")
    with EvidenceSession(tmp_path) as session:
        reads = gitutil._current_reads()

        def check(active):
            assert current_session(tmp_path) is (session if active else None)
            assert gitutil._current_reads() is (reads if active else None)

        assert reads is not None
        check(True)
        monkeypatch.setenv(key, "other")
        check(False)
        monkeypatch.delenv(key)
        check(False)
        monkeypatch.setenv(key, "first")
        check(True)
        with monkeypatch.context() as patch:
            patch.setattr(os, "environ", os.environ.copy())
            check(True)
            os.environ[key] = "other"
            check(False)
            os.environ[key] = "first"
            check(True)
            del os.environ[key]
            check(False)
        check(True)


def test_recorded_json_hashes_the_parsed_bytes_and_reopens_each_time(tmp_path, monkeypatch):
    path = tmp_path / "plan.json"
    raw = b'{\r\n  "field": 1\r\n}\r\n'
    path.write_bytes(raw)
    opened = []
    original = Path.open

    def observe(self, *args, **kwargs):
        if self == path:
            opened.append(self)
        return original(self, *args, **kwargs)

    with EvidenceSession(tmp_path) as session:
        with monkeypatch.context() as patch:
            patch.setattr(Path, "open", observe)
            for name in ("plan_file", "receipt_files"):
                assert read_recorded_json(path, session, consumer=name) == {"field": 1}
        assert opened == [path, path]
        assert session._files[str(path)][-1] == hashlib.sha256(raw).hexdigest()
        saved = path.stat()
        path.write_bytes(raw.replace(b"1", b"2"))
        os.utime(path, ns=(saved.st_atime_ns, saved.st_mtime_ns))
        with pytest.raises(MDFError, match="观察期间内容或属性发生变化"):
            read_recorded_json(path, session, consumer="plan_file")
    with EvidenceSession(tmp_path, phase="B") as fresh:
        assert read_recorded_json(path, fresh, consumer="plan_file") == {"field": 2}


def test_merge_candidates_check_each_binding_and_expire_with_observation(tmp_path):
    from mdf_core.reviewing import history

    run = tmp_path / "merge"
    _seed_layer_files(run)
    write_json(run / "plan.json", {"head": "tip", "plan_sha256": "plan"})
    verification = run / "verification.json"
    write_json(verification, dict(plan_sha256="plan", checked_head="end", review_head="tip", receipts_sha256=history.receipt_digest(run)[0]))
    link = history._accepted_link(history.accepted(run))
    state = dict(previous_review=link)
    with EvidenceSession(tmp_path) as session:
        assert list(history._merge_chain(tmp_path, state, False)) == [("end", link)]
        for key in ("plan_sha256", "verified_sha256"):
            with pytest.raises(MDFError, match="已验合流指纹不符"):
                history._merge_chain(tmp_path, dict(previous_review=dict(link, **{key: "other"})), False)
        verification.unlink()
        with history.Evaluation().reading(independent=True), pytest.raises(MDFError, match="verification.json"):
            history._merge_chain(tmp_path, state, False)
        session.invalidate_live()
        with pytest.raises(MDFError, match="verification.json"):
            history._merge_chain(tmp_path, state, False)
