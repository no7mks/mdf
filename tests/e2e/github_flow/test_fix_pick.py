"""已有修复的移植保留目标基线与完整验收链。"""

from mdf_test_support import *  # noqa: F403
from support_delivery import commit
from support_github_flow import error_of, github_flow_repo, prepare_release_materials


def lines_with_fix(tmp_path, kind, *, origin=False, archive_bug=False):
    project = github_flow_repo(tmp_path, trunk="main", origin=origin)
    repo = project[0] if origin else project
    base = git(repo, "rev-parse", "HEAD").stdout.strip()
    git(repo, "tag", "v1.2.0")
    git(repo, "branch", "support/1.2")
    if origin:
        git(repo, "push", "origin", "support/1.2")
    if kind == "bugfix":
        git(repo, "checkout", "support/1.2")
    elif archive_bug:
        bug = repo / "docs/bugs" / BUG_NAME
        archive = bug.parent / "archive" / "1.3"
        archive.mkdir(parents=True)
        bug.write_text(bug.read_text().replace("status: open", "status: closed\nfixed_in: 1.3.0"))
        bug.rename(archive / bug.name)
    (repo / "repair.txt").write_text("已有修复\n")
    commit(repo, "fix: 修复超时")
    fix = git(repo, "rev-parse", "HEAD").stdout.strip()
    (repo / "regression.txt").write_text("已有回归用例\n")
    commit(repo, "test: 覆盖超时回归")
    test = git(repo, "rev-parse", "HEAD").stdout.strip()
    git(repo, "checkout", "main")
    return repo, base, fix, test


@pytest.mark.parametrize("kind", ["hotfix", "bugfix"])
@pytest.mark.parametrize("bug", [BUG_ID, None])
def test_pick_bypasses_development_and_routes_through_acceptance(python_exe, tmp_path, kind, bug):
    repo, base, fix, test = lines_with_fix(tmp_path, kind, origin=True, archive_bug=(kind == "hotfix" and bug is not None))
    if kind == "hotfix":
        git(repo, "push", "origin", "main")
        kind_args = ("--version", "1.2.1")
        source, target = "refs/remotes/origin/main", "support/1.2"
    else:
        git(repo, "push", "origin", "support/1.2")
        git(repo, "branch", "-D", "support/1.2")
        kind_args = ("--pick-from", "support/1.2")
        source, target = "refs/remotes/origin/support/1.2", "main"
    objective = write_work_objectives(tmp_path)
    objective.write_text(
        "# 目标\n\n移植已有修复。\n\n- needs_design: no\n\n"
        "## 步骤\n\n- [ ] 修复\n- [ ] converge\n- [x] lint\n- [x] code-review\n"
        "\n## 准备说明\n\n已有环境。\n"
    )
    bug_args = ("--bug", bug) if bug else ()
    started = payload(mdf(python_exe, "start", "--repo", str(repo), "--kind", kind, *bug_args,
                          *kind_args, "--pick-commit", fix, "--pick-commit", test, "--objectives-file", str(objective)))
    work = Path(started["worktree"])
    assert started["base"] == target
    assert started["start_commit"] == base
    assert started["roles"] == {"qa": [], "dev": []}
    assert started["pick"] == {"bug": bug, "source_ref": source, "source_head": test, "commits": [fix, test]}
    assert not (work / "repair.txt").exists()
    from mdf_core.lifecycle.delivery_state import locate

    root, identity = locate(work)
    assert identity["pick"] == started["pick"]
    assert identity["needs_design"] is False
    if kind == "bugfix" and bug is None:
        assert started["branch"] == f"bugfix/pick-{fix}"
        assert "bug" not in identity
    path = root / "objectives.md"
    assert "## 准备说明\n\n已有环境。" in path.read_text()
    route = ("delivery", "route", "--repo", str(work))
    expected = ["pick", "lint", "code-review", "verify branch", "fact audit", "catch-up", "consolidate"]
    assert payload(mdf(python_exe, *route))["result"]["pending"] == expected
    if kind == "hotfix":
        patch = tmp_path / "fix.patch"
        patch.write_text(git(work, "diff", f"{fix}^", fix, "--", "repair.txt").stdout)
        git(work, "apply", "--3way", "--index", str(patch))
        git(work, "commit", "-m", "fix: 移植超时修复", "-m", f"来源 {fix}")
        git(work, "cherry-pick", "-x", test)
    else:
        git(work, "cherry-pick", "-x", fix, test)
    assert (work / "repair.txt").read_text() == "已有修复\n"
    assert (work / "regression.txt").read_text() == "已有回归用例\n"
    assert not git(work, "diff", base, "--", "docs/bugs").stdout
    path.write_text(path.read_text().replace("- [ ] pick\n", "- [x] pick\n"))
    routed = payload(mdf(python_exe, *route))["result"]
    assert routed["next"] == "lint"
    assert routed["pending"] == expected[1:]
    if kind == "hotfix" and bug is None:
        prepare_release_materials(python_exe, work)
        released = work / "changes/1.2.1"
        assert json.loads((released / "delivery.json").read_text())["pick"] == started["pick"]
        assert "trunk_fixes:" not in (released / "CHANGE.md").read_text()


