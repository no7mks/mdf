"""Record 多文件发布的崩溃恢复、并发赢家与读写一致性回归测试。"""
import json
import os
from pathlib import Path

import pytest

from mdf_core.foundation.errors import MDFError
from mdf_core.lifecycle.delivery_state import digest
from mdf_core.lifecycle.pull_finish import finish_lock
from mdf_core.reviewing import record_publish
from mdf_core.reviewing.history import instance_pointer, pointer_file
from mdf_core.reviewing.prepare import delivery_of
from mdf_core.reviewing.rechecks import chain_path, load_chain
from mdf_core.workspace import clear_commits
from mdf_test_support import git, mdf, payload
from support_delivery import commit
from support_github_flow import error_of
from support_review import adjudicate, new_id
from test_review_packets import answer, read, record, repair_chain, save, stage
from test_review_recheck import packet, sha


def _crash_after_clear_replace(monkeypatch, repo, run, python_exe):
    orig_write = clear_commits._write

    def crash(path, state):
        orig_write(path, state)
        if path == clear_commits.state_file(repo):
            raise SystemExit(9)

    with monkeypatch.context() as patch:
        patch.setattr(clear_commits, "_write", crash)
        result = record(python_exe, repo, run)
    assert result.returncode == 9


def _finish_single_layer(python_exe, repo, layer, *, with_finding=False):
    for file in layer.glob("shard-*.json"):
        pkt = read(file)
        row = answer(pkt)
        if with_finding and row["slot_id"] == "r1":
            row["findings"].append(dict(
                id=new_id(pkt), priority=2, line=1, path="src/file00.py",
                trigger="输入", impact="越界", evidence="src/file00.py:1",
            ))
        save(layer / f"reports/{row['slot_id']}.json", row)
    assert not payload(stage(python_exe, repo, layer))["result"]["boundary_required"]
    if with_finding:
        adjudicate(python_exe, repo, layer)


def test_split_after_clear_recovers_on_reader_and_idempotent_retry(python_exe, tmp_path, monkeypatch):
    repo, run, layer = repair_chain(python_exe, tmp_path, 1)
    data = delivery_of(repo)
    head = sha(repo)
    ptr_path = pointer_file(repo, data)
    jpath = record_publish.journal_path(repo)

    _crash_after_clear_replace(monkeypatch, repo, run, python_exe)

    assert read(clear_commits.state_file(repo))["code_review"] == head
    assert jpath.is_file()
    marker = Path(read(jpath)["body"]["done_marker"])
    assert marker.is_file()
    assert not ptr_path.exists()

    prepared = payload(mdf(python_exe, "review-prepare", "--repo", str(repo)))["result"]
    assert prepared["clear_commit"] == head
    assert prepared["left"] == head
    assert prepared["skip_review"] is False
    assert not jpath.exists() and not marker.exists()
    assert ptr_path.is_file()

    ptr = read(ptr_path)
    assert ptr["root"] == str(run.resolve())
    assert ptr["last"] == str(layer.resolve())
    assert ptr["head"] == head
    chain_file = chain_path(repo, data, digest(ptr))
    assert chain_file.is_file()
    chain = read(chain_file)
    assert chain["links"] == [] and chain["archived"] is False

    retried = payload(record(python_exe, repo, run))["result"]
    assert retried == {"recorded": True}
    assert read(ptr_path) == ptr
    assert clear_commits.load(repo, "code_review") == head


