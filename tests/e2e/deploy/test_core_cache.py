"""项目里只有一份 MDF 本体，升级替换它，失败时不动 current。"""
from __future__ import annotations

import hashlib
import json
import os
import shlex
import shutil
import sys
from pathlib import Path

import pytest

from launcher_support import (
    SKILL,
    assert_pointer,
    core_dir,
    error,
    invoke,
    payload,
    upstream,
)
from mdf_test_support import git, init_git


def head(repo: Path) -> str:
    return git(repo, "rev-parse", "HEAD").stdout.strip()


def commit_all(repo: Path, message: str) -> None:
    git(repo, "add", "--all")
    git(repo, "commit", "-m", message)


def add_entry_bytecode(entry: Path) -> Path:
    cache = entry / "scripts/mdf_core/__pycache__/cli.cpython-314.pyc"
    cache.parent.mkdir(parents=True)
    cache.write_bytes(b"bytecode")
    return cache


def launcher_of(source: Path) -> Path:
    return source / "skills/mdf/scripts/mdf_launcher.py"


def upgrade(home: Path, source: Path, repo: Path, commit: str, *, dry_run: bool = False, cwd: Path | None = None):
    args = [
        sys.executable, "-B", str(launcher_of(source)), "upgrade",
        "--source", str(source), "--repo", str(repo),
    ]
    if dry_run:
        args.append("--dry-run")
    else:
        args.extend(["--expected-commit", commit])
    return invoke(home, args, cwd=cwd or repo)


def tree_hash(path: Path) -> str:
    digest = hashlib.sha256()
    for item in sorted(path.rglob("*")):
        if item.is_file() and not item.is_symlink():
            digest.update(item.relative_to(path).as_posix().encode())
            digest.update(item.read_bytes())
    return digest.hexdigest()


def test_first_install_keeps_one_untracked_copy(tmp_path: Path) -> None:
    home = tmp_path / "home"
    source = upstream(tmp_path)
    repo = tmp_path / "repo"
    repo.mkdir()
    (repo / "README.md").write_text("app\n", encoding="utf-8")
    init_git(repo)
    commit = head(source)
    installed = payload(upgrade(home, source, repo, commit))
    current = core_dir(repo) / commit
    assert current.is_dir() and not current.is_symlink()
    assert (current / "references" / ".version").read_text(encoding="utf-8").startswith(commit)
    assert {path.name for path in core_dir(repo).iterdir()} == {commit, ".lock"}
    assert installed["root"] == str(current.resolve())
    status = git(repo, "status", "--porcelain", "-uall").stdout
    assert ".gitignore" in status
    assert ".mdf/" not in status
    assert list((repo / ".mdf" / "logs").glob("*-install-*.json"))
    assert not home.exists()
    assert "?? .agents/skills/mdf/SKILL.md" in status
    assert "?? .agents/skills/mdf/agents/openai.yaml" in status
    assert "?? .agents/skills/mdf/mdf_entry.py" in status
    assert_pointer(repo, commit, str(source))


def test_dry_run_does_not_create_current_or_gitignore(tmp_path: Path) -> None:
    home = tmp_path / "home"
    source = upstream(tmp_path)
    repo = tmp_path / "repo"
    repo.mkdir()
    (repo / "README.md").write_text("app\n", encoding="utf-8")
    init_git(repo)
    preview = payload(upgrade(home, source, repo, head(source), dry_run=True))
    assert preview["dry_run"] is True
    assert not core_dir(repo).exists()
    assert not (repo / ".gitignore").exists()
    assert not (repo / ".agents").exists()
    (source / "skills" / "mdf" / "SKILL.md").write_text("moved\n", encoding="utf-8")
    commit_all(source, "test: 上游前进")
    rejected = error(upgrade(home, source, repo, preview["new_commit"]))
    assert rejected["error"] == "upgrade_source_changed", rejected


