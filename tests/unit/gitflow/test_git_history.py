"""批量 history 与逐路径 Git 的结果一致，复杂 history 保留精确查询。"""
from concurrent.futures import ThreadPoolExecutor

from mdf_test_support import *  # noqa: F403


def commit(repo, message="test: 更新样本"):
    git(repo, "add", "--all")
    git(repo, "commit", "--allow-empty", "-m", message)
    return git(repo, "rev-parse", "HEAD").stdout.strip()


def assert_equivalent(repo, names):
    from mdf_core.workspace.gitutil import GitPathIndex, git_last_commit

    index = GitPathIndex(repo, batch_history=True)
    paths = [repo / name for name in names]
    expected = [git_last_commit(repo, path) for path in paths]
    with ThreadPoolExecutor(max_workers=4) as pool:
        assert list(pool.map(index.last_commit, paths)) == expected
    return index


def test_bulk_history_handles_paths_directories_renames_and_empty_commits(tmp_path):
    from mdf_core.workspace.git_history import recent_path_commits

    repo = copy_fixture(tmp_path)
    names = ["src/空 格.py", "src/tab\tfile.py", "src/line\nfile.py", "src/cr\r\nfile.py", "src/renamed.py"]
    for name in names:
        (repo / name).write_text("VALUE = 1\n")
    init_git(repo)
    git(repo, "mv", "src/renamed.py", "src/destination.py")
    commit(repo)
    (repo / "src/service.py").unlink()
    deleted = commit(repo)
    commit(repo, "test: 空提交")
    index = assert_equivalent(repo, names + ["src", ".", "src/service.py", "src/destination.py", "src/absent.py"])
    assert index.last_commit(repo / "src/service.py") == deleted
    assert recent_path_commits(repo)["src/service.py"] == deleted


def test_bulk_history_does_not_treat_pathspec_as_literal(tmp_path):
    repo = copy_fixture(tmp_path)
    for name in ("src/literal*.py", "src/literal-other.py", "src/file[1].py", "src/file1.py"):
        (repo / name).write_text("VALUE = 1\n")
    init_git(repo)
    (repo / "src/literal-other.py").write_text("VALUE = 2\n")
    (repo / "src/file1.py").write_text("VALUE = 2\n")
    commit(repo)
    assert_equivalent(repo, ["src/literal*.py", "src/file[1].py", "src/file?.py"])


@pytest.mark.parametrize("merge_kind", ["normal", "ours", "conflict"])
def test_bulk_history_preserves_merge_simplification(tmp_path, merge_kind):
    from mdf_core.workspace.git_history import recent_path_commits

    repo = copy_fixture(tmp_path)
    init_git(repo)
    main = git(repo, "branch", "--show-current").stdout.strip()
    git(repo, "checkout", "-b", "side")
    (repo / "src/service.py").write_text("SIDE = 1\n")
    commit(repo)
    git(repo, "checkout", main)
    if merge_kind == "conflict":
        (repo / "src/service.py").write_text("MAIN = 1\n")
    else:
        (repo / "src/main.py").write_text("MAIN = 1\n")
    commit(repo)
    if merge_kind == "conflict":
        result = run(["git", "merge", "--no-ff", "side", "-m", "test: 合并"], cwd=repo)
        assert result.returncode != 0
        (repo / "src/service.py").write_text("RESOLVED = 1\n")
        commit(repo)
    else:
        extra = ["-s", "ours"] if merge_kind == "ours" else []
        git(repo, "merge", "--no-ff", *extra, "side", "-m", "test: 合并")
    assert recent_path_commits(repo) == {}
    assert_equivalent(repo, ["src/service.py", "src/main.py", "src", "."])
    (repo / "src/after.py").write_text("AFTER = 1\n")
    tip = commit(repo)
    assert recent_path_commits(repo) == {"src/after.py": tip, "src": tip, ".": tip}
    assert_equivalent(repo, ["src/after.py", "src/service.py", "src/main.py", "src", "."])


def test_bulk_history_is_bounded_and_old_paths_fall_back(tmp_path):
    from mdf_core.workspace.git_history import recent_path_commits

    repo = copy_fixture(tmp_path)
    init_git(repo)
    for _ in range(65):
        git(repo, "commit", "--allow-empty", "-m", "test: 空提交")
    assert recent_path_commits(repo) == {}
    assert_equivalent(repo, ["src/service.py", "src", "."])


