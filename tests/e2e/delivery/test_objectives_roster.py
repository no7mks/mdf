"""owner 当前 design 决定策略锁，账本定位失败不能改写冻结配置。"""
import json
from pathlib import Path
from types import SimpleNamespace

import pytest

from mdf_core.lifecycle import delivery_state
from mdf_core.lifecycle.roster import freeze_roster, write_roster_config
from mdf_test_support import git, mdf, payload, write_release_objectives, write_work_objectives
from support_delivery import commit, local_repo
from support_hub import sha
from test_roster import _design_feature


def update(exe, work, *args):
    return mdf(exe, "delivery", "roster", "--repo", str(work), *args)


def snapshot(owner):
    folder = owner / "changes"
    files = {str(p.relative_to(folder)): p.readlink() if p.is_symlink() else p.read_bytes()
             for p in folder.rglob("*") if p.is_symlink() or p.is_file()}
    return files, git(owner, "config", "--local", "--list").stdout, git(owner, "ls-files", "--stage").stdout, sha(owner)


def rejected(exe, owner, reason, *args):
    before = snapshot(owner)
    failed = update(exe, owner, *args)
    assert failed.returncode and reason in failed.stderr, failed
    assert before == snapshot(owner)


def accepted(exe, owner, root, *args):
    result = payload(update(exe, owner, *args))["result"]
    source = git(owner, "branch", "--show-current").stdout.strip()
    assert result == json.loads(git(owner, "config", "--local", "--get", f"branch.{source}.mdf-roster").stdout)
    if root:
        assert json.loads((root / "delivery.json").read_text())["roster"] == result
    return result


@pytest.mark.parametrize("checked", [False, True])
@pytest.mark.parametrize("gate", [False, True])
@pytest.mark.parametrize("roster", ["min-tdd", "solo"])
def test_mark_controls_lock_not_snapshot(python_exe, tmp_path, checked, gate, roster):
    exe = python_exe
    _, owner, root, policy = _design_feature(exe, tmp_path, "--roster", roster)
    steps = root / "objectives.md"
    opened = steps.read_text().replace("- [ ] design", "* [ ] design  （由评审确认）")
    closed = opened.replace("* [ ] design", "* [X] design")
    steps.write_text(closed if checked else opened)
    if gate:
        payload(mdf(exe, "delivery", "record", "--repo", str(owner), "--stage", "design",
                    "--policy-file", str(policy), "--summary", "已确认设计"))
    else:
        (root / "design-policy.json").write_bytes(policy.read_bytes())
    commit(owner)
    assert (root / "gates/design.json").is_file() == gate
    for role in ("qa", "dev"):
        flag = "--" + role + "-strategy"
        if checked:
            rejected(exe, owner, "roster_locked", flag, "partition")
        else:
            assert accepted(exe, owner, root, flag, "partition")[role + "_strategy"] == "partition"
            accepted(exe, owner, root, flag, "best-of-n")
    models = ("design", "design-review", "write-tests", "implement", "code-review")
    opts = [v for key in models for v in ("--" + key + "-model", key + " high")]
    same = ("--qa-strategy", "best-of-n", "--dev-strategy", "best-of-n")
    result = accepted(exe, owner, root, *same, "--review-strategy", "partition", *opts)
    assert result["models"] == {key: key + " high" for key in models}
    assert result["review_strategy"] == "partition"
    gate_path = root / "gates/design.json"
    gate_path.parent.mkdir(exist_ok=True)
    gate_path.write_text("{")
    both = ("--qa-strategy", "partition", "--dev-strategy", "partition", "--review-strategy", "replicate")
    steps.write_text(closed)
    rejected(exe, owner, "roster_locked", *both, "--design-model", "new")
    steps.write_text(opened)
    git(owner, "add", "--", str(steps))
    changed = accepted(exe, owner, root, *both)
    assert changed["qa_strategy"] == changed["dev_strategy"] == "partition"
    steps.write_text(closed)
    rejected(exe, owner, "roster_locked", *same)