def test_second_upgrade_updates_tracked_entry_and_drops_old_core(tmp_path: Path) -> None:
    home = tmp_path / "home"
    source = upstream(tmp_path)
    repo = tmp_path / "repo"
    repo.mkdir()
    (repo / "README.md").write_text("app\n", encoding="utf-8")
    init_git(repo)
    first = head(source)
    assert upgrade(home, source, repo, first).returncode == 0
    commit_all(repo, "test: 跟踪项目引导")
    entry = ".agents/skills/mdf"
    tracked = git(repo, "ls-files", "--stage", "--", entry).stdout
    assert len(tracked.splitlines()) == 3
    ignore = repo / ".gitignore"
    ignore.write_text(ignore.read_text(encoding="utf-8") + f"/{entry}/\n", encoding="utf-8")
    add_entry_bytecode(repo / entry)
    marker = core_dir(repo) / first / "OLD-MARKER"
    marker.write_text("old\n", encoding="utf-8")
    (source / "skills" / "mdf" / "SKILL.md").write_text("second\n", encoding="utf-8")
    commit_all(source, "test: 第二版")
    second = head(source)
    assert upgrade(home, source, repo, second).returncode == 0
    current = core_dir(repo) / second
    assert not (core_dir(repo) / first).exists()
    assert not marker.exists()
    assert (current / "references" / ".version").read_text(encoding="utf-8").startswith(second)
    assert {path.name for path in core_dir(repo).iterdir()} == {second, ".lock"}
    assert_pointer(repo, second, str(source))
    assert git(repo, "ls-files", "--stage", "--", entry).stdout == tracked
    assert f"/{entry}/" not in ignore.read_text(encoding="utf-8")
    assert git(repo, "diff", "--name-only").stdout.strip() == f"{entry}/mdf_entry.py"
    assert upgrade(home, source, repo, second).returncode == 0


def test_failed_self_check_leaves_current_unchanged(tmp_path: Path) -> None:
    home = tmp_path / "home"
    source = upstream(tmp_path)
    repo = tmp_path / "repo"
    repo.mkdir()
    (repo / "README.md").write_text("app\n", encoding="utf-8")
    init_git(repo)
    first = head(source)
    assert upgrade(home, source, repo, first).returncode == 0
    current = core_dir(repo) / first
    before = tree_hash(current)
    host_before = {
        path: path.read_bytes()
        for path in (repo / ".agents" / "skills" / "mdf").rglob("*")
        if path.is_file()
    }
    (source / "skills" / "mdf" / "scripts" / "mdf.py").write_text(
        "import sys\nraise SystemExit(1)\n", encoding="utf-8",
    )
    commit_all(source, "test: 损坏入口")
    failed = error(upgrade(home, source, repo, head(source)))
    assert failed["error"] == "install_self_check_failed"
    assert tree_hash(current) == before
    assert not (core_dir(repo) / head(source)).exists()
    assert not list(core_dir(repo).glob(".staging-*"))
    host_after = {
        path: path.read_bytes()
        for path in (repo / ".agents" / "skills" / "mdf").rglob("*")
        if path.is_file()
    }
    assert host_after == host_before


def test_upgrade_from_source_replaces_a_broken_current(tmp_path: Path) -> None:
    home = tmp_path / "home"
    source = upstream(tmp_path)
    repo = tmp_path / "repo"
    repo.mkdir()
    (repo / "README.md").write_text("app\n", encoding="utf-8")
    init_git(repo)
    commit = head(source)
    assert upgrade(home, source, repo, commit).returncode == 0
    broken = core_dir(repo) / commit / "scripts" / "mdf_core" / "cli.py"
    broken.unlink()
    assert upgrade(home, source, repo, commit).returncode == 0
    assert broken.is_file()


def test_exchange_failure_keeps_current_and_drops_staging(tmp_path: Path, monkeypatch) -> None:
    import mdf_home
    home = tmp_path / "home"
    home.mkdir()
    monkeypatch.setenv("HOME", str(home))
    project = tmp_path / "repo"
    project.mkdir()
    payload_dir = tmp_path / "payload"
    shutil.copytree(SKILL, payload_dir, ignore=shutil.ignore_patterns("__pycache__", "*.pyc"))
    old = "a" * 40
    revision = "c" * 40
    source_url = "https://github.com/no7mks/mdf.git"
    assert mdf_home.install_payload(project, old, payload_dir, source_url)["revision"] == old
    before = tree_hash(core_dir(project) / old)
    host_before = (project / ".agents" / "skills" / "mdf" / "mdf_entry.py").read_bytes()
    real_rename = os.rename

    def fail_rename(src, dst):
        if Path(dst).name == revision:
            raise OSError("rename failed")
        real_rename(src, dst)

    monkeypatch.setattr(os, "rename", fail_rename)
    with pytest.raises(mdf_home.HomeError):
        mdf_home.install_payload(project, revision, payload_dir, source_url)
    assert tree_hash(core_dir(project) / old) == before
    assert not (core_dir(project) / revision).exists()
    assert not list(core_dir(project).glob(".staging-*"))
    assert (project / ".agents" / "skills" / "mdf" / "mdf_entry.py").read_bytes() == host_before