def test_bulk_history_is_loaded_once_for_parallel_paths(monkeypatch, tmp_path):
    from mdf_core.workspace import git_history, gitutil

    calls = []
    paths = [tmp_path / f"src/{i}.py" for i in range(20)]

    def batch(repo):
        calls.append(repo)
        return {path.relative_to(repo).as_posix(): "commit" for path in paths}

    monkeypatch.setattr(git_history, "recent_path_commits", batch)
    index = gitutil.GitPathIndex(tmp_path, batch_history=True)
    with ThreadPoolExecutor(max_workers=4) as pool:
        assert list(pool.map(index.last_commit, paths)) == ["commit"] * len(paths)
    assert calls == [tmp_path]


def test_bulk_failure_preserves_per_path_query(monkeypatch, tmp_path):
    from mdf_core.workspace import git_history, gitutil

    monkeypatch.setattr(git_history.subprocess, "run", lambda *a, **kw: subprocess.CompletedProcess([], 1, b"", b"error"))
    monkeypatch.setattr(gitutil, "git_last_commit", lambda repo, path: "exact-result")
    assert gitutil.GitPathIndex(tmp_path, batch_history=True).last_commit(tmp_path / "file") == "exact-result"


@pytest.mark.parametrize("ignore", ["none", "untracked", "dirty", "all"])
def test_bulk_history_preserves_gitlink_updates_under_diff_ignore(tmp_path, ignore):
    repo = copy_fixture(tmp_path)
    init_git(repo)
    initial = git(repo, "rev-parse", "HEAD").stdout.strip()
    (repo / "deps").mkdir()
    (repo / "deps/README.md").write_text("dependency\n")
    git(repo, "update-index", "--add", "--cacheinfo", f"160000,{initial},deps/sub")
    git(repo, "add", "deps/README.md")
    git(repo, "commit", "-m", "test: 添加依赖")
    dependency = git(repo, "rev-parse", "HEAD").stdout.strip()
    git(repo, "update-index", "--cacheinfo", f"160000,{dependency},deps/sub")
    git(repo, "commit", "-m", "test: 更新依赖")
    tip = git(repo, "rev-parse", "HEAD").stdout.strip()
    git(repo, "config", "diff.ignoreSubmodules", ignore)
    index = assert_equivalent(repo, ["deps/sub", "deps", "."])
    assert index.last_commit(repo / "deps") == tip


def assert_stream(repo, names):
    from mdf_core.workspace.git_history import path_commits
    from mdf_core.workspace.gitutil import git_last_commit
    expected = {name: git_last_commit(repo, repo / name) for name in names}
    assert path_commits(repo, names) == expected


@pytest.mark.parametrize("strategy", ["normal", "ours", "same", "conflict"])
def test_stream_follows_first_treesame_parent_per_path(tmp_path, strategy):
    repo = copy_fixture(tmp_path)
    init_git(repo)
    names = ["src", ".", "src/service.py", "src/a", "src/b", "src/空 白\n文件", "missing"]
    for i in range(2):
        branch = f"side-{i}"
        git(repo, "checkout", "-b", branch)
        (repo / "src/a").write_text(str(i))
        (repo / "src/空 白\n文件").write_text(str(i))
        commit(repo)
        git(repo, "checkout", "main")
        if strategy in {"same", "conflict"}:
            (repo / "src/a").write_text(str(i) if strategy == "same" else f"other{i}")
        (repo / "src/b").write_text(str(i))
        commit(repo)
        extra = ["-s", "ours"] if strategy == "ours" else []
        merged = run(["git", "merge", "--no-ff", *extra, "-m", "test: 合并", branch], cwd=repo)
        if strategy == "conflict":
            assert merged.returncode != 0
            (repo / "src/a").write_text(f"both{i}")
            commit(repo)
        else:
            assert_ok(merged)
        assert_stream(repo, names)


def test_stream_rename_delete_mode_gitlink_and_budget(tmp_path):
    from mdf_core.workspace.git_history import path_commits
    repo = copy_fixture(tmp_path)
    init_git(repo)
    initial = git(repo, "rev-parse", "HEAD").stdout.strip()
    git(repo, "mv", "src/service.py", "src/new")
    (repo / "src/new").chmod(0o755)
    first = commit(repo)
    git(repo, "update-index", "--add", "--cacheinfo", f"160000,{initial},vendor/lib")
    git(repo, "commit", "-m", "test: gitlink")
    git(repo, "update-index", "--cacheinfo", f"160000,{first},vendor/lib")
    git(repo, "commit", "-m", "test: 更新依赖")
    assert_stream(repo, ["src/service.py", "src/new", "src", "vendor", "vendor/lib", ".", "never"])
    assert set(path_commits(repo, ["vendor", "src", "src/*", ":foo"], limit=1)) == {"vendor"}


