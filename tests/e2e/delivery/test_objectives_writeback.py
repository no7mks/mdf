"""步骤写回只改原勾符，失败与恢复均保留必要证据。"""
import json

import pytest

from mdf_core.foundation.errors import MDFError
from mdf_core.lifecycle import catchup, consolidation, release_publish, squash_state
from mdf_core.lifecycle.delivery_state import write_json
from mdf_core.lifecycle.incremental_plan import resolve_base
from mdf_test_support import git, mdf, payload
from support_delivery import commit
from support_github_flow import error_of
from support_hub import sha
from support_release_flow import prepared_release
from test_incremental_plan import started
from test_stage_route import complete, passing_report, route

SOURCE = "feature/service-health"


def committed(repo, path, text):
    assert path.read_bytes() == text.encode()
    blob = git(repo, "rev-parse", f"HEAD:{path.relative_to(repo)}").stdout
    assert blob == git(repo, "hash-object", "--no-filters", str(path)).stdout


@pytest.mark.parametrize("name,scope", [("verify branch", "branch"), ("verify smoke", "branch"), ("verify smart", "smart")])
def test_verify_scope_and_exact_mark(python_exe, tmp_path, monkeypatch, name, scope):
    from mdf_core.execution import module_verify
    _, work, root = started(python_exe, tmp_path)
    path = root / "objectives.md"
    row = f"*\t[ ]  {name} \t（含 `命令`）  \r\n"
    before = row + "## 步骤\r\n~~~\r\n" + row + "~~~\r\n- [X] lint\r\n"
    after = "## 准备\r\n" + row
    path.write_bytes((before + row + after).encode())
    commit(work)
    passing_report(root, scope="smart" if scope == "branch" else "branch")
    assert not route(python_exe, work)["auto_completable"]
    assert error_of(complete(python_exe, work, "verify"))["details"]["expected_scope"] == scope
    passing_report(root, scope=scope)
    assert route(python_exe, work)["auto_completable"]
    original = module_verify.record_completed_playbook_clear
    calls = []

    def observe(repo, report, owned):
        calls.append((sha(repo), report["scope"]))
        return original(repo, report, owned)

    monkeypatch.setattr(module_verify, "record_completed_playbook_clear", observe)
    result = payload(complete(python_exe, work, "verify"))["result"]
    assert result["commit"] == sha(work) and result["completed"]
    committed(work, path, before + row.replace("[ ]", "[x]") + after)
    assert payload(complete(python_exe, work, "verify"))["result"]["already_completed"]
    assert calls == ([(sha(work), scope)] if scope == "branch" else [])


def test_inexact_or_ambiguous_verify_never_commits(python_exe, tmp_path):
    _, work, root = started(python_exe, tmp_path)
    path = root / "objectives.md"
    passing_report(root)
    for name in ("verify", "verify release", "verify branch extra", "verify branch\n* [X] verify smart", "verify branch\n- [ ] verify branch"):
        text = "## 步骤\n- [ ] " + name + "\n"
        path.write_text(text)
        commit(work)
        previous = sha(work)
        if "\n" in name:
            code = "invalid_objectives"
            assert error_of(mdf(python_exe, "delivery", "route", "--repo", str(work)))["error"] == code
        else:
            code = "invalid_stage"
            result = route(python_exe, work)
            assert result["next"] == name and not result["auto_completable"]
        assert error_of(complete(python_exe, work, "verify"))["error"] == code
        assert sha(work) == previous and path.read_text() == text


def test_verify_rejects_an_extra_edit_during_retry(python_exe, tmp_path):
    _, work, root = started(python_exe, tmp_path)
    path = root / "objectives.md"
    passing_report(root)
    original = path.read_text()
    before = sha(work)
    changed = original.replace("[ ]", "[x]") + "额外说明\n"
    path.write_text(changed)
    git(work, "add", "--", str(path))
    index = git(work, "ls-files", "--stage").stdout
    assert error_of(complete(python_exe, work, "verify"))["error"] == "dirty_stage_files"
    assert path.read_text() == changed and sha(work) == before and git(work, "ls-files", "--stage").stdout == index