def test_split_after_old_chain_archive_recovers_on_direct_retry(python_exe, tmp_path, monkeypatch):
    repo, run, layer = repair_chain(python_exe, tmp_path, 0)
    assert payload(record(python_exe, repo, run))["result"] == {"recorded": True}
    data = delivery_of(repo)
    old_ptr = instance_pointer(repo, data)
    old_chain = chain_path(repo, data, digest(old_ptr))
    assert old_chain.is_file() and read(old_chain)["archived"] is False

    (repo / "src/file00.py").write_text("round2 = 1\n")
    commit(repo)
    nxt = layer / "next"
    payload(packet(python_exe, repo, nxt))
    _finish_single_layer(python_exe, repo, nxt, with_finding=True)

    tip = sha(repo)
    (repo / "src/file00.py").write_text("round2_fixed = 2\n")
    commit(repo)
    nxt_repair = nxt / "repair"
    payload(packet(python_exe, repo, nxt_repair, "--against", tip, "--single-incremental"))
    _finish_single_layer(python_exe, repo, nxt_repair, with_finding=False)

    orig_atomic = record_publish._atomic_json

    def crash_after_archive(path, value):
        orig_atomic(path, value)
        if path == old_chain:
            raise SystemExit(9)

    with monkeypatch.context() as patch:
        patch.setattr(record_publish, "_atomic_json", crash_after_archive)
        crashed = record(python_exe, repo, nxt)
    assert crashed.returncode == 9

    assert read(old_chain)["archived"] is True
    assert read(pointer_file(repo, data)) == old_ptr
    assert record_publish.journal_path(repo).is_file()

    retried = payload(record(python_exe, repo, nxt))["result"]
    assert retried == {"recorded": True}
    assert not record_publish.journal_path(repo).exists()
    fresh_ptr = instance_pointer(repo, data)
    assert fresh_ptr["root"] == str(nxt.resolve())
    assert fresh_ptr["last"] == str(nxt_repair.resolve())
    assert fresh_ptr["head"] == sha(repo)
    new_chain = chain_path(repo, data, digest(fresh_ptr))
    assert new_chain.is_file() and read(new_chain)["links"] == [] and read(new_chain)["archived"] is False


def test_split_with_tampered_evidence_refuses_reader_and_preserves_scene(python_exe, tmp_path, monkeypatch):
    repo, run, _ = repair_chain(python_exe, tmp_path, 1)
    data = delivery_of(repo)
    ptr_path = pointer_file(repo, data)
    jpath = record_publish.journal_path(repo)

    _crash_after_clear_replace(monkeypatch, repo, run, python_exe)

    receipt = run / "reports/r1.json"
    raw = receipt.read_bytes()
    stamp = receipt.stat()
    save(receipt, dict(read(receipt), packet_sha256="0" * 64))

    denied = mdf(python_exe, "review-prepare", "--repo", str(repo))
    assert denied.returncode and error_of(denied)["error"] == "invalid_review_report"
    assert jpath.is_file() and not ptr_path.exists()

    denied_retry = record(python_exe, repo, run)
    assert denied_retry.returncode and error_of(denied_retry)["error"] == "invalid_review_report"
    assert jpath.is_file() and not ptr_path.exists()

    receipt.write_bytes(raw)
    os.utime(receipt, ns=(stamp.st_atime_ns, stamp.st_mtime_ns))

    recovered = payload(record(python_exe, repo, run))["result"]
    assert recovered == {"recorded": True}
    assert not jpath.exists() and ptr_path.is_file()