@pytest.mark.parametrize("kind", ["replace", "graft"])
def test_stream_obeys_rewritten_parents(tmp_path, kind):
    repo = copy_fixture(tmp_path)
    init_git(repo)
    initial = git(repo, "rev-parse", "HEAD").stdout.strip()
    (repo / "src/service.py").write_text("new")
    commit(repo)
    (repo / "src/other").write_text("other")
    head = commit(repo)
    if kind == "replace":
        git(repo, "replace", "--graft", head, initial)
    else:
        (repo / ".git/info").mkdir(exist_ok=True)
        (repo / ".git/info/grafts").write_text(f"{head} {initial}\n")
    assert_stream(repo, ["src/other", "src/service.py", "src", "README.md", "."])


def test_partial_graph_proves_only_known_relationships(tmp_path, monkeypatch):
    from mdf_core.workspace import git_history, gitutil

    graph = {"tip": ["left", "right"], "left": ["root"], "root": []}
    assert git_history.known_ancestor(graph, "tip", "tip") is True
    assert git_history.known_ancestor(graph, "root", "tip") is True
    assert git_history.known_ancestor(graph, "tip", "root") is False
    assert git_history.known_ancestor(graph, "other", "tip") is None
    calls = []

    def failed(args, **kwargs):
        calls.append(args)
        return subprocess.CompletedProcess(args, 128, "", "unknown commit")

    monkeypatch.setattr(gitutil, "run", failed)
    index = gitutil.GitPathIndex(tmp_path)
    index._graph = graph
    assert not index.commit_is_after("tip", "tip")
    assert not index.commit_is_after("tip", "other")
    assert calls == [["git", "--no-replace-objects", "merge-base", "--is-ancestor", "other", "tip"]]


def test_interrupted_and_shallow_streams_fall_back(tmp_path, monkeypatch):
    from mdf_core.workspace import git_history, gitutil

    repo = copy_fixture(tmp_path)
    init_git(repo)
    names = ["src/service.py", "src", "missing"]
    head = git(repo, "rev-parse", "HEAD").stdout.strip()

    def interrupt(*args):
        raise EOFError

    for shallow in (False, True):
        if shallow:
            (repo / ".git/shallow").write_text(head + "\n")
        with monkeypatch.context() as patch:
            if not shallow:
                patch.setattr(git_history, "_changed", interrupt)
            index = gitutil.GitPathIndex(repo, batch_history=True)
            index.prefetch(names)
            assert index._commits == {}
            for name in names:
                assert index.last_commit(repo / name) == gitutil.git_last_commit(repo, repo / name)


def test_stream_special_names_and_no_history(tmp_path):
    from mdf_core.workspace.git_history import path_commits
    from mdf_core.workspace.gitutil import GitPathIndex

    repo = copy_fixture(tmp_path)
    git(repo, "init", "-b", "main")
    index = GitPathIndex(repo, batch_history=True)
    index.prefetch(["src/service.py"])
    assert index.last_commit(repo / "src/service.py") is None
    names = ["src/空 格", "src/line\nfile", "src/cr\rfile", "src/tab\tfile"]
    patterns = ["src/a*", "src/ab?", "src/[abc]", ":literal"]
    for name in names + patterns:
        (repo / name).write_text("x")
    commit(repo)
    assert_stream(repo, names)
    assert path_commits(repo, patterns) == {}


def test_batch_expands_only_for_many_unresolved_paths(tmp_path):
    from mdf_core.workspace.git_history import path_commits

    repo = copy_fixture(tmp_path)
    old = [f"src/old-{i}" for i in range(140)]
    for name in old:
        (repo / name).touch()
    init_git(repo)
    root = git(repo, "rev-parse", "HEAD").stdout.strip()
    # 以一次 fast-import 将初始文件移到第 130 步；末笔提交另外含 140 个新路径。
    stream = []
    for i in range(129):
        stream.append(f"commit refs/heads/main\ncommitter Test <test@example.org> {1700000000+i} +0000\ndata 1\nx\n")
        if i == 0:
            stream.append(f"from {root}\n")
        stream.append(f"M 100644 inline src/tick\ndata {len(str(i))}\n{i}\n")
        if i == 128:
            stream.extend(f"M 100644 inline src/new-{n}\ndata 1\nx\n" for n in range(140))
        stream.append("\n")
    subprocess.run(["git", "fast-import", "--quiet"], cwd=repo, input="".join(stream), text=True, check=True)
    recent = {f"src/new-{n}" for n in range(140)}
    assert not path_commits(repo, old, limit=128)
    assert path_commits(repo, old) == dict.fromkeys(old, root)
    assert path_commits(repo, [*old, "src/tick"])[old[0]] == root
    assert path_commits(repo, old[:129]) == {}
    assert set(path_commits(repo, [old[0], *recent])) == recent
