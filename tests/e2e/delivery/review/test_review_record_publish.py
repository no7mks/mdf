"""Record 多文件发布的崩溃恢复、并发赢家与读写一致性回归测试。"""
import json
import os
import stat
import subprocess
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
from mdf_test_support import git, mdf, payload, skill_dir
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


def _crash_after_pointer_publish(monkeypatch, repo, run, python_exe):
    data = delivery_of(repo)
    ptr_path = pointer_file(repo, data).resolve()
    orig_business = record_publish._write_business_json

    def crash(path, value, *, exclusive=False, tag="pub"):
        written = orig_business(path, value, exclusive=exclusive, tag=tag)
        if Path(path).resolve() == ptr_path:
            raise SystemExit(9)
        return written

    with monkeypatch.context() as patch:
        patch.setattr(record_publish, "_write_business_json", crash)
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


def _start_second_round(python_exe, repo, layer, *, with_repair=True):
    (repo / "src/file00.py").write_text("round2 = 1\n")
    commit(repo)
    nxt = layer / "next"
    payload(packet(python_exe, repo, nxt))
    _finish_single_layer(python_exe, repo, nxt, with_finding=with_repair)
    if not with_repair:
        return nxt, nxt
    tip = sha(repo)
    (repo / "src/file00.py").write_text("round2_fixed = 2\n")
    commit(repo)
    nxt_repair = nxt / "repair"
    payload(packet(python_exe, repo, nxt_repair, "--against", tip, "--single-incremental"))
    _finish_single_layer(python_exe, repo, nxt_repair, with_finding=False)
    return nxt, nxt_repair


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
    old_chain = chain_path(repo, data, digest(old_ptr)).resolve()
    assert old_chain.is_file() and read(old_chain)["archived"] is False

    nxt, nxt_repair = _start_second_round(python_exe, repo, layer, with_repair=True)
    orig_business = record_publish._write_business_json

    def crash_after_archive(path, value, *, exclusive=False, tag="pub"):
        written = orig_business(path, value, exclusive=exclusive, tag=tag)
        if Path(path).resolve() == old_chain:
            raise SystemExit(9)
        return written

    with monkeypatch.context() as patch:
        patch.setattr(record_publish, "_write_business_json", crash_after_archive)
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
    assert payload(record(python_exe, repo, nxt))["result"] == {"recorded": True}
    assert read(new_chain)["archived"] is False


def test_post_pointer_crash_rejects_missing_evidence_on_first_reader_and_retry(python_exe, tmp_path, monkeypatch):
    """all_target 状态下缺回执：首次读者与首次同请求 Record 均须拒绝并保留恢复原件，还原后成功。"""
    repo, run, layer = repair_chain(python_exe, tmp_path, 1)
    data = delivery_of(repo)
    ptr_path = pointer_file(repo, data)
    jpath = record_publish.journal_path(repo)

    _crash_after_pointer_publish(monkeypatch, repo, run, python_exe)
    assert jpath.is_file() and ptr_path.is_file()
    body = read(jpath)["body"]
    marker = Path(body["done_marker"])
    staged = Path(body["stage_dir"])
    assert marker.is_file() and staged.is_dir()

    receipt = run / "reports/r1.json"
    saved_bytes = receipt.read_bytes()
    stamp = receipt.stat()
    receipt.unlink()

    denied_reader = mdf(python_exe, "review-prepare", "--repo", str(repo))
    assert denied_reader.returncode == 1
    assert error_of(denied_reader)["error"] == "invalid_delivery"
    assert jpath.is_file() and marker.is_file() and staged.is_dir()

    denied_record = record(python_exe, repo, run)
    assert denied_record.returncode == 1
    assert error_of(denied_record)["error"] == "invalid_delivery"
    assert jpath.is_file() and marker.is_file() and staged.is_dir()

    receipt.write_bytes(saved_bytes)
    os.utime(receipt, ns=(stamp.st_atime_ns, stamp.st_mtime_ns))

    recovered = payload(record(python_exe, repo, run))["result"]
    assert recovered == {"recorded": True}
    assert not jpath.exists() and not marker.exists() and not staged.exists()
    ptr = read(ptr_path)
    assert ptr["last"] == str(layer.resolve())
    chain_file = chain_path(repo, data, digest(ptr))
    assert read(chain_file)["archived"] is False and read(chain_file)["links"] == []
    assert payload(record(python_exe, repo, run))["result"] == {"recorded": True}
    assert read(chain_file)["archived"] is False