def test_host_pointer_replaces_the_whole_directory(tmp_path: Path) -> None:
    home = tmp_path / "home"
    source = upstream(tmp_path)
    repo = tmp_path / "repo"
    repo.mkdir()
    (repo / "README.md").write_text("app\n", encoding="utf-8")
    init_git(repo)
    leftover = repo / ".agents" / "skills" / "mdf" / "scripts"
    leftover.mkdir(parents=True)
    (leftover / "mdf_home.py").write_text("old\n", encoding="utf-8")
    commit = head(source)
    assert upgrade(home, source, repo, commit).returncode == 0
    assert_pointer(repo, commit, str(source))
    assert not leftover.exists()


def test_root_only_accepts_the_project_cache(tmp_path: Path) -> None:
    home = tmp_path / "home"
    source = upstream(tmp_path)
    repo = tmp_path / "repo"
    repo.mkdir()
    (repo / "README.md").write_text("app\n", encoding="utf-8")
    init_git(repo)
    commit = head(source)
    assert upgrade(home, source, repo, commit).returncode == 0
    current = core_dir(repo) / commit
    found = invoke(
        home, [sys.executable, "-B", str(current / "scripts" / "mdf_launcher.py"), "root"],
        cwd=repo,
    )
    assert found.returncode == 0
    assert found.stdout.strip() == str(current.resolve())
    rejected = error(invoke(
        home, [sys.executable, "-B", str(launcher_of(source)), "root"], cwd=repo,
    ))
    assert rejected["error"] == "mdf_core_invalid"


def test_repo_discovery_uses_the_current_worktree(tmp_path: Path) -> None:
    home = tmp_path / "home"
    source = upstream(tmp_path)
    repo = tmp_path / "repo"
    repo.mkdir()
    (repo / "README.md").write_text("app\n", encoding="utf-8")
    init_git(repo)
    nested = repo / "src"
    nested.mkdir()
    commit = head(source)
    rejected = error(upgrade(home, source, nested, commit))
    assert rejected["error"] == "upgrade_repo_invalid"
    found = payload(invoke(
        home, [sys.executable, "-B", str(launcher_of(source)), "upgrade",
               "--source", str(source), "--expected-commit", commit],
        cwd=nested,
    ))
    assert Path(found["repo"]) == repo.resolve()
    linked = tmp_path / "linked"
    git(repo, "worktree", "add", "--detach", str(linked))
    (linked / "src").mkdir()
    preview = payload(invoke(
        home, [sys.executable, "-B", str(launcher_of(source)), "upgrade",
               "--source", str(source), "--dry-run"],
        cwd=linked / "src",
    ))
    assert Path(preview["repo"]) == linked.resolve()
    assert not core_dir(linked).exists()
    outside = error(invoke(
        home, [sys.executable, "-B", str(launcher_of(source)), "upgrade", "--dry-run"],
        cwd=tmp_path,
    ))
    assert outside["error"] == "upgrade_repo_invalid"
    plain = tmp_path / "plain"
    plain.mkdir()
    plain_result = payload(upgrade(home, source, plain, commit))
    assert (core_dir(plain) / commit).is_dir()
    assert plain_result["repo"] == str(plain.resolve())


def test_linked_upgrade_publishes_entry_then_main_bootstraps_after_merge(tmp_path: Path) -> None:
    home = tmp_path / "home"
    source = upstream(tmp_path)
    repo = tmp_path / "repo"
    repo.mkdir()
    (repo / "README.md").write_text("app\n", encoding="utf-8")
    init_git(repo)
    first = head(source)
    payload(upgrade(home, source, repo, first))
    commit_all(repo, "test: 提交旧薄入口")
    entry = Path(".agents/skills/mdf/mdf_entry.py")
    linked = tmp_path / "linked"
    git(repo, "worktree", "add", "-b", "upgrade-test", str(linked))
    started = invoke(home, [sys.executable, "-B", str(linked / entry)], cwd=linked)
    assert started.stdout.strip() == str((core_dir(linked) / first).resolve()), started.stderr

    old_entry = (repo / entry).read_bytes()
    old_core = tree_hash(core_dir(repo) / first)
    source_marker = source / "skills/mdf/SKILL.md"
    source_marker.write_text("new MDF revision\n", encoding="utf-8")
    commit_all(source, "test: 推进 MDF 修订")
    second = head(source)
    result = payload(upgrade(home, source, linked, second, cwd=repo))
    assert result["root"] == str((core_dir(linked) / second).resolve())
    assert {path.name for path in core_dir(linked).iterdir()} == {second, ".lock"}
    assert_pointer(linked, second, str(source))
    started = invoke(home, [sys.executable, "-B", str(linked / entry)], cwd=linked)
    assert started.stdout.strip() == result["root"], started.stderr
    assert git(linked, "diff", "--cached", "--name-only").stdout == ""
    assert git(linked, "status", "--porcelain", "-uall").stdout.splitlines() == [f" M {entry.as_posix()}"]
    assert (repo / entry).read_bytes() == old_entry
    assert {path.name for path in core_dir(repo).iterdir()} == {first, ".lock"}
    assert tree_hash(core_dir(repo) / first) == old_core
    assert git(repo, "status", "--porcelain", "-uall").stdout == ""

    commit_all(linked, "test: 在分支升级薄入口")
    git(repo, "merge", "--no-ff", "upgrade-test")
    assert not (core_dir(repo) / second).exists()
    source_marker.write_text("later MDF revision\n", encoding="utf-8")
    commit_all(source, "test: 上游再次前进")
    started = invoke(home, [sys.executable, "-B", str(repo / entry)], cwd=repo)
    assert started.stdout.strip() == str((core_dir(repo) / second).resolve()), started.stderr
    assert {path.name for path in core_dir(repo).iterdir()} == {second, ".lock"}
    assert git(repo, "status", "--porcelain", "-uall").stdout == ""


