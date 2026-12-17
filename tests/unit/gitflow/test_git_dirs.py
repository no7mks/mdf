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


def test_current_branch_tracks_linked_loose_packed_and_detached(tmp_path, monkeypatch):
    repo = local_repo(tmp_path)
    work = tmp_path / 'linked'
    git(repo, 'worktree', 'add', '-b', 'feature/alpha', str(work))
    gitutil.require_git_root(work)
    gitutil.require_git_root(repo)
    with monkeypatch.context() as patch:
        patch.setattr(gitutil, 'run', lambda *a, **kw: pytest.fail('loose ref 不应启动 Git'))
        assert gitutil.current_branch(work) == 'feature/alpha'
        git(work, 'checkout', '-b', 'feature/beta')
        assert gitutil.current_branch(work) == 'feature/beta'
        assert gitutil.current_branch(repo) == 'master'
    git(repo, 'pack-refs', '--all')
    assert gitutil.current_branch(work) == 'feature/beta'
    git(work, 'checkout', '--detach')
    with pytest.raises(MDFError) as failure:
        gitutil.current_branch(work)
    assert failure.value.code == 'detached_head'


def test_review_reads_are_scoped_to_worktree_and_replay(tmp_path, monkeypatch):
    repo = local_repo(tmp_path)
    work = tmp_path / 'linked'
    git(repo, 'worktree', 'add', '--detach', str(work))
    first = git(repo, 'rev-parse', 'HEAD').stdout.strip()
    fixed = ['git', 'rev-parse', '--verify', first + '^{commit}']
    live = ['git', 'rev-parse', '--verify', 'HEAD^{commit}']
    missing = ['git', 'rev-parse', '--verify', '0' * 40 + '^{commit}']
    calls = []
    original = gitutil.run_probe

    def count(cmd, **kwargs):
        calls.append((kwargs['cwd'], cmd))
        return original(cmd, **kwargs)

    monkeypatch.setattr(gitutil, 'run_probe', count)
    with gitutil.review_object_reads():
        gitutil.run(fixed, cwd=repo).stdout = 'modified'
        assert gitutil.run(live, cwd=repo).stdout.strip() == first
        git(repo, 'commit', '--allow-empty', '-m', 'test: 推进 HEAD')
        with gitutil.review_object_reads():
            assert gitutil.run(fixed, cwd=repo).stdout.strip() == first
            assert gitutil.run(live, cwd=repo).stdout.strip() != first
            assert gitutil.run(fixed, cwd=work).stdout.strip() == first
            assert gitutil.run(missing, cwd=repo, check=False).returncode
            with pytest.raises(MDFError):
                gitutil.run(missing, cwd=repo)
    assert gitutil.run(fixed, cwd=repo).stdout.strip() == first
    assert calls == [(repo, fixed), (repo, live), (repo, live), (work, fixed), (repo, missing), (repo, missing), (repo, fixed)]