def test_equal_clear_distinguishes_pre_and_post_commit_via_done_marker(python_exe, tmp_path, monkeypatch):
    repo, run, layer = repair_chain(python_exe, tmp_path, 1)
    data = delivery_of(repo)
    head = sha(repo)
    ptr_path = pointer_file(repo, data)
    jpath = record_publish.journal_path(repo)
    clear_path = clear_commits.state_file(repo)
    clear_path.parent.mkdir(parents=True, exist_ok=True)
    clear_path.write_text(json.dumps({"code_review": head}, indent=2) + "\n", encoding="utf-8")

    _crash_after_clear_replace(monkeypatch, repo, run, python_exe)
    assert jpath.is_file()
    pre_marker = Path(read(jpath)["body"]["done_marker"])
    assert not pre_marker.exists() and not ptr_path.exists()

    prepared = payload(mdf(python_exe, "review-prepare", "--repo", str(repo)))["result"]
    assert prepared["clear_commit"] == head and prepared["skip_review"] is True
    assert not jpath.exists() and not ptr_path.exists()

    orig_atomic = record_publish._atomic_json

    def crash_after_marker(path, value):
        orig_atomic(path, value)
        if path.parent.name == "review-record-done":
            raise SystemExit(9)

    with monkeypatch.context() as patch:
        patch.setattr(record_publish, "_atomic_json", crash_after_marker)
        crashed = record(python_exe, repo, run)
    assert crashed.returncode == 9
    assert jpath.is_file()
    post_marker = Path(read(jpath)["body"]["done_marker"])
    assert post_marker.is_file() and not ptr_path.exists()

    after_post = payload(mdf(python_exe, "review-prepare", "--repo", str(repo)))["result"]
    assert after_post["clear_commit"] == head and after_post["skip_review"] is False
    assert not jpath.exists() and not post_marker.exists() and ptr_path.is_file()
    assert read(ptr_path)["last"] == str(layer.resolve())
    assert payload(record(python_exe, repo, run))["result"] == {"recorded": True}


def test_concurrent_winner_with_same_target_head_is_not_treated_as_committed(python_exe, tmp_path, monkeypatch):
    repo, run, _ = repair_chain(python_exe, tmp_path, 1)
    data = delivery_of(repo)
    head = sha(repo)
    ptr_path = pointer_file(repo, data)
    jpath = record_publish.journal_path(repo)

    def crash_before_clear(*_args, **_kwargs):
        raise SystemExit(9)

    with monkeypatch.context() as patch:
        patch.setattr(clear_commits, "record", crash_before_clear)
        crashed = record(python_exe, repo, run)
    assert crashed.returncode == 9
    assert jpath.is_file()
    assert not Path(read(jpath)["body"]["done_marker"]).exists()

    clear_path = clear_commits.state_file(repo)
    clear_path.parent.mkdir(parents=True, exist_ok=True)
    clear_path.write_text(json.dumps({"code_review": head}, indent=2) + "\n", encoding="utf-8")

    denied = mdf(python_exe, "review-prepare", "--repo", str(repo))
    assert denied.returncode and error_of(denied)["error"] == "invalid_review_report"
    assert jpath.is_file() and not ptr_path.exists()
    assert read(clear_path)["code_review"] == head

    with pytest.raises(MDFError) as exc:
        instance_pointer(repo, data)
    assert exc.value.code == "invalid_review_report"
    assert not ptr_path.exists()


def test_peer_worktree_concurrent_winner_and_sibling_clear_key(python_exe, tmp_path, monkeypatch):
    repo, run, _ = repair_chain(python_exe, tmp_path, 1)
    data = delivery_of(repo)
    head = sha(repo)
    ptr_path = pointer_file(repo, data)
    jpath = record_publish.journal_path(repo)
    clear_path = clear_commits.state_file(repo)

    peer = tmp_path / "peer"
    git(repo, "worktree", "add", "-b", "feature/peer", str(peer), "develop")
    (peer / "src/peer.py").write_text("peer = 1\n")
    commit(peer)
    peer_head = sha(peer)

    clear_path.parent.mkdir(parents=True, exist_ok=True)
    clear_path.write_text(json.dumps({"verify_smoke": data["start_commit"]}, indent=2) + "\n", encoding="utf-8")

    _crash_after_clear_replace(monkeypatch, repo, run, python_exe)
    assert read(clear_path) == {"verify_smoke": data["start_commit"], "code_review": head}

    clear_path.write_text(
        json.dumps({"verify_smoke": data["start_commit"], "code_review": peer_head}, indent=2) + "\n",
        encoding="utf-8",
    )
    denied = mdf(python_exe, "review-prepare", "--repo", str(repo))
    assert denied.returncode and error_of(denied)["error"] == "invalid_review_report"
    assert read(clear_path) == {"verify_smoke": data["start_commit"], "code_review": peer_head}
    assert not ptr_path.exists() and jpath.is_file()

    clear_path.write_text(
        json.dumps({"verify_smoke": data["start_commit"], "code_review": head}, indent=2) + "\n",
        encoding="utf-8",
    )
    payload(mdf(python_exe, "review-prepare", "--repo", str(repo)))
    assert read(clear_path) == {"verify_smoke": data["start_commit"], "code_review": head}
    assert ptr_path.is_file() and not jpath.exists()