@pytest.mark.parametrize("with_repair", [False, True])
def test_post_pointer_crash_with_existing_old_pointer_verifies_parent_and_recovers(python_exe, tmp_path, monkeypatch, with_repair):
    """已有旧 pointer 的增量二次 Record（含单层 0-repair 与多层 repair）：pointer 落盘后中断仍验直接父并安全恢复。"""
    repo, run, layer = repair_chain(python_exe, tmp_path, 0)
    assert payload(record(python_exe, repo, run))["result"] == {"recorded": True}
    data = delivery_of(repo)
    old_ptr = instance_pointer(repo, data)
    old_chain = chain_path(repo, data, digest(old_ptr))
    nxt, nxt_last = _start_second_round(python_exe, repo, layer, with_repair=with_repair)

    _crash_after_pointer_publish(monkeypatch, repo, nxt, python_exe)
    jpath = record_publish.journal_path(repo)
    assert jpath.is_file()
    marker = Path(read(jpath)["body"]["done_marker"])
    new_ptr = read(pointer_file(repo, data))
    assert new_ptr["root"] == str(nxt.resolve()) and new_ptr != old_ptr
    assert read(old_chain)["archived"] is True

    parent_r1 = run / "reports/r1.json"
    raw = parent_r1.read_bytes()
    stamp = parent_r1.stat()
    save(parent_r1, dict(read(parent_r1), packet_sha256="0" * 64))

    for call in (mdf(python_exe, "review-prepare", "--repo", str(repo)), record(python_exe, repo, nxt)):
        assert call.returncode == 1 and error_of(call)["error"] == "invalid_review_report"
        assert jpath.is_file() and marker.is_file()

    parent_r1.write_bytes(raw)
    os.utime(parent_r1, ns=(stamp.st_atime_ns, stamp.st_mtime_ns))

    assert payload(record(python_exe, repo, nxt))["result"] == {"recorded": True}
    assert not jpath.exists() and not marker.exists()
    assert instance_pointer(repo, data)["last"] == str(nxt_last.resolve())
    new_chain = chain_path(repo, data, digest(new_ptr))
    assert read(old_chain)["archived"] is True
    assert read(new_chain)["archived"] is False and read(new_chain)["links"] == []
    assert payload(record(python_exe, repo, nxt))["result"] == {"recorded": True}
    assert read(new_chain)["archived"] is False


def test_bad_stage_last_item_rejects_before_any_business_write(python_exe, tmp_path, monkeypatch):
    """末项暂存体损坏或缺失时，须在创建任何新链目录或归档旧链前整体拒绝并保留现场。"""
    repo, run, layer = repair_chain(python_exe, tmp_path, 0)
    assert payload(record(python_exe, repo, run))["result"] == {"recorded": True}
    data = delivery_of(repo)
    old_ptr = instance_pointer(repo, data)
    old_chain = chain_path(repo, data, digest(old_ptr))
    nxt, _ = _start_second_round(python_exe, repo, layer, with_repair=False)

    _crash_after_clear_replace(monkeypatch, repo, nxt, python_exe)
    jpath = record_publish.journal_path(repo)
    body = read(jpath)["body"]
    marker = Path(body["done_marker"])
    staged_ptr = Path(body["stage_dir"]) / "pointer.json"
    new_chain = Path(next(t["path"] for t in body["targets"] if t["role"] == "new_chain"))
    orig_staged = staged_ptr.read_bytes()

    staged_ptr.write_text("{}\n", encoding="utf-8")
    for call in (mdf(python_exe, "review-prepare", "--repo", str(repo)), record(python_exe, repo, nxt)):
        assert call.returncode == 1 and error_of(call)["error"] == "invalid_review_report"
        assert read(old_chain)["archived"] is False
        assert not new_chain.exists()
        assert read(pointer_file(repo, data)) == old_ptr
        assert jpath.is_file() and marker.is_file()

    staged_ptr.unlink()
    denied_missing = record(python_exe, repo, nxt)
    assert denied_missing.returncode == 1 and error_of(denied_missing)["error"] == "invalid_review_report"
    assert read(old_chain)["archived"] is False and not new_chain.exists() and jpath.is_file()

    staged_ptr.write_bytes(orig_staged)
    assert payload(record(python_exe, repo, nxt))["result"] == {"recorded": True}
    assert not jpath.exists() and not marker.exists()
    assert read(old_chain)["archived"] is True and new_chain.is_file()

    repo2, run2, _ = repair_chain(python_exe, tmp_path / "fresh", 0)
    _crash_after_clear_replace(monkeypatch, repo2, run2, python_exe)
    jpath2 = record_publish.journal_path(repo2)
    body2 = read(jpath2)["body"]
    new_chain2 = Path(next(t["path"] for t in body2["targets"] if t["role"] == "new_chain"))
    staged_ptr2 = Path(body2["stage_dir"]) / "pointer.json"
    orig_staged2 = staged_ptr2.read_bytes()
    assert not new_chain2.parent.exists()

    staged_ptr2.write_text("{}\n", encoding="utf-8")
    denied2 = mdf(python_exe, "review-prepare", "--repo", str(repo2))
    assert denied2.returncode == 1 and error_of(denied2)["error"] == "invalid_review_report"
    assert not new_chain2.exists() and not new_chain2.parent.exists() and jpath2.is_file()

    staged_ptr2.write_bytes(orig_staged2)
    assert payload(record(python_exe, repo2, run2))["result"] == {"recorded": True}
    assert new_chain2.is_file() and not jpath2.exists()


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

    orig_private = record_publish._write_private_json

    def crash_after_marker(path, value):
        orig_private(path, value)
        if path.parent.name == "review-record-done":
            raise SystemExit(9)

    with monkeypatch.context() as patch:
        patch.setattr(record_publish, "_write_private_json", crash_after_marker)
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