@pytest.mark.parametrize("source_problem", ["wrong_line", "short_sha", "missing_source", "parallel_roster"])
def test_invalid_pick_creates_no_delivery_branch(python_exe, tmp_path, source_problem):
    repo, base, fix, test = lines_with_fix(tmp_path, "hotfix")
    options = ["--pick-from", "support/1.2", "--pick-commit", fix]
    if source_problem == "short_sha":
        options[-1] = fix[:8]
    elif source_problem == "missing_source":
        options[1] = "support/1.3"
    elif source_problem == "parallel_roster":
        options[-1] = base
        options.extend(("--roster", "min-tdd"))
    result = mdf(python_exe, "start", "--repo", str(repo), "--kind", "bugfix", "--bug", BUG_ID, *options,
                 "--objectives-file", str(write_work_objectives(tmp_path)))
    assert error_of(result)["error"] == "invalid_pick"
    assert not git(repo, "branch", "--list", "bugfix/*", "qa/*", "dev/*").stdout


@pytest.mark.parametrize("kind", ["hotfix", "bugfix"])
def test_pick_rejects_unshared_fix_even_when_local_source_contains_it(python_exe, tmp_path, kind):
    repo, _base, fix, _test = lines_with_fix(tmp_path, kind, origin=True)
    kind_args = ("--version", "1.2.1") if kind == "hotfix" else ("--pick-from", "support/1.2")
    result = mdf(python_exe, "start", "--repo", str(repo), "--kind", kind, "--bug", BUG_ID, *kind_args,
                 "--pick-commit", fix, "--objectives-file", str(write_work_objectives(tmp_path)))
    assert error_of(result)["details"]["commit"] == fix
    assert not git(repo, "branch", "--list", "hotfix/*", "bugfix/*").stdout


def test_hotfix_pick_uses_remote_support_coverage_before_local_branch_exists(python_exe, tmp_path):
    repo, _, fix, test = lines_with_fix(tmp_path, "hotfix", origin=True)
    git(repo, "push", "origin", "main")
    git(repo, "checkout", "support/1.2")
    config = repo / ".mdf/modules.yaml"
    config.write_text(config.read_text() + '\nverification:\n  smoke:\n    command: "true"\n    coverage:\n      targets:\n        lines: 80\n')
    commit(repo)
    git(repo, "push", "origin", "support/1.2")
    git(repo, "checkout", "main")
    git(repo, "branch", "-D", "support/1.2")
    started = payload(mdf(python_exe, "start", "--repo", str(repo), "--kind", "hotfix", "--version", "1.2.1",
                          "--pick-commit", fix, "--pick-commit", test, "--objectives-file", str(write_work_objectives(tmp_path))))
    route = payload(mdf(python_exe, "delivery", "route", "--repo", started["worktree"]))["result"]
    assert route["pending"] == ["pick", "lint", "code-review", "verify branch", "fact audit", "catch-up", "consolidate"]