def test_symlink_targets_are_rejected_before_any_write(tmp_path: Path) -> None:
    home = tmp_path / "home"
    source = upstream(tmp_path)
    repo = tmp_path / "repo"
    repo.mkdir()
    (repo / "README.md").write_text("app\n", encoding="utf-8")
    init_git(repo)
    outside = tmp_path / "outside"
    outside.mkdir()
    (repo / ".gitignore").symlink_to(outside / "ignore")
    failed = error(upgrade(home, source, repo, head(source)))
    assert failed["error"] == "managed_symlink"
    assert not (outside / "ignore").exists()
    assert not core_dir(repo).exists()
    (repo / ".gitignore").unlink()
    (repo / ".mdf" / "cache").mkdir(parents=True)
    (repo / ".mdf" / "cache").rmdir()
    (repo / ".mdf" / "cache").symlink_to(outside, target_is_directory=True)
    failed = error(upgrade(home, source, repo, head(source)))
    assert failed["error"] == "managed_symlink"
    assert list(outside.iterdir()) == []
    assert not (repo / ".gitignore").exists()


def test_removed_commands_are_argparse_errors(tmp_path: Path) -> None:
    home = tmp_path / "home"
    source = upstream(tmp_path)
    script = launcher_of(source)
    for args in (["restore"], ["upgrade", "--home", str(tmp_path)], ["info"]):
        result = invoke(home, [sys.executable, "-B", str(script), *args], cwd=tmp_path)
        assert result.returncode != 0
        assert "error:" in result.stderr


def test_mdf_home_is_ignored(tmp_path: Path) -> None:
    home = tmp_path / "home"
    source = upstream(tmp_path)
    repo = tmp_path / "repo"
    repo.mkdir()
    (repo / "README.md").write_text("app\n", encoding="utf-8")
    init_git(repo)
    decoy = tmp_path / "decoy"
    result = invoke(
        home, [sys.executable, "-B", str(launcher_of(source)), "upgrade",
               "--source", str(source), "--repo", str(repo),
               "--expected-commit", head(source)],
        cwd=repo, mdf_home=str(decoy),
    )
    assert result.returncode == 0
    assert not decoy.exists()
    assert (core_dir(repo) / head(source)).is_dir()


def test_detached_source_installs_that_commit(tmp_path: Path) -> None:
    home = tmp_path / "home"
    source = upstream(tmp_path)
    repo = tmp_path / "repo"
    repo.mkdir()
    (repo / "README.md").write_text("app\n", encoding="utf-8")
    init_git(repo)
    first = head(source)
    (source / "skills" / "mdf" / "SKILL.md").write_text("later\n", encoding="utf-8")
    commit_all(source, "test: 更新")
    git(source, "checkout", "--detach", first)
    installed = payload(upgrade(home, source, repo, first))
    text = (core_dir(repo) / first / "references" / ".version").read_text(encoding="utf-8")
    assert text.startswith(first)
    assert installed["revision"] == first


def test_dry_run_does_not_write_logs(tmp_path: Path) -> None:
    home = tmp_path / "home"
    source = upstream(tmp_path)
    repo = tmp_path / "repo"
    repo.mkdir()
    (repo / "README.md").write_text("app\n", encoding="utf-8")
    (repo / ".mdf").mkdir()
    init_git(repo)
    preview = payload(upgrade(home, source, repo, head(source), dry_run=True))
    assert preview["log"] is None
    assert not (repo / ".mdf" / "logs").exists()
    assert not core_dir(repo).exists()