def test_core_peer_rechecks_journal_inside_clear_lock_after_marker_crash(python_exe, tmp_path, monkeypatch):
    """真实 Core clear_commits.record 在 clear_lock 内二次核对 journal 归属，不让过期预检穿透并按序清理前提交。"""
    repo, run, _ = repair_chain(python_exe, tmp_path, 0)
    data = delivery_of(repo)
    head = sha(repo)
    left = read(run / "plan.json")["left"]
    peer = tmp_path / "peer-detach"
    smoke_peer = tmp_path / "smoke-detach"
    git(repo, "worktree", "add", "--detach", str(peer), head)
    git(repo, "worktree", "add", "--detach", str(smoke_peer), left)
    assert clear_commits.record(smoke_peer, "verify_smoke", left, expected=None)

    orig_private = record_publish._write_private_json

    def crash_after_marker_before_clear(path, value):
        orig_private(path, value)
        if path.parent.name == "review-record-done":
            raise SystemExit(9)

    with monkeypatch.context() as patch:
        patch.setattr(record_publish, "_write_private_json", crash_after_marker_before_clear)
        crashed = record(python_exe, repo, run)
    assert crashed.returncode == 9

    jpath = record_publish.journal_path(repo)
    marker = Path(read(jpath)["body"]["done_marker"])
    assert jpath.is_file() and marker.is_file()
    assert clear_commits._load_unlocked(repo, "code_review") is None

    reconcile_calls = []
    orig_reconcile = record_publish.reconcile_pending

    def skip_first_precheck(target_repo, **kwargs):
        reconcile_calls.append(len(reconcile_calls) + 1)
        if len(reconcile_calls) == 1:
            return False
        return orig_reconcile(target_repo, **kwargs)

    with monkeypatch.context() as patch:
        patch.setattr(record_publish, "reconcile_pending", skip_first_precheck)
        assert clear_commits.record(peer, "code_review", head, expected=None) is True

    assert len(reconcile_calls) == 2
    assert not jpath.exists() and not marker.exists()
    assert not pointer_file(repo, data).exists()
    state = read(clear_commits.state_file(repo))
    assert state["code_review"] == head and state["verify_smoke"] == read(run / "plan.json")["left"]


