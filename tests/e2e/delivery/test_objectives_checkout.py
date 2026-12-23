"""Git 按路径保存 LF，工作区真实检出 CRLF。两个版本分别检查精确改动。"""
import json
from pathlib import Path

import pytest

from mdf_core.lifecycle import catchup, consolidation, release_publish
from mdf_test_support import git, mdf, payload, write_release_objectives
from support_delivery import commit, local_repo, seed_consolidation
from support_github_flow import error_of
from support_hub import sha
from support_release_flow import prepared_release
from test_coverage_cli import configure
from test_incremental_plan import started
from test_playbooks import _write_junit, _write_playbook
from test_stage_route import complete, passing_report, route


def exact(repo, path, expected):
    relative = path.relative_to(repo).as_posix()
    assert b"\r\n" in expected and path.read_bytes() == expected
    canonical = repo.parent / "expected-lf"
    canonical.write_bytes(expected.replace(b"\r\n", b"\n"))
    blob = git(repo, "hash-object", "--no-filters", str(canonical)).stdout.strip()
    assert git(repo, "rev-parse", f"HEAD:{relative}", f":{relative}").stdout.splitlines() == [blob, blob]


def checkout(repo, path):
    (repo / ".gitattributes").write_text("objectives.md text eol=crlf\n")
    commit(repo)
    expected = path.read_bytes().replace(b"\n", b"\r\n")
    path.unlink()
    git(repo, "checkout-index", "-u", "--", str(path.relative_to(repo)))
    exact(repo, path, expected)
    assert not git(repo, "status", "--porcelain").stdout
    return expected


@pytest.mark.parametrize("retry", [False, True])
def test_verify_checkout_and_playbook_clear(python_exe, tmp_path, retry):
    primary = local_repo(tmp_path)
    opened = payload(mdf(python_exe, "start", "--repo", str(primary), "--kind", "release",
                         "--version", "1.3.0", "--objectives-file", str(write_release_objectives(tmp_path))))
    repo = Path(opened["worktree"])
    path = repo / "changes/unreleased/1.3.0/objectives.md"
    configure(repo, suite="release")
    _write_playbook(repo, "release.md", "[release]", ("S01",))
    path.write_text("- [ ] verify branch\n## 步骤\n*\t[ ] verify branch （验证） \n")
    raw = checkout(repo, path)
    wanted = raw.replace(b"*\t[ ]", b"*\t[x]")
    command = ("verify", "branch", "--repo", str(repo))
    folder = payload(mdf(python_exe, *command))["result"]["pending"]["report_dir"]
    _write_junit(repo, folder, "release", [("tests/playbooks/release.md", "S01", False)])
    payload(mdf(python_exe, *command, "--record", folder))
    base = sha(repo)
    state = primary / ".git/mdf/clear-commits.json"
    if retry:
        path.write_bytes(wanted.replace(b"\r\n", b"\n", 1))
        assert error_of(complete(python_exe, repo, "verify"))["error"] == "dirty_stage_files"
        assert sha(repo) == base and not state.exists()
        path.write_bytes(wanted)
        git(repo, "add", "--", str(path))
    result = payload(complete(python_exe, repo, "verify"))["result"]
    assert result["commit"] == sha(repo) and not result["already_completed"]
    assert git(repo, "rev-parse", "HEAD^").stdout.strip() == base
    exact(repo, path, wanted)
    assert json.loads(state.read_text())["verify_release"] == sha(repo)
    assert json.loads(state.with_name("verify_release.json").read_text())["commit"] == sha(repo)
    again = payload(complete(python_exe, repo, "verify"))["result"]
    assert again["already_completed"] and again["commit"] == result["commit"]


@pytest.mark.parametrize("kind", ["manual", "adhoc"])
def test_real_manual_and_adhoc_scopes(python_exe, tmp_path, kind):
    primary = local_repo(tmp_path)
    if kind == "manual":
        from mdf_core.lifecycle.manual import STEPS
        file = tmp_path / "manual.md"
        file.write_text("## 步骤\n- [x] start\n" + "".join(f"* [ ] {step}（说明）\n" for step in STEPS[1:]))
        args = ("feature", "--manual", "--objectives-file", str(file))
        name, scope = "verify smoke", "branch"
    else:
        args = ("adhoc", "--work", "完善验证说明")
        name, scope = "verify smart", "smart"
    data = payload(mdf(python_exe, "start", "--repo", str(primary), "--kind", *args, "--name", "checkout"))
    repo = Path(data["worktree"])
    path = repo / "changes/unreleased/checkout/objectives.md"
    if kind == "manual":
        assert route(python_exe, repo, "--yolo")["state"] == "awaiting_manual_work"
    before, after = path.read_text().split("[ ] " + name)
    path.write_text(before.replace("[ ]", "[x]") + "[ ] " + name + after)
    raw = checkout(repo, path)
    passing_report(path.parent, data["branch"], scope)
    assert route(python_exe, repo)["next"] == name
    assert payload(complete(python_exe, repo, "verify"))["result"]["completed"]
    exact(repo, path, raw.replace(b"[ ] verify", b"[x] verify"))