def test_catchup_reopen_exact_recovery_and_receipt(python_exe, tmp_path):
    _, work, root = started(python_exe, tmp_path)
    path = root / "objectives.md"
    extra = "- [x] catch-up\r\n"
    before = extra + "## 步骤\r\n- [X] fact audit\r\n"
    row = "*\t[X] catch-up （核对同名分支） \r\n"
    tail = "* [ ] consolidate\r\n## 附录\r\n" + row
    path.write_bytes((before + row + tail).encode())
    commit(work)
    result = payload(mdf(python_exe, "catch-up", "--repo", str(work)))
    head = sha(work)
    assert result["head"] == head and not result["completed"]
    committed(work, path, before + row.replace("[X]", "[ ]") + tail)
    assert route(python_exe, work)["next"] == "catch-up"
    wanted = before + row.replace("[X]", "[x]") + tail + f"\r\ncatch-up 基线：{head}\r\n"

    def finish(checked):
        return mdf(python_exe, "catch-up", "--repo", str(work), "--complete", "--reviewed-head", checked, "--summary", "核对通过")

    path.write_bytes((wanted + "额外改动").encode())
    assert error_of(finish(head))["error"] == "dirty_worktree"
    assert catchup.pending_attempt(work, SOURCE) and sha(work) == head
    path.write_bytes(wanted.encode())
    git(work, "add", "--", str(path))
    done = payload(finish(head))
    committed(work, path, wanted)
    assert done["head"] == sha(work) == json.loads(catchup.state_path(work, SOURCE).read_text())["completed_head"]
    assert payload(finish(done["head"]))["head"] == done["head"]


@pytest.mark.parametrize("interrupt", [False, True])
def test_archive_consolidate_and_publish_retry(python_exe, tmp_path, monkeypatch, interrupt):
    _, remote, repo, _ = prepared_release(python_exe, tmp_path, monkeypatch, consolidate=False)
    version = "1.3.0"
    branch = "release/" + version
    original = repo / "changes/unreleased" / version / "objectives.md"
    decoy = "- [ ] publish（创建并推送 final tag）\n- [ ] consolidate\n"
    body = original.read_text().replace("- [ ] consolidate", "* [ ] consolidate  （收口）").replace("- [ ] publish", "*\t[ ] publish")
    original.write_text(decoy + body)
    commit(repo)
    result = payload(mdf(python_exe, "consolidate", "--repo", str(repo), "--release-date", "2026-11-20"))
    path = repo / "changes" / version / "objectives.md"
    assert not original.exists()
    candidate = sha(repo)
    assert result["head"] == result["strict"]["head"] == candidate
    receipt = json.loads(consolidation.record_path(repo, branch).read_text())
    assert receipt["head"] == candidate and not receipt.get("pending")
    body = body.replace("* [ ] consolidate", "* [x] consolidate")
    committed(repo, path, decoy + body)
    assert route(python_exe, repo)["next"] == "publish"
    wanted = decoy + body.replace("*\t[ ] publish", "*\t[x] publish")
    publish = ("publish", "--repo", str(repo))
    if interrupt:
        actual = release_publish.git

        def fail_commit(work, *args, **kwargs):
            if args[0] == "commit":
                raise MDFError("模拟发布记账中断", code="command_failed")
            return actual(work, *args, **kwargs)

        with monkeypatch.context() as patch:
            patch.setattr(release_publish, "git", fail_commit)
            assert error_of(mdf(python_exe, *publish))["error"] == "command_failed"
        assert sha(repo) == candidate and path.read_text() == wanted
        tag = git(remote, "rev-parse", "v" + version).stdout.strip()
        receipt = release_publish.publication_record(repo, branch, version)
        assert receipt["published"] and receipt["tag_oid"] == tag
        path.write_text(wanted + "额外变化\n")
        assert error_of(mdf(python_exe, *publish))["error"] == "dirty_worktree"
        assert sha(repo) == candidate and git(remote, "rev-parse", "v" + version).stdout.strip() == tag
        path.write_text(wanted)
    done = payload(mdf(python_exe, *publish))
    assert done["completed"] and done["release_head"] == candidate
    committed(repo, path, wanted)
    head = sha(repo)
    assert git(repo, "rev-parse", "HEAD^").stdout.strip() == candidate
    assert git(remote, "rev-parse", "v1.3.0^{commit}").stdout.strip() == candidate
    refs = git(remote, "show-ref").stdout
    assert payload(mdf(python_exe, *publish))["release_head"] == candidate
    assert sha(repo) == head and git(remote, "show-ref").stdout == refs