def test_checklist_only_needed_for_a_real_strategy_change(python_exe, tmp_path):
    exe = python_exe
    started, owner, root, _ = _design_feature(exe, tmp_path)
    path = root / "objectives.md"
    for text, reason in [
        ("- [ ] design\n", "invalid_objectives"),
        ("## 步骤\n- [x] design/建议\n", "missing_design_item"),
        ("## 步骤\n- [ ] design\n* [X] design（修订）", "invalid_objectives"),
    ]:
        path.write_text(text)
        rejected(exe, owner, reason, "--qa-strategy", "partition", "--design-model", "new")
        accepted(exe, owner, root, "--qa-strategy", "best-of-n", "--code-review-model", "review")
    path.unlink()
    rejected(exe, owner, "invalid_objectives", "--dev-strategy", "partition")
    accepted(exe, owner, root, "--review-strategy", "partition")
    path.symlink_to(tmp_path / "objectives.md")
    rejected(exe, owner, "managed_symlink", "--dev-strategy", "partition")
    path.unlink()
    path.write_bytes(b"\xff")
    rejected(exe, owner, "invalid_objectives", "--dev-strategy", "partition")
    for args in ((), ("--qa-strategy", "partition", "--code-review-model", "  ")):
        rejected(exe, owner, "invalid_roster", *args)
    for args in (("--qa", "2"), ("--roster", "solo"), ("--qa-strategy", "replicate")):
        rejected(exe, owner, "", "--review-strategy", "replicate", *args)
    for role in ("qa", "dev"):
        worker = Path(started["roles"][role][0]["worktree"])
        rejected(exe, worker, "stage_branch", "--review-strategy", "replicate")


def test_invalid_or_removed_tracked_delivery_never_unlocks(python_exe, tmp_path):
    exe = python_exe
    _, owner, root, _ = _design_feature(exe, tmp_path)
    file = root / "delivery.json"
    original = file.read_bytes()
    data = json.loads(original)
    for content in ("{", "[]", json.dumps(dict(data, branch="feature/other")), json.dumps(dict(data, slug="other")),
                    json.dumps(dict(data, start_commit=sha(owner))), json.dumps(dict(data, needs_design=0))):
        file.write_text(content)
        rejected(exe, owner, "invalid_delivery", "--review-strategy", "partition")
    file.unlink()
    file.mkdir()
    rejected(exe, owner, "invalid_delivery", "--review-strategy", "partition")
    file.rmdir()
    rejected(exe, owner, "invalid_delivery", "--review-strategy", "partition")
    git(owner, "add", "--", str(file))
    rejected(exe, owner, "invalid_delivery", "--review-strategy", "partition")


@pytest.mark.parametrize("kind", ["release", "hotfix", "named"])
def test_archive_is_a_candidate_even_after_staged_removal(python_exe, tmp_path, kind):
    repo = local_repo(tmp_path)
    exe = python_exe
    obj = (write_release_objectives if kind == "release" else write_work_objectives)(tmp_path)
    options = ["--name", "repair"] if kind == "named" else []
    started = payload(mdf(exe, "start", "--repo", str(repo), "--kind", "hotfix" if kind == "named" else kind,
                          "--version", "1.2.1", *options, "--objectives-file", str(obj)))
    owner = Path(started["worktree"])
    root, _ = delivery_state.locate(owner)
    archive = owner / "changes/1.2.1"
    archive.mkdir()
    saved = archive / "delivery.json"
    saved.write_bytes((root / "delivery.json").read_bytes())
    rejected(exe, owner, "invalid_delivery", "--review-strategy", "replicate" if kind == "release" else "partition")
    saved.unlink()
    archive.rmdir()
    root.rename(archive)
    commit(owner)
    accepted(exe, owner, archive, "--dev-strategy", "partition")
    saved.unlink()
    git(owner, "add", "--", str(saved))
    rejected(exe, owner, "invalid_delivery", "--code-review-model", "new")


