"""常见 checkout 直接读取 Git 路径，特殊布局与覆写交由 Git。"""
from pathlib import Path

import pytest

from mdf_core.foundation.errors import MDFError
from mdf_core.workspace import gitutil
from mdf_test_support import git
from support_delivery import local_repo


def rev_parse_dirs(repo):
    return tuple(Path(git(repo, "rev-parse", "--path-format=absolute", flag).stdout.strip()).resolve()
                 for flag in ("--git-dir", "--git-common-dir"))


@pytest.mark.parametrize("linked", [False, True])
def test_resolve_checkout_dirs_without_git(tmp_path, monkeypatch, linked):
    repo = local_repo(tmp_path)
    if linked:
        work = tmp_path / "linked"
        git(repo, "worktree", "add", "--detach", str(work))
    else:
        work = repo
    expected = rev_parse_dirs(work)
    monkeypatch.setattr(gitutil, "run", lambda *a, **kw: pytest.fail("普通 checkout 不应启动 Git"))
    assert gitutil.resolve_git_dirs(work) == expected
    assert gitutil.git_directory(work) == expected[0]
    assert gitutil.git_common_dir(work) == expected[1]
    assert gitutil.primary_worktree(work) == repo


@pytest.mark.parametrize("layout", ["bare", "subdir", "override", "symlink"])
def test_special_dirs_fall_back_to_git(tmp_path, monkeypatch, layout):
    repo = tmp_path / "repo"
    repo.mkdir()
    if layout == "bare":
        git(repo, "init", "--bare")
    else:
        git(repo, "init")
        if layout == "subdir":
            repo = repo / "nested"
            repo.mkdir()
        elif layout == "override":
            other = tmp_path / "other.git"
            git(repo, "init", "--bare", str(other))
            monkeypatch.setenv("GIT_DIR", str(other))
        else:
            target = tmp_path / "moved"
            (repo / ".git").rename(target)
            (repo / ".git").symlink_to(target, target_is_directory=True)
    assert gitutil.resolve_git_dirs(repo) is None
    assert (gitutil.git_directory(repo), gitutil.git_common_dir(repo)) == rev_parse_dirs(repo)


def assert_falls_back_to_git_error(repo):
    assert gitutil.resolve_git_dirs(repo) is None
    for lookup in (gitutil.git_directory, gitutil.git_common_dir):
        with pytest.raises(MDFError) as failure:
            lookup(repo)
        assert failure.value.code == "command_failed"


@pytest.mark.parametrize("content", [b"gitdir: a\0b", b"gitdir: a\nextra", b"gitdir: ", b"gitdir:a", b"\xff"])
def test_malformed_gitfile_preserves_command_error(tmp_path, content):
    (tmp_path / ".git").write_bytes(content)
    assert_falls_back_to_git_error(tmp_path)


@pytest.mark.parametrize("layout", ["directory", "gitfile", "linked"])
def test_missing_objects_preserves_command_error(tmp_path, layout):
    dotgit = tmp_path / ".git"
    directory = dotgit
    if layout != "directory":
        directory = tmp_path / "gitdir"
        dotgit.write_text("gitdir: gitdir\n")
    directory.mkdir()
    (directory / "HEAD").write_text("ref: refs/heads/master\n")
    if layout == "linked":
        (tmp_path / "common").mkdir()
        (directory / "commondir").write_text("../common\n")
    assert_falls_back_to_git_error(tmp_path)