@pytest.mark.parametrize("case", ["complete", "retry", "reopen"])
def test_catchup_checkout_and_receipt(python_exe, tmp_path, case):
    _, repo, root = started(python_exe, tmp_path)
    path = root / "objectives.md"
    mark = "X" if case == "reopen" else " "
    path.write_text(f"- [x] catch-up\n## 步骤\n* [{mark}] catch-up （同步） \n- [ ] consolidate\n")
    raw = checkout(repo, path)
    args = ("catch-up", "--repo", str(repo))
    head = payload(mdf(python_exe, *args))["head"]
    exact(repo, path, raw.replace(b"* [X]", b"* [ ]"))
    wanted = raw.replace(f"* [{mark}]".encode(), b"* [x]") + f"\r\ncatch-up 基线：{head}\r\n".encode()

    def finish(tip):
        return mdf(python_exe, *args, "--complete", "--reviewed-head", tip, "--summary", "核验完成")

    if case == "retry":
        path.write_bytes(wanted + b"extra")
        git(repo, "add", "--", str(path))
        path.write_bytes(wanted)
        assert error_of(finish(head))["error"] == "dirty_worktree"
        assert sha(repo) == head and catchup.pending_attempt(repo, "feature/service-health")
        git(repo, "add", "--", str(path))
    done = payload(finish(head))
    exact(repo, path, wanted)
    receipt = json.loads(catchup.state_path(repo, "feature/service-health").read_text())
    assert receipt["completed_head"] == done["head"] == sha(repo)
    assert payload(finish(done["head"]))["head"] == done["head"]


def test_consolidate_checkout_and_strict_receipt(python_exe, tmp_path, monkeypatch):
    _, _, repo, _ = prepared_release(python_exe, tmp_path, monkeypatch, consolidate=False)
    path = repo / "changes/unreleased/1.3.0/objectives.md"
    raw = checkout(repo, path)
    result = payload(mdf(python_exe, "consolidate", "--repo", str(repo), "--release-date", "2026-11-20"))
    exact(repo, repo / "changes/1.3.0/objectives.md", raw.replace(b"[ ] consolidate", b"[x] consolidate"))
    receipt = json.loads(consolidation.record_path(repo, "release/1.3.0").read_text())
    assert receipt["strict"]["head"] == result["head"] == sha(repo)


@pytest.mark.parametrize("retry", [False, True])
def test_publish_checkout_keeps_tag_and_record(python_exe, tmp_path, monkeypatch, retry):
    primary, remote, repo, _ = prepared_release(python_exe, tmp_path, monkeypatch)
    path = repo / "changes/1.3.0/objectives.md"
    raw = checkout(repo, path)
    seed_consolidation(repo)
    wanted = raw.replace(b"[ ] publish", b"[x] publish")
    candidate = sha(repo)
    command = ("publish", "--repo", str(repo))
    if retry:
        hook = primary / ".git/hooks/pre-commit"
        hook.parent.mkdir(exist_ok=True)
        hook.write_text("#!/bin/sh\nexit 1\n")
        hook.chmod(0o755)
        assert error_of(mdf(python_exe, *command))["error"] == "command_failed"
        hook.unlink()
        assert path.read_bytes() == wanted and sha(repo) == candidate
        tag = git(remote, "rev-parse", "v1.3.0").stdout.strip()
        path.write_bytes(wanted.replace(b"\r\n", b"\n", 1))
        assert error_of(mdf(python_exe, *command))["error"] == "dirty_worktree"
        assert git(remote, "rev-parse", "v1.3.0").stdout.strip() == tag and sha(repo) == candidate
        path.write_bytes(wanted)
    done = payload(mdf(python_exe, *command))
    exact(repo, path, wanted)
    tip = sha(repo)
    assert git(repo, "rev-parse", "HEAD^").stdout.strip() == candidate == done["release_head"]
    receipt = release_publish.publication_record(repo, "release/1.3.0", "1.3.0")
    assert receipt["published"] and receipt["tag_oid"] == git(remote, "rev-parse", "v1.3.0").stdout.strip()
    if retry:
        assert tag == receipt["tag_oid"]
    assert payload(mdf(python_exe, *command))["release_head"] == candidate and sha(repo) == tip