def test_project_entry_parent_symlink_is_not_followed(tmp_path: Path) -> None:
    home = tmp_path / "home"
    source = upstream(tmp_path)
    repo = tmp_path / "repo"
    repo.mkdir()
    outside = tmp_path / "outside"
    outside.mkdir()
    (repo / ".agents").symlink_to(outside, target_is_directory=True)
    failed = error(upgrade(home, source, repo, head(source)))
    assert failed["error"] == "managed_symlink"
    assert not core_dir(repo).exists()
    assert not home.exists()
    assert list(outside.iterdir()) == []


def test_install_preserves_tracked_entry_files(tmp_path: Path) -> None:
    home = tmp_path / "home"
    source = upstream(tmp_path)
    repo = tmp_path / "repo"
    skill = repo / ".agents/skills/mdf/SKILL.md"
    skill.parent.mkdir(parents=True)
    skill.write_text("tracked skill", encoding="utf-8")
    init_git(repo)
    failed = error(upgrade(home, source, repo, head(source)))
    assert failed["error"] == "entry_tracked"
    assert skill.read_text(encoding="utf-8") == "tracked skill"
    assert not core_dir(repo).exists()
    assert git(repo, "status", "--porcelain").stdout == ""


@pytest.mark.parametrize("change", ["staged", "ignored", "untracked", "symlink"])
def test_upgrade_preserves_local_changes_to_tracked_entry(tmp_path: Path, change: str) -> None:
    home = tmp_path / "home"
    source = upstream(tmp_path)
    repo = tmp_path / "repo"
    repo.mkdir()
    (repo / ".gitignore").write_text("**/mdf_core/__pycache__/\n", encoding="utf-8")
    init_git(repo)
    first = head(source)
    payload(upgrade(home, source, repo, first))
    commit_all(repo, "test: 跟踪项目引导")
    entry = repo / ".agents/skills/mdf"
    cache = add_entry_bytecode(entry)
    changed = {
        "staged": entry / "SKILL.md",
        "ignored": cache.parent / "本地 note.txt",
        "untracked": entry / "__pycache__/local.pyc",
        "symlink": cache.parent / "linked.pyc",
    }[change]
    changed.parent.mkdir(exist_ok=True)
    if change == "symlink":
        changed.symlink_to(repo / "README.md")
    else:
        changed.write_text("local edit\n", encoding="utf-8")
    if change == "staged":
        git(repo, "add", "--", str(changed.relative_to(repo)))
    index = git(repo, "ls-files", "--stage").stdout
    git(source, "commit", "--allow-empty", "-m", "test: 发布下一版")
    second = head(source)

    failed = error(upgrade(home, source, repo, second))
    assert failed["error"] == "entry_dirty"
    assert str(changed.relative_to(repo)) in failed["message"]
    assert str(cache.relative_to(repo)) not in failed["message"]
    if change == "symlink":
        assert changed.readlink() == repo / "README.md"
    else:
        assert changed.read_text(encoding="utf-8") == "local edit\n"
    assert cache.read_bytes() == b"bytecode"
    assert git(repo, "ls-files", "--stage").stdout == index
    assert (core_dir(repo) / first).is_dir()
    assert not (core_dir(repo) / second).exists()


def test_file_current_is_replaced_without_staging(tmp_path: Path, monkeypatch) -> None:
    import mdf_home
    home = tmp_path / "home"
    home.mkdir()
    monkeypatch.setenv("HOME", str(home))
    project = tmp_path / "repo"
    project.mkdir()
    payload_dir = tmp_path / "payload"
    shutil.copytree(SKILL, payload_dir, ignore=shutil.ignore_patterns("__pycache__", "*.pyc"))
    revision = "d" * 40
    mdf_home.install_payload(project, revision, payload_dir, "https://github.com/no7mks/mdf.git")
    current = core_dir(project) / revision
    shutil.rmtree(current)
    current.write_text("broken\n", encoding="utf-8")
    mdf_home.install_payload(project, revision, payload_dir, "https://github.com/no7mks/mdf.git")
    assert current.is_dir()
    assert (current / "scripts" / "mdf.py").is_file()
    assert not list(core_dir(project).glob(".staging-*"))