def test_unlocked_concurrent_pointer_preserves_same_content_inode_and_refuses_other(python_exe, tmp_path, monkeypatch):
    """未持 finish_lock 的并发写者在 new_chain 落盘后放入 pointer：同内容保留原 inode/权限，异内容拒绝并保留现场。"""
    repo, run, _ = repair_chain(python_exe, tmp_path, 0)
    data = delivery_of(repo)
    ptr_path = pointer_file(repo, data)
    _crash_after_clear_replace(monkeypatch, repo, run, python_exe)
    jpath = record_publish.journal_path(repo)
    body = read(jpath)["body"]
    expected_ptr = next(t["target"] for t in body["targets"] if t["role"] == "pointer")
    new_chain = Path(next(t["path"] for t in body["targets"] if t["role"] == "new_chain")).resolve()

    placed = {}
    orig_business = record_publish._write_business_json

    def place_same_after_new_chain(path, value, *, exclusive=False, tag="pub"):
        written = orig_business(path, value, exclusive=exclusive, tag=tag)
        if Path(path).resolve() == new_chain and not placed:
            ptr_path.parent.mkdir(parents=True, exist_ok=True)
            ptr_path.write_text(json.dumps(expected_ptr, ensure_ascii=False, indent=2, sort_keys=True) + "\n", encoding="utf-8")
            os.chmod(ptr_path, 0o644)
            info = ptr_path.lstat()
            placed["ino"] = info.st_ino
            placed["mode"] = stat.S_IMODE(info.st_mode)
        return written

    with monkeypatch.context() as patch:
        patch.setattr(record_publish, "_write_business_json", place_same_after_new_chain)
        assert payload(record(python_exe, repo, run))["result"] == {"recorded": True}

    after_info = ptr_path.lstat()
    assert after_info.st_ino == placed["ino"]
    assert stat.S_IMODE(after_info.st_mode) == placed["mode"] == 0o644
    assert not jpath.exists()

    repo2, run2, _ = repair_chain(python_exe, tmp_path / "other", 0)
    data2 = delivery_of(repo2)
    ptr_path2 = pointer_file(repo2, data2)
    _crash_after_clear_replace(monkeypatch, repo2, run2, python_exe)
    jpath2 = record_publish.journal_path(repo2)
    body2 = read(jpath2)["body"]
    new_chain2 = Path(next(t["path"] for t in body2["targets"] if t["role"] == "new_chain")).resolve()
    winner_body = dict(next(t["target"] for t in body2["targets"] if t["role"] == "pointer"), head="0" * 40)
    other_info = {}

    def place_other_after_new_chain(path, value, *, exclusive=False, tag="pub"):
        written = orig_business(path, value, exclusive=exclusive, tag=tag)
        if Path(path).resolve() == new_chain2 and not other_info:
            ptr_path2.parent.mkdir(parents=True, exist_ok=True)
            ptr_path2.write_text(json.dumps(winner_body, indent=2) + "\n", encoding="utf-8")
            other_info["ino"] = ptr_path2.lstat().st_ino
        return written

    with monkeypatch.context() as patch:
        patch.setattr(record_publish, "_write_business_json", place_other_after_new_chain)
        denied = record(python_exe, repo2, run2)
    assert denied.returncode == 1 and error_of(denied)["error"] == "invalid_review_report"
    assert ptr_path2.lstat().st_ino == other_info["ino"]
    assert read(ptr_path2) == winner_body
    assert jpath2.is_file()

    # 覆盖 _classify_target 与 os.link 之间的微秒级竞态：FileExistsError 不改并发文件 inode/权限。
    race_target = tmp_path / "link-race.json"
    race_body = {"k": "v"}
    race_target.write_text(json.dumps(race_body, indent=2, sort_keys=True) + "\n", encoding="utf-8")
    os.chmod(race_target, 0o644)
    race_ino = race_target.lstat().st_ino
    assert record_publish._write_business_json(race_target, race_body, exclusive=True, tag="race") is False
    assert race_target.lstat().st_ino == race_ino and stat.S_IMODE(race_target.lstat().st_mode) == 0o644