def test_fact_history_keeps_its_original_candidates(python_exe, tmp_path):
    _, repo, root = started(python_exe, tmp_path)
    path = root / "objectives.md"
    path.write_text("## 步骤\n* [X] fact audit\n")
    commit(repo)
    star = sha(repo)
    with pytest.raises(MDFError, match="无法确定"):
        resolve_base(repo, root, None)
    path.write_text("- [x] fact audit\n")
    commit(repo)
    bare = sha(repo)
    path.write_text("## 步骤\n- [X] fact audit\n")
    commit(repo)
    last = sha(repo)
    assert resolve_base(repo, root, None) == bare
    path.write_text(f"PR 返工：{star}..{last}\n")
    assert resolve_base(repo, root, None) == star
    path.write_text(path.read_text() + f"incremental-integration 基线：{bare}\n")
    assert resolve_base(repo, root, None) == bare and resolve_base(repo, root, last) == last


@pytest.mark.parametrize("case", ["both", "missing", "similar", "duplicate", "open", "wrong-tree"])
def test_squash_only_restores_real_completed_pair(python_exe, tmp_path, case):
    _, repo, root = started(python_exe, tmp_path)
    row = "* [X] catch-up（验收）\n"
    pair = row + "* [x] consolidate （收口）\n"
    body = {"missing": row, "similar": pair.replace("consolidate", "consolidate extra"),
            "duplicate": pair + "- [x] catch-up\n", "open": pair.replace("[X]", "[ ]")}.get(case, pair)
    path = root / "objectives.md"
    path.write_text(pair + "## 步骤\n" + body)
    commit(repo)
    head = sha(repo)
    tree = "HEAD^^{tree}" if case == "wrong-tree" else "HEAD^{tree}"
    old = git(repo, "commit-tree", tree, "-p", "HEAD^", "-m", "test: 整理前").stdout.strip()
    sync, _, result = squash_state.paths(repo, SOURCE)
    write_json(sync, {"base": old, "summary": "已验收"})
    write_json(result, {"head": old, "pending": True})
    if case == "duplicate":
        with pytest.raises(MDFError, match="catch-up"):
            squash_state.remap(repo, SOURCE, old, [head], [old])
    else:
        squash_state.remap(repo, SOURCE, old, [head], [old])
    assert json.loads(sync.read_text()).get("completed_head") == (head if case == "both" else None)
    assert bool(json.loads(result.read_text()).get("pending")) == (case != "both")


def test_missing_write_cannot_advance_verify_or_clear(python_exe, tmp_path, monkeypatch):
    from mdf_core.execution import module_verify
    from pathlib import Path

    _, work, root = started(python_exe, tmp_path)
    path = root / "objectives.md"
    original = "## 步骤\n* [ ] verify branch\n"
    path.write_text(original)
    commit(work)
    before = sha(work)
    passing_report(root)
    actual = Path.write_bytes

    def lost_write(file, content):
        return len(content) if file == path else actual(file, content)

    monkeypatch.setattr(Path, "write_bytes", lost_write)
    monkeypatch.setattr(module_verify, "record_completed_playbook_clear", lambda *_: pytest.fail("不得推进 clear"))
    assert error_of(complete(python_exe, work, "verify"))["error"] == "invalid_objectives"
    assert sha(work) == before and path.read_text() == original
    assert not git(work, "diff", "--cached", "--name-only").stdout