def test_root_rejects_symlink_into_the_cache(tmp_path: Path, monkeypatch) -> None:
    import mdf_home
    home = tmp_path / "home"
    home.mkdir()
    monkeypatch.setenv("HOME", str(home))
    project = tmp_path / "repo"
    project.mkdir()
    payload_dir = tmp_path / "payload"
    shutil.copytree(SKILL, payload_dir, ignore=shutil.ignore_patterns("__pycache__", "*.pyc"))
    revision = "e" * 40
    mdf_home.install_payload(project, revision, payload_dir, "https://github.com/no7mks/mdf.git")
    current = core_dir(project) / revision
    via = tmp_path / "via"
    via.symlink_to(project, target_is_directory=True)
    found = mdf_home.core_of_launcher(via / ".mdf/cache/mdf-core" / revision / "scripts/mdf_launcher.py")
    assert found == current.resolve()
    real = tmp_path / "real-core"
    shutil.move(str(current), real)
    current.symlink_to(real, target_is_directory=True)
    with pytest.raises(mdf_home.HomeError) as info:
        mdf_home.core_of_launcher(current / "scripts" / "mdf_launcher.py")
    assert info.value.code == "mdf_core_invalid"


def test_leftover_staging_is_removed(tmp_path: Path) -> None:
    home = tmp_path / "home"
    source = upstream(tmp_path)
    repo = tmp_path / "repo"
    repo.mkdir()
    (repo / "README.md").write_text("app\n", encoding="utf-8")
    init_git(repo)
    stale = core_dir(repo) / ".staging-x"
    stale.mkdir(parents=True)
    (stale / "junk").write_text("x\n", encoding="utf-8")
    commit = head(source)
    other = core_dir(repo) / ("b" * 40)
    other.mkdir()
    (other / "old").write_text("old\n", encoding="utf-8")
    assert upgrade(home, source, repo, commit).returncode == 0
    assert not stale.exists()
    assert not other.exists()
    assert {path.name for path in core_dir(repo).iterdir()} == {commit, ".lock"}


def test_missing_revision_dir_is_installed_on_start(tmp_path: Path) -> None:
    home = tmp_path / "home"
    source = upstream(tmp_path)
    repo = tmp_path / "repo"
    repo.mkdir()
    (repo / "README.md").write_text("app\n", encoding="utf-8")
    init_git(repo)
    commit = head(source)
    assert upgrade(home, source, repo, commit).returncode == 0
    entry = repo / ".agents/skills/mdf/mdf_entry.py"
    shutil.rmtree(core_dir(repo) / commit)
    other = tmp_path / "other"
    other.mkdir()
    started = invoke(home, [sys.executable, "-B", str(entry)], cwd=other)
    assert started.returncode == 0, started.stderr
    assert started.stdout.strip() == str((core_dir(repo) / commit).resolve())
    assert {path.name for path in core_dir(repo).iterdir()} == {commit, ".lock"}
    assert list(other.iterdir()) == []


@pytest.mark.parametrize(
    "main_cache", ["same-revision", "other-revision", "wrong-marker", "broken-core", "empty-launcher", "fresh-clone"],
)
def test_tracked_entry_installs_pinned_core_on_checkout(tmp_path: Path, main_cache: str) -> None:
    home = tmp_path / "home"
    source = upstream(tmp_path)
    revision = head(source)
    repo = tmp_path / "main worktree"
    repo.mkdir()
    (repo / "README.md").write_text("app\n", encoding="utf-8")
    init_git(repo)
    payload(upgrade(home, source, repo, revision))
    commit_all(repo, "test: 提交薄入口")
    (source / "skills/mdf/SKILL.md").write_text("new upstream HEAD\n", encoding="utf-8")
    commit_all(source, "test: 推进上游 HEAD")

    cached = core_dir(repo) / revision
    original_skill = (cached / "SKILL.md").read_bytes()
    if main_cache == "same-revision":
        source.rename(tmp_path / "offline")
    elif main_cache == "other-revision":
        newer = head(source)
        installed = cached.rename(core_dir(repo) / newer)
        (installed / "references/.version").write_text(f"{newer}\n", encoding="utf-8")
        (installed / "SKILL.md").write_text("newer cached revision\n", encoding="utf-8")
    elif main_cache == "wrong-marker":
        (cached / "references/.version").write_text(f"{head(source)}\n", encoding="utf-8")
        (cached / "SKILL.md").write_text("mismatched cache\n", encoding="utf-8")
    elif main_cache == "broken-core":
        (cached / "scripts/mdf.py").write_text("raise SystemExit(1)\n", encoding="utf-8")
    else:
        (cached / "scripts/mdf_launcher.py").write_text("", encoding="utf-8")

    worktree = tmp_path / "checkout"
    if main_cache == "fresh-clone":
        git(tmp_path, "clone", "--no-local", str(repo), str(worktree))
    else:
        git(repo, "worktree", "add", "--detach", str(worktree), head(repo))
    entry_dir = ".agents/skills/mdf"
    tracked = git(worktree, "ls-files", "--stage", "--", entry_dir).stdout
    assert len(tracked.splitlines()) == 3
    assert not (worktree / ".mdf/cache").exists()

    started = invoke(home, [sys.executable, "-B", f"{entry_dir}/mdf_entry.py"], cwd=worktree)
    assert started.returncode == 0, started.stderr
    root = core_dir(worktree) / revision
    assert started.stdout.strip() == str(root.resolve())
    assert (root / "references/.version").read_text(encoding="utf-8").strip() == revision
    if main_cache == "same-revision":
        (cached / "SKILL.md").write_text("changed after install\n", encoding="utf-8")
    assert (root / "SKILL.md").read_bytes() == original_skill
    skill = (worktree / entry_dir / "SKILL.md").read_text(encoding="utf-8")
    command = shlex.split(skill.split("```bash\n", 1)[1].split("```", 1)[0])
    assert command[0] == "python3"
    from_skill = invoke(home, [sys.executable, *command[1:]], cwd=worktree / entry_dir)
    assert from_skill.returncode == 0, from_skill.stderr
    assert from_skill.stdout.strip() == str(root.resolve())
    info = payload(invoke(home, [sys.executable, "-B", str(root / "scripts/mdf.py"), "info"], cwd=worktree))
    assert info["revision"] == revision
    assert info["mdf_root"] == str(root.resolve())

    assert git(worktree, "ls-files", "--stage", "--", entry_dir).stdout == tracked
    assert git(worktree, "status", "--porcelain", "--untracked-files=all").stdout == ""
    logs = list((worktree / ".mdf/logs").glob("*-install-*.json"))
    assert logs
    for path in (root / "scripts/mdf.py", logs[0], worktree / ".mdf/reports/probe", worktree / ".mdf/tmp/probe"):
        assert git(worktree, "check-ignore", "-v", str(path.relative_to(worktree))).stdout.startswith(".gitignore:")