def test_business_files_follow_process_umask_and_private_files_stay_0600(python_exe, tmp_path):
    """正常与恢复发布的业务文件遵循进程 umask（022->0644, 077->0600），clear/journal/marker/stage 保持 0600。"""
    scripts = str((skill_dir("mdf") / "scripts").resolve())
    for mask_str, expected_mode in (("022", 0o644), ("077", 0o600)):
        repo, run, _ = repair_chain(python_exe, tmp_path / f"umask-{mask_str}", 0)
        data = delivery_of(repo)
        left = read(run / "plan.json")["left"]
        head = sha(repo)
        crash_script = "\n".join([
            f"import os, sys; sys.path.insert(0, {scripts!r}); os.umask(0o{mask_str})",
            "from mdf_core import cli; from mdf_core.workspace import clear_commits",
            "orig = clear_commits._write",
            "def boom(p, s):",
            "    orig(p, s)",
            "    raise SystemExit(9)",
            "clear_commits._write = boom",
            f"sys.exit(cli.main(['review-record', '--repo', {str(repo)!r}, '--against', {left!r}, '--head', {head!r}, '--run-dir', {str(run)!r}]))",
        ])
        crashed = subprocess.run([str(python_exe), "-c", crash_script], capture_output=True, text=True, check=False)
        assert crashed.returncode == 9, crashed.stderr
        jpath = record_publish.journal_path(repo)
        body = read(jpath)["body"]
        assert stat.S_IMODE(jpath.lstat().st_mode) == 0o600
        assert stat.S_IMODE(Path(body["done_marker"]).lstat().st_mode) == 0o600
        assert stat.S_IMODE((Path(body["stage_dir"]) / "pointer.json").lstat().st_mode) == 0o600
        assert stat.S_IMODE(clear_commits.state_file(repo).lstat().st_mode) == 0o600

        recover_script = (
            f"import os, sys; sys.path.insert(0, {scripts!r}); os.umask(0o{mask_str}); "
            "from mdf_core import cli; "
            f"sys.exit(cli.main(['review-record', '--repo', {str(repo)!r}, '--against', {left!r}, "
            f"'--head', {head!r}, '--run-dir', {str(run)!r}]))"
        )
        proc = subprocess.run([str(python_exe), "-c", recover_script], capture_output=True, text=True, check=False)
        assert proc.returncode == 0, proc.stderr
        ptr_path = pointer_file(repo, data)
        ptr = read(ptr_path)
        chain_file = chain_path(repo, data, digest(ptr))
        assert stat.S_IMODE(ptr_path.lstat().st_mode) == expected_mode
        assert stat.S_IMODE(chain_file.lstat().st_mode) == expected_mode
        assert stat.S_IMODE(clear_commits.state_file(repo).lstat().st_mode) == 0o600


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


def test_failed_rerecord_reactivates_archived_empty_chain_and_rejects_corrupt_chain(python_exe, tmp_path, monkeypatch):
    """--failed 后合法空归档链允许原根重录并恢复为活动空链；错身份/错摘要/非空旧链拒绝；缺 run 不授权。"""
    repo, run, _ = repair_chain(python_exe, tmp_path, 0)
    data = delivery_of(repo)
    left = read(run / "plan.json")["left"]
    head = sha(repo)
    ptr_path = pointer_file(repo, data)
    assert payload(record(python_exe, repo, run))["result"] == {"recorded": True}
    original_ptr = read(ptr_path)
    chain_file = chain_path(repo, data, digest(original_ptr))
    assert read(chain_file)["archived"] is False and read(chain_file)["links"] == []

    failed = payload(mdf(python_exe, "review-record", "--repo", str(repo), "--against", left, "--head", head, "--failed"))["result"]
    assert failed == {"recorded": False, "reason": "invalidated"}
    assert not ptr_path.exists() and clear_commits.load(repo, "code_review") is None
    archived_chain = read(chain_file)
    assert archived_chain["archived"] is True and archived_chain["links"] == []

    bad_chains = [
        dict(archived_chain, identity=dict(archived_chain["identity"], instance="wrong-instance")),
        dict(archived_chain, root_sha256="0" * 64),
        dict(archived_chain, links_sha256="0" * 64),
        dict(archived_chain, links=[{"root": str(run)}], links_sha256=digest([{"root": str(run)}])),
        dict(archived_chain, archived=1),
    ]
    for mutated in bad_chains:
        save(chain_file, mutated)
        denied = record(python_exe, repo, run)
        assert denied.returncode == 1 and error_of(denied)["error"] == "invalid_review_report"
        assert not ptr_path.exists() and clear_commits.load(repo, "code_review") is None

    save(chain_file, archived_chain)
    _crash_after_clear_replace(monkeypatch, repo, run, python_exe)
    assert record_publish.journal_path(repo).is_file() and not ptr_path.exists()
    assert read(chain_file)["archived"] is True

    assert payload(record(python_exe, repo, run))["result"] == {"recorded": True}
    assert not record_publish.journal_path(repo).exists()
    assert read(ptr_path) == original_ptr
    active_chain = load_chain(repo, data, original_ptr, archived=False)
    assert active_chain["archived"] is False and active_chain["links"] == []
    assert payload(record(python_exe, repo, run))["result"] == {"recorded": True}
    assert read(chain_file)["archived"] is False

    (repo / "src/more.py").write_text("more = 1\n")
    commit(repo)
    no_run = payload(mdf(python_exe, "review-record", "--repo", str(repo), "--against", original_ptr["head"], "--head", sha(repo)))["result"]
    assert no_run == {"recorded": False, "reason": "run_dir_required"}
    assert read(ptr_path) == original_ptr and clear_commits.load(repo, "code_review") == original_ptr["head"]