@pytest.mark.parametrize("kind", ["hotfix", "bugfix"])
def test_pick_replaces_only_visible_rows_after_validating_section(python_exe, tmp_path, kind):
    repo, _, fix, _ = lines_with_fix(tmp_path, kind)
    args = ("--pick-from", "support/1.2") if kind == "bugfix" else ("--version", "1.2.1")
    if kind == "hotfix":
        git(repo, "branch", "-D", "support/1.2")
    obj = tmp_path / "pick.md"
    command = ("start", "--repo", str(repo), "--kind", kind, *args, "--pick-commit", fix, "--objectives-file", str(obj))
    before = "# 已确认\n移植范围\n- needs_design: no\n- [x] 区外\n"
    after = "说明\n```\n* [x] 例子\n```\n## 准备说明\n环境\n"
    old = "* [X] lint （说明）\n- [x] code-review\n* [x] pick\n"

    def snapshot():
        return (git(repo, "for-each-ref").stdout, git(repo, "worktree", "list", "--porcelain").stdout,
                git(repo, "config", "--local", "--list").stdout)

    for header in ("", "## 步骤\n## 步骤\n"):
        obj.write_text(before + header + old + after)
        state = snapshot()
        assert error_of(mdf(python_exe, *command))["error"] == "invalid_objectives"
        assert snapshot() == state
    obj.write_text(before + "## 步骤\n" + old + after)
    work = Path(payload(mdf(python_exe, *command))["worktree"])
    from mdf_core.lifecycle.delivery_state import locate
    root, data = locate(work)
    pending = ["pick", "lint", "code-review", "verify branch", "fact audit", "catch-up", "consolidate"]
    generated = "- [x] 确认目标与约束（start）\n" + "".join("- [ ] " + name + "\n" for name in pending)
    assert (root / "objectives.md").read_text() == before + "## 步骤\n" + generated + after
    assert data["needs_design"] is False and not data["roster"]["qa"] and not data["roster"]["dev"]
    assert payload(mdf(python_exe, "delivery", "route", "--repo", str(work)))["result"]["pending"] == pending
    assert payload(mdf(python_exe, "delivery", "roster", "--repo", str(work), "--qa-strategy", "partition"))["result"]["qa"] == 0


def test_start_respects_existing_tail_and_rejects_missing_section(python_exe, tmp_path):
    repo = github_flow_repo(tmp_path)
    file = write_release_objectives(tmp_path)
    command = ("start", "--repo", str(repo), "--kind", "release", "--version", "1.3.0", "--objectives-file", str(file))
    text = file.read_text().replace("- [ ] catch-up", "* [X] catch-up  （完成）").replace("- [ ] consolidate", "* [ ] consolidate")
    text = text.replace("- [ ] close-out", "* [X] close-out （清理）")
    for header in ("", "## 步骤\n## 步骤"):
        file.write_text(text.replace("## 步骤", header))
        assert error_of(mdf(python_exe, *command))["error"] == "invalid_objectives"
        assert not git(repo, "branch", "--list", "release/*").stdout
    file.write_text(text)
    work = Path(payload(mdf(python_exe, *command))["worktree"])
    expected = text.replace("* [X] close-out （清理）", "- [ ] publish（创建并推送 final tag）")
    assert (work / "changes/unreleased/1.3.0/objectives.md").read_text() == expected


@pytest.mark.parametrize("early", ["catch-up", "fact audit", "code-review"])
def test_release_orders_present_steps_before_creating_worktree(python_exe, tmp_path, early):
    repo = github_flow_repo(tmp_path)
    file = official_objectives(tmp_path, "release")
    command = ("start", "--repo", str(repo), "--kind", "release", "--version", "1.3.0", "--objectives-file", str(file))
    original = file.read_text().replace("- [ ] verify branch", "* [X] 自定义任务\n- [ ] verify branch")
    row = next(line for line in original.splitlines(keepends=True) if line.startswith("- [ ] " + early))
    target = "- [ ] lint" if early == "code-review" else "- [ ] verify branch"
    file.write_text(original.replace(row, "").replace(target, row + target))
    refs = git(repo, "for-each-ref").stdout
    trees = git(repo, "worktree", "list", "--porcelain").stdout
    config = git(repo, "config", "--local", "--list").stdout
    assert error_of(mdf(python_exe, *command))["error"] == "invalid_objectives"
    assert git(repo, "for-each-ref").stdout == refs
    assert git(repo, "worktree", "list", "--porcelain").stdout == trees
    assert git(repo, "config", "--local", "--list").stdout == config
    file.write_text(original)
    work = Path(payload(mdf(python_exe, *command))["worktree"])
    assert (work / "changes/unreleased/1.3.0/objectives.md").read_text().startswith(original)