def test_project_upgrade_keeps_other_project_revision(tmp_path: Path) -> None:
    home = tmp_path / "home"
    source = upstream(tmp_path)
    first = head(source)
    left = tmp_path / "left"
    right = tmp_path / "right"
    for repo in (left, right):
        repo.mkdir()
        (repo / "README.md").write_text("app\n", encoding="utf-8")
        init_git(repo)
        assert upgrade(home, source, repo, first).returncode == 0
    (source / "skills" / "mdf" / "SKILL.md").write_text("second\n", encoding="utf-8")
    commit_all(source, "test: 第二版")
    second = head(source)
    assert upgrade(home, source, left, second).returncode == 0
    (source / "skills" / "mdf" / "SKILL.md").write_text("third\n", encoding="utf-8")
    commit_all(source, "test: 第三版")
    assert_pointer(left, second, str(source))
    assert_pointer(right, first, str(source))
    entry = right / ".agents/skills/mdf/mdf_entry.py"
    shutil.rmtree(core_dir(right) / first)
    started = invoke(home, [sys.executable, "-B", str(entry)], cwd=right)
    assert started.returncode == 0, started.stderr
    assert started.stdout.strip() == str((core_dir(right) / first).resolve())
    assert {path.name for path in core_dir(right).iterdir()} == {first, ".lock"}


def test_failed_publish_keeps_new_core_and_retry_only_publishes(tmp_path: Path, monkeypatch) -> None:
    import mdf_home
    home = tmp_path / "home"
    home.mkdir()
    monkeypatch.setenv("HOME", str(home))
    project = tmp_path / "repo"
    project.mkdir()
    payload_dir = tmp_path / "payload"
    shutil.copytree(SKILL, payload_dir, ignore=shutil.ignore_patterns("__pycache__", "*.pyc"))
    source_url = "https://github.com/no7mks/mdf.git"
    old = "a" * 40
    new = "b" * 40
    mdf_home.install_payload(project, old, payload_dir, source_url)
    host_before = (project / ".agents" / "skills" / "mdf" / "mdf_entry.py").read_bytes()

    def fail_exchange(_src, _dest):
        raise OSError("引导目录交换失败")

    with monkeypatch.context() as patch:
        patch.setattr(mdf_home, "_exchange", fail_exchange)
        with pytest.raises(mdf_home.HomeError) as info:
            mdf_home.install_payload(project, new, payload_dir, source_url)
    assert info.value.code == "host_update_failed"
    assert (core_dir(project) / new / "scripts" / "mdf.py").is_file()
    assert (core_dir(project) / old).is_dir()
    assert (project / ".agents" / "skills" / "mdf" / "mdf_entry.py").read_bytes() == host_before
    assert not list((project / ".agents" / "skills").glob(".host-stage-*"))
    marker = core_dir(project) / new / "MARKER"
    marker.write_text("keep\n", encoding="utf-8")
    inode = (core_dir(project) / new).stat().st_ino
    calls = []
    real_copy = shutil.copytree

    def spy_copy(*args, **kwargs):
        calls.append(args)
        return real_copy(*args, **kwargs)

    monkeypatch.setattr(shutil, "copytree", spy_copy)
    mdf_home.install_payload(project, new, payload_dir, source_url)
    assert calls == []
    assert marker.read_text(encoding="utf-8") == "keep\n"
    assert (core_dir(project) / new).stat().st_ino == inode
    text = (project / ".agents" / "skills" / "mdf" / "mdf_entry.py").read_text(encoding="utf-8")
    assert f"REVISION = {json.dumps(new)}" in text
    assert not (core_dir(project) / old).exists()