def test_actual_config_only_and_failed_head_read(python_exe, tmp_path, monkeypatch):
    repo = local_repo(tmp_path)
    source = "bugfix/bug-CD34"
    git(repo, "checkout", "-b", source)
    write_roster_config(repo, source, freeze_roster("bugfix"))
    assert "delivery.json" not in git(repo, "ls-tree", "-r", "--name-only", "HEAD", "--", "changes").stdout
    assert not list((repo / "changes").rglob("delivery.json"))
    original = delivery_state.git
    calls = []

    def unavailable(directory, *args, **kwargs):
        if args[0] == operation:
            calls.append(args)
            return SimpleNamespace(returncode=128, stdout="", stderr="无法解析 HEAD")
        return original(directory, *args, **kwargs)

    for operation in ("rev-parse", "ls-tree"):
        calls.clear()
        with monkeypatch.context() as patch:
            patch.setattr(delivery_state, "git", unavailable)
            rejected(python_exe, repo, "invalid_delivery", "--code-review-model", "new")
            assert calls
    updated = accepted(python_exe, repo, None, "--review-strategy", "partition", "--code-review-model", "new")
    assert updated["models"] == {"code-review": "new"} and updated["review_strategy"] == "partition"
    assert not list((repo / "changes").rglob("delivery.json")) and not list((repo / "changes").rglob("objectives.md"))


def test_named_hotfix_does_not_modify_prior_instance(python_exe, tmp_path):
    repo = local_repo(tmp_path)
    old = repo / "changes/1.2.1/delivery.json"
    old.parent.mkdir(parents=True)
    old.write_text(json.dumps(dict(branch="hotfix/repair", slug="repair", version="1.2.1",
                                   start_commit=sha(repo), roster=freeze_roster("hotfix"), needs_design=False)))
    commit(repo)
    started = payload(mdf(python_exe, "start", "--repo", str(repo), "--kind", "hotfix", "--name", "repair",
                          "--objectives-file", str(write_work_objectives(tmp_path))))
    owner = Path(started["worktree"])
    root = owner / "changes/unreleased/repair"
    accepted(python_exe, owner, root, "--dev-strategy", "partition")
    assert (owner / old.relative_to(repo)).read_bytes() == old.read_bytes()
    (root / "delivery.json").unlink()
    rejected(python_exe, owner, "invalid_delivery", "--code-review-model", "new")


@pytest.mark.parametrize("change", ["removed", "staged", "moved"])
def test_second_clone_checks_current_hotfix_before_updating_archive(python_exe, tmp_path, change):
    repo = local_repo(tmp_path)
    source = "hotfix/repair"
    old = repo / "changes/1.2.1/delivery.json"
    old.parent.mkdir(parents=True)
    old.write_text(json.dumps(dict(branch=source, slug="repair", version="1.2.1", start_commit=sha(repo),
                                   roster=freeze_roster("hotfix"), needs_design=False)))
    commit(repo)
    payload(mdf(python_exe, "start", "--repo", str(repo), "--kind", "hotfix", "--name", "repair",
                "--version", "1.2.2", "--objectives-file", str(write_work_objectives(tmp_path))))
    other = tmp_path / "clone"
    git(tmp_path, "clone", "--no-local", "--branch", source, str(repo), str(other))
    assert "mdf-start-commit" not in git(other, "config", "--local", "--list").stdout
    current = other / "changes/unreleased/repair/delivery.json"
    previous = other / old.relative_to(repo)
    assert json.loads(current.read_text())["start_commit"] != json.loads(previous.read_text())["start_commit"]
    if change == "moved":
        target = other / "changes/1.2.2"
        current.parent.rename(target)
        git(other, "add", "--all")
        assert accepted(python_exe, other, target, "--code-review-model", "new")["models"] == {"code-review": "new"}
    else:
        current.unlink()
        if change == "staged":
            git(other, "add", "--", str(current))
        rejected(python_exe, other, "invalid_delivery", "--code-review-model", "new")
    assert previous.read_bytes() == old.read_bytes()