def test_finish_lock_holder_no_reenter_external_journal_rejected_and_no_run_path(python_exe, tmp_path, monkeypatch):
    repo, run, _ = repair_chain(python_exe, tmp_path, 0)
    data = delivery_of(repo)
    head = sha(repo)
    left = read(run / "plan.json")["left"]
    jpath = record_publish.journal_path(repo)

    prepared = payload(mdf(python_exe, "review-prepare", "--repo", str(repo)))["result"]
    assert prepared["clear_commit"] is None and prepared["skip_review"] is False
    no_run = payload(mdf(python_exe, "review-record", "--repo", str(repo), "--against", left, "--head", head))["result"]
    assert no_run == {"recorded": False, "reason": "run_dir_required"}
    assert not jpath.exists()

    _crash_after_clear_replace(monkeypatch, repo, run, python_exe)
    assert jpath.is_file()
    with finish_lock(repo):
        ptr = instance_pointer(repo, data)
        assert ptr is not None and ptr["root"] == str(run.resolve())
        assert clear_commits.load(repo, "code_review") == head
        assert load_chain(repo, data, ptr)["links"] == []
    assert not jpath.exists()

    escape = tmp_path / "escape.json"
    ident = {"branch": data["branch"], "instance": "x", "start": data["start_commit"]}
    fake_target = {"forged": True}
    fake_targets = [dict(
        role="pointer",
        path=str(escape),
        expected_exists=False,
        expected_sha256=None,
        expected_stat=None,
        target_sha256=digest(fake_target),
        staged="pointer.json",
        target=fake_target,
    )]
    fake_op = record_publish._compute_op_id(ident, str(repo), left, head, str(run), None, fake_target, fake_targets)
    fake_body = dict(
        version=1,
        op_id=fake_op,
        repo=str(repo),
        identity=ident,
        left=left,
        head=head,
        initial_base=None,
        run_dir=str(run),
        clear=dict(path=str(clear_commits.state_file(repo).resolve()), key="code_review", expected=None, target=head, same_value=False),
        done_marker=str(record_publish.done_marker_path(repo, fake_op)),
        stage_dir=str(record_publish.stage_dir(repo, fake_op)),
        targets=fake_targets,
    )
    jpath.write_text(json.dumps({"body": fake_body, "sha256": digest(fake_body)}), encoding="utf-8")
    with pytest.raises(MDFError, match="指针路径越界") as exc:
        clear_commits.load(repo, "code_review")
    assert exc.value.code == "invalid_review_report"
    assert not escape.exists() and jpath.is_file()
    jpath.unlink()


def test_read_consistent_retries_when_journal_appears_mid_read(python_exe, tmp_path, monkeypatch):
    repo, run, _ = repair_chain(python_exe, tmp_path, 0)
    data = delivery_of(repo)
    ptr_path = pointer_file(repo, data)
    jpath = record_publish.journal_path(repo)

    _crash_after_clear_replace(monkeypatch, repo, run, python_exe)
    assert jpath.is_file() and not ptr_path.exists()

    hidden = jpath.with_suffix(".held")
    jpath.rename(hidden)
    calls = []

    def interleaved_reader():
        calls.append(len(calls) + 1)
        if len(calls) == 1:
            hidden.rename(jpath)
            return "stale_mixed"
        return "consistent"

    got = record_publish.read_consistent(repo, interleaved_reader)
    assert got == "consistent"
    assert calls == [1, 2]
    assert ptr_path.is_file() and not jpath.exists()