def test_unrendered_entry_template_refuses(tmp_path: Path) -> None:
    result = invoke(
        tmp_path / "home",
        [sys.executable, "-B", str(SKILL / "assets" / "host" / "mdf_entry.py")],
        cwd=tmp_path,
    )
    assert result.returncode != 0
    assert '"error": "entry_unrendered"' in result.stderr
    assert not (tmp_path / ".mdf").exists()


@pytest.mark.parametrize("linked_root", [False, True])
def test_start_installs_core_before_hook_offline(python_exe, linked_root, tmp_path: Path) -> None:
    from mdf_test_support import mdf
    from support_delivery import local_repo

    repo = local_repo(tmp_path)
    if linked_root:
        target = tmp_path / "linked"
        target.mkdir()
        repo.with_name(repo.name + "-worktrees").symlink_to(target, target_is_directory=True)
    git(repo, "checkout", "develop")
    source = upstream(tmp_path)
    revision = head(source)
    payload(upgrade(tmp_path / "home", source, repo, revision))
    source.rename(tmp_path / "offline")
    hook = repo / "check-core.sh"
    hook.write_text(f"#!/bin/sh\ntest -f .mdf/cache/mdf-core/{revision}/scripts/mdf.py\n")
    hook.chmod(0o755)
    manifest = repo / ".mdf/manifest.yaml"
    manifest.write_text(manifest.read_text() +
                        "\nhooks:\n  post-start:\n    type: command\n    path: check-core.sh\n")
    commit_all(repo, "test: 提交薄入口和 hook")
    objectives = tmp_path / "objectives.md"
    objectives.write_text("# 目标\n\n- needs_design: yes\n\n测试 hook。\n\n## 步骤\n\n- [ ] design\n")
    result = payload(mdf(python_exe, "start", "--repo", str(repo), "--kind", "feature",
                         "--proposal", "prp-0001", "--objectives-file", str(objectives)))
    assert result["hook"]["status"] == "success"
    for role in ("qa", "dev"):
        work, = result["roles"][role]
        assert (core_dir(Path(work["worktree"])) / revision / "scripts/mdf.py").is_file()


@pytest.mark.parametrize("failure", ["owner", "dev"])
def test_start_discards_worktrees_on_entry_failure(python_exe, tmp_path, failure):
    from mdf_test_support import mdf
    from support_delivery import local_repo

    repo = local_repo(tmp_path)
    git(repo, "checkout", "develop")
    entry = repo / ".agents/skills/mdf/mdf_entry.py"
    entry.parent.mkdir(parents=True, exist_ok=True)
    trace = tmp_path / "trace"
    entry.write_text(
        "from pathlib import Path\n"
        f"with open({str(trace)!r}, 'a') as log: print(Path.cwd(), file=log)\n"
        f"raise SystemExit(1 if {failure!r} == 'owner' or Path.cwd().parents[1].name == 'dev' else 0)\n"
    )
    commit_all(repo, "test: 注入入口失败")
    obj = tmp_path / "objectives.md"
    obj.write_text("# 目标\n\n- needs_design: yes\n\n测试回滚。\n\n## 步骤\n\n- [ ] design\n")
    before = git(repo, "worktree", "list", "--porcelain").stdout
    refs = git(repo, "show-ref", "--heads").stdout
    result = mdf(python_exe, "start", "--repo", str(repo), "--kind", "feature",
                 "--proposal", "prp-0001", "--objectives-file", str(obj))
    assert error(result)["error"] == "command_failed"
    paths = trace.read_text().splitlines()
    assert len(paths) == (1 if failure == "owner" else 3)
    assert all(not Path(path).exists() for path in paths)
    assert git(repo, "worktree", "list", "--porcelain").stdout == before
    assert git(repo, "show-ref", "--heads").stdout == refs