def test_record_rejects_failed_or_truncated_policy_batch_before_publish(python_exe, tmp_path, monkeypatch):
    from mdf_core.workspace import gitutil

    repo, run, _ = repair_chain(python_exe, tmp_path, 0)
    head = sha(repo)
    data = delivery_of(repo)
    pointer = pointer_file(repo, data)
    chains = pointer.parent.parent / "review-rechecks"
    original = gitutil.run_probe
    supports = gitutil._supports_objectmode

    def fail_once(args, **kwargs):
        request = kwargs.get("input", b"")
        if not fired and gitutil._REVIEW_BATCH in args and f"{head}:AGENTS.md ".encode() in request:
            fired.append(True)
            if fault == "exit":
                return subprocess.CompletedProcess(args, 128, None, b"git failed on AGENTS.md\n")
            stream = kwargs["stdout"]
            for index, line in enumerate(request.decode().splitlines()):
                spec, _ = line.split()
                oid = spec.split(":")[0].split("^")[0]
                kind, mode = ("commit", "") if "^" in spec else ("blob", "100644")
                stream.write(f"{index}|{oid}|{kind}|1|{mode}\nx\n".encode())
            stream.truncate(stream.tell() - 1)
            return subprocess.CompletedProcess(args, 0, None, b"")
        return original(args, **kwargs)

    for fault, message in (("exit", "git failed on AGENTS.md"), ("truncated", f"{head}:AGENTS.md")):
        fired = []
        with monkeypatch.context() as patch:
            patch.setattr(gitutil, "_supports_objectmode", lambda exe, cwd=None: True if cwd == repo else supports(exe))
            patch.setattr(gitutil, "run_probe", fail_once)
            denied = record(python_exe, repo, run)
        assert fired and denied.returncode
        error = error_of(denied)
        assert error["error"] == "command_failed" and message in error["message"]
        assert clear_commits.load(repo, "code_review") is None and not pointer.exists()
        assert not record_publish.journal_path(repo).exists() and not list(chains.rglob("*.json"))

    assert payload(record(python_exe, repo, run))["result"] == {"recorded": True}
    assert clear_commits.load(repo, "code_review") == head and pointer.is_file()


@pytest.mark.parametrize("depth", [0, 1])
def test_record_reports_truncated_agents_at_consumption(python_exe, tmp_path, monkeypatch, depth):
    """同层先读规则再验分片。子轮规则虽已预取，也不能抢在父轮缺件之前。"""
    from mdf_core.workspace import gitutil

    repo, run, _ = repair_chain(python_exe, tmp_path, depth)
    head = sha(repo)
    target = f"{head}:AGENTS.md"
    shard = run / "shard-r1.json"
    saved = shard.rename(tmp_path / "saved-shard.json")
    pointer = pointer_file(repo, delivery_of(repo))
    original = gitutil.run_probe
    supports = gitutil._supports_objectmode
    fired = []

    def truncate_agents(args, **kwargs):
        request = kwargs.get("input", b"")
        if gitutil._REVIEW_BATCH in args and f"{target} ".encode() in request:
            stream = kwargs["stdout"]
            for line in request.decode().splitlines():
                spec, index = line.split()
                oid = spec.split(":")[0].split("^")[0]
                kind, mode = ("commit", "") if "^" in spec else ("blob", "100644")
                stream.write(f"{index}|{oid}|{kind}|1|{mode}\nx".encode())
                if spec == target:
                    fired.append(spec)
                    return subprocess.CompletedProcess(args, 0, None, b"")
                stream.write(b"\n")
        return original(args, **kwargs)

    with monkeypatch.context() as patch:
        patch.setattr(gitutil, "_supports_objectmode", lambda exe, cwd=None: True if cwd == repo else supports(exe))
        patch.setattr(gitutil, "run_probe", truncate_agents)
        denied = record(python_exe, repo, run)
    assert fired == [target] and denied.returncode == 1
    error = error_of(denied)
    if depth:
        assert error["error"] == "invalid_delivery" and "无法读取记录: shard-r1.json" in error["message"]
    else:
        assert error["error"] == "command_failed" and target in error["message"]
    assert clear_commits.load(repo, "code_review") is None and not pointer.exists()
    assert not record_publish.journal_path(repo).exists() and not list((pointer.parent.parent / "review-rechecks").rglob("*.json"))

    saved.rename(shard)
    assert payload(record(python_exe, repo, run))["result"] == {"recorded": True}
    assert clear_commits.load(repo, "code_review") == head and pointer.is_file()
