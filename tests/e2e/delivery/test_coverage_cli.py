"""Coverage CLI 的独立运行、覆写与原始运行报告。"""
from mdf_test_support import *  # noqa: F403


def configure(repo, *, covered=85, exit_code=0, override=False):
    script = repo / "coverage_command.py"
    script.write_text(
        "import json, os\nfrom pathlib import Path\n"
        f"data = {{'metrics': {{'lines': {{'covered': {covered}, 'total': 100}}, "
        "'branches': {'covered': 3, 'total': 4}}}\n"
        "Path(os.environ['MDF_REPORT_DIR'], 'coverage.json').write_text(json.dumps(data))\n"
        f"raise SystemExit({exit_code})\n"
    )
    definition = f"    coverage:\n      command: {sys.executable} coverage_command.py\n"
    definition += "      targets:\n        lines: 85\n        branches: 75\n"
    path = repo / ".mdf/modules.yaml"
    text = path.read_text()
    if override:
        text += "\nverification:\n" + "\n".join(line[2:] for line in definition.splitlines()) + "\n"
    else:
        text = text.replace("    ignore: []\n", "    ignore: []\n" + definition)
    path.write_text(text)


@pytest.mark.parametrize("override", [False, True])
def test_coverage_shortcut_runs_and_reports_all_metrics(python_exe, tmp_path, override):
    repo = copy_fixture(tmp_path)
    init_git(repo)
    configure(repo, override=override)
    data = payload(mdf(python_exe, "verify", "coverage", "--repo", str(repo)))["result"]
    assert data["configured"] is True and data["all_passed"] is True
    assert len(data["results"]) == 1
    report = data["results"][0]
    assert report["report"]["metrics"]["branches"]["actual"] == 75
    assert (repo / report["log"] / "stdout.log").is_file()


@pytest.mark.parametrize("covered,exit_code", [(84, 0), (85, 3)])
def test_target_failure_and_command_failure_are_both_failures(python_exe, tmp_path, covered, exit_code):
    repo = copy_fixture(tmp_path)
    init_git(repo)
    configure(repo, covered=covered, exit_code=exit_code)
    result = mdf(python_exe, "verify", "coverage", "--repo", str(repo))
    assert result.returncode != 0
    assert "verify_command_failed" in result.stderr


def test_unconfigured_and_stale_reports(python_exe, tmp_path):
    repo = copy_fixture(tmp_path)
    init_git(repo)
    args = ("verify", "coverage", "--repo", str(repo))
    assert payload(mdf(python_exe, *args))["result"]["configured"] is False
    configure(repo)
    assert_ok(mdf(python_exe, *args))
    (repo / "coverage_command.py").write_text("print('no report')\n")
    result = mdf(python_exe, *args)
    assert result.returncode != 0
    assert "coverage_failed" in result.stderr


def configured_start(python_exe, tmp_path, *, covered=85, kind="feature", dirty=True):
    from support_delivery import commit, local_repo

    repo = local_repo(tmp_path)
    if kind != "hotfix":
        git(repo, "checkout", "-q", "develop")
    configure(repo, covered=covered)
    commit(repo)
    git(repo, "checkout", "-q", "master")
    if dirty:
        (repo / ".mdf/modules.yaml").write_text("bad: configuration\n")
    args = ("--proposal", PRP_ID, "--objectives-file", str(write_work_objectives(tmp_path)))
    if kind == "feature":
        obj = Path(args[-1])
        obj.write_text(obj.read_text().replace("- [ ] fact audit", "- [ ] coverage（自动验收）  \n- [ ] fact audit"))
    if kind == "adhoc":
        args = ("--name", "sample", "--work", "test")
    elif kind == "manual":
        obj = tmp_path / "manual.md"
        steps = ("人工工作", "lint", "code-review", "verify smoke", "fact update", "catch-up", "consolidate")
        obj.write_text("# 交付目标\n\n- [x] start\n" + "".join(f"- [ ] {step}\n" for step in steps))
        args = ("--manual", "--name", "sample", "--objectives-file", str(obj))
        kind = "feature"
    elif kind == "release":
        args = ("--version", "1.3.0", "--objectives-file", str(write_release_objectives(tmp_path)))
    elif kind in ("hotfix", "bugfix"):
        args = (("--version", "1.2.1") if kind == "hotfix" else ("--bug", "bug-CD34")) + args[2:]
    data = payload(mdf(python_exe, "start", "--repo", str(repo), "--kind", kind, "--roster", "solo", *args))
    work = Path(data["worktree"])
    return work, next((work / "changes/unreleased").glob("*/objectives.md")).parent


@pytest.mark.parametrize("kind", ["feature", "adhoc", "manual", "release", "bugfix", "hotfix"])
def test_configured_start_and_resume_coverage(python_exe, tmp_path, kind):
    from test_stage_route import complete, route

    work, root = configured_start(python_exe, tmp_path, kind=kind)
    text = (root / "objectives.md").read_text()
    assert text.count("- [ ] coverage") == 1
    assert text.index("verify ") < text.index("- [ ] coverage") < text.index("- [ ] fact")
    scope = {"adhoc": "smart", "manual": "smoke"}.get(kind, "branch")
    assert f"- [ ] verify {scope}" in text
    obj = root / "objectives.md"
    before, after = text.split("- [ ] coverage")
    obj.write_text(before.replace("- [ ]", "- [x]") + "- [ ] coverage" + after)
    from support_delivery import commit
    commit(work)
    report = root / "coverage-report.json"
    assert not route(python_exe, work)["auto_completable"]
    args = ("verify", "coverage", "--repo", str(work))
    assert_ok(mdf(python_exe, *args))
    assert not report.exists()
    assert_ok(mdf(python_exe, *args, "--report-file", str(report)))
    assert route(python_exe, work)["auto_completable"]
    assert "commit" not in report.read_text()
    assert_ok(complete(python_exe, work, "coverage"))
    assert route(python_exe, work)["next"].startswith("fact ")
    assert payload(complete(python_exe, work, "coverage"))["result"]["already_completed"]
    config = work / ".mdf/modules.yaml"
    config.write_text(config.read_text().replace("lines: 85", "lines: 90"))
    assert complete(python_exe, work, "coverage").returncode != 0
    import re
    config.write_text(re.sub(r"    coverage:\n(?:      .*\n)+", "", config.read_text()))
    assert "invalid_objectives" in mdf(python_exe, "delivery", "route", "--repo", str(work)).stderr


def test_failed_coverage_blocks_completion(python_exe, tmp_path):
    from test_stage_route import complete, route, set_steps

    work, root = configured_start(python_exe, tmp_path, covered=84)
    set_steps(work, root, [("verify branch", True), ("coverage", False), ("fact audit", False)])
    report = root / "coverage-report.json"
    result = mdf(python_exe, "verify", "coverage", "--repo", str(work), "--report-file", str(report))
    assert result.returncode != 0
    assert json.loads(report.read_text())["all_passed"] is False
    assert not route(python_exe, work)["auto_completable"]
    assert complete(python_exe, work, "coverage").returncode != 0
    assert complete(python_exe, work, "catch-up").returncode != 0


def test_clear_coverage_and_incremental_plan(python_exe, tmp_path):
    from support_delivery import commit
    from test_incremental_plan import plan

    work, root = configured_start(python_exe, tmp_path)
    base = git(work, "rev-parse", "HEAD").stdout.strip()
    args = ("verify", "coverage", "--repo", str(work))
    assert_ok(mdf(python_exe, *args))
    (work / "README.md").write_text("docs")
    commit(work)
    assert plan(python_exe, work, "--base", base)["coverage"]["action"] == "skip"
    assert payload(mdf(python_exe, *args))["result"]["results"][0]["clear_commit"] == base
    assert "clear_commit" not in payload(mdf(python_exe, *args, "--force"))["result"]["results"][0]
    (work / "src/service.py").write_text("VALUE = 2")
    commit(work)
    assert plan(python_exe, work, "--base", base)["coverage"]["action"] == "coverage"
    assert "clear_commit" not in payload(mdf(python_exe, *args))["result"]["results"][0]


def test_catchup_requires_new_report_and_preserves_original_targets(python_exe, tmp_path):
    from support_delivery import commit
    from test_stage_route import route, set_steps

    work, root = configured_start(python_exe, tmp_path)
    args = ("verify", "coverage", "--repo", str(work), "--report-file")
    original = root / "coverage-report.json"
    assert_ok(mdf(python_exe, *args, str(original)))
    set_steps(work, root, [("verify branch", True), ("coverage", True), ("fact audit", True),
                           ("catch-up", False), ("consolidate", False)])
    catchup = ("catch-up", "--repo", str(work))
    assert_ok(mdf(python_exe, *catchup))
    config = work / ".mdf/modules.yaml"
    config.write_text(config.read_text().replace("lines: 85", "lines: 84"))
    commit(work)
    latest = root / "catch-up-coverage-report.json"
    assert route(python_exe, work)["next"] == "catch-up"
    latest.write_text(json.dumps({"all_passed": False}))
    assert route(python_exe, work)["next"] == "catch-up"
    commit(work)
    for iteration in range(2):
        if iteration:
            (work / "src/service.py").write_text("value = 11")
            commit(work)
        result = payload(mdf(python_exe, *catchup))
        assert result["plan"]["coverage"]["action"] == "coverage"
        finish = (*catchup, "--complete", "--summary", "验收", "--reviewed-head")
        assert "coverage_required" in mdf(python_exe, *finish, result["head"]).stderr
        assert_ok(mdf(python_exe, *args, str(latest)))
        commit(work)
        if not iteration:
            (work / "src/late_change.py").write_text("value = 9")
            commit(work)
            assert "coverage_required" in mdf(python_exe, *finish, git(work, "rev-parse", "HEAD").stdout.strip()).stderr
            assert_ok(mdf(python_exe, *args, str(latest)))
            commit(work)
        assert_ok(mdf(python_exe, *finish, git(work, "rev-parse", "HEAD").stdout.strip()))
    assert json.loads(original.read_text())["results"][0]["coverage_targets"]["lines"] == 85
    assert json.loads(latest.read_text())["results"][0]["coverage_targets"]["lines"] == 84


def test_module_failure_and_top_level_override(python_exe, tmp_path):
    from test_incremental_plan import lib_module

    repo = copy_fixture(tmp_path)
    init_git(repo)
    configure(repo)
    config = repo / ".mdf/modules.yaml"
    lib = lib_module().replace("    ignore: []", "    ignore: []\n    coverage:\n      command: 'false'\n      targets:\n        lines: 80")
    config.write_text(config.read_text() + lib)
    args = ("verify", "coverage", "--repo", str(repo), "--report-file", "changes/coverage-report.json")
    assert mdf(python_exe, *args).returncode != 0
    path = repo / "changes/coverage-report.json"
    failed = json.loads(path.read_text())
    assert failed["all_passed"] is False
    assert sorted(item["passed"] for item in failed["results"]) == [False, True]
    configure(repo, override=True)
    assert_ok(mdf(python_exe, *args))
    assert [r["id"] for r in json.loads(path.read_text())["results"]] == ["coverage"]


def test_unconfigured_report_does_not_write(python_exe, tmp_path):
    repo = copy_fixture(tmp_path)
    init_git(repo)
    path = repo / "changes/coverage-report.json"
    args = ("verify", "coverage", "--repo", str(repo), "--report-file", str(path))
    assert mdf(python_exe, *args).returncode != 0
    assert not path.exists()
    path.parent.mkdir(exist_ok=True)
    path.write_text("existing")
    assert mdf(python_exe, *args).returncode != 0
    assert path.read_text() == "existing"


@pytest.mark.parametrize("kind", ["manual", "adhoc"])
def test_two_integration_rounds_and_final_merge(python_exe, tmp_path, kind):
    from support_delivery import commit, write_change

    work, root = configured_start(python_exe, tmp_path, kind=kind, dirty=False)
    source = git(work, "branch", "--show-current").stdout.strip()
    write_change(work, source, root.name)
    if kind == "manual":
        change = root / "CHANGE.md"
        change.write_text(change.read_text().replace("change_kind: fix", "change_kind: feature"))
    obj = root / "objectives.md"
    obj.write_text(obj.read_text().replace("[ ]", "[x]").replace("[x] consolidate", "[ ] consolidate"))
    commit(work)

    def call(command, *args):
        return mdf(python_exe, command, "--repo", str(work), *args)

    def measure(name):
        assert_ok(call("verify", "coverage", "--report-file", str(root / name)))
        commit(work)

    def finish():
        head = git(work, "rev-parse", "HEAD").stdout.strip()
        return call("incremental-integration", "--complete", "--reviewed-head", head, "--summary", "增量验收")

    measure("coverage-report.json")
    assert_ok(call("consolidate"))
    route = ("adhoc-status",) if kind == "adhoc" else ("delivery", "route")
    config = work / ".mdf/modules.yaml"
    original = config.read_text()
    config.write_text(original.replace("branches: 75", "branches: 76"))
    assert "coverage_required" in call(*route).stderr
    config.write_text(original)
    assert payload(call("incremental-integration"))["completed"]
    config.write_text(original.replace("lines: 85", "lines: 84"))
    commit(work)
    assert_ok(call(*route))
    assert payload(call("incremental-integration"))["plan"]["coverage"]["action"] == "coverage"
    measure("incremental-integration-coverage-report.json")
    (work / "src/rework.py").write_text("VALUE = 8")
    commit(work)
    assert_ok(call("consolidate", "--incremental"))
    assert "coverage_required" in finish().stderr
    measure("incremental-integration-coverage-report.json")
    (work / "README.md").write_text("documentation")
    commit(work)
    assert_ok(call("consolidate", "--incremental"))
    assert_ok(finish())
    assert_ok(call("merge"))
    assert_ok(call("finish-gitflow"))


def test_release_closeout_rejects_removed_config(python_exe, tmp_path):
    from support_delivery import commit, local_repo
    repo = local_repo(tmp_path)
    git(repo, "checkout", "develop")
    replace(repo / "docs/bugs" / BUG_NAME, "status: open", "status: closed\nfixed_in: 1.3.0")
    git(repo, "tag", "v1.2.0")
    write_unreleased_change(repo, "service-health")
    original = (repo / ".mdf/modules.yaml").read_text()
    configure(repo)
    commit(repo)
    data = payload(mdf(python_exe, "start", "--kind", "release", "--version", "1.3.0", "--roster", "solo",
                       "--objectives-file", str(write_release_objectives(tmp_path)), "--repo", str(repo)))
    work = Path(data["worktree"])
    (work / ".mdf/modules.yaml").write_text(original)
    commit(work)
    result = mdf(python_exe, "release-closeout", "--repo", str(work), "--release-date", "2026-07-30")
    assert "invalid_objectives" in result.stderr
    assert not (work / "changes/1.3.0").exists()


def test_start_missing_committed_modules_uses_config_error(python_exe, tmp_path):
    from support_delivery import local_repo, commit
    repo = local_repo(tmp_path)
    git(repo, "checkout", "develop")
    (repo / ".mdf/modules.yaml").unlink()
    commit(repo)
    result = mdf(python_exe, "start", "--kind", "adhoc", "--name", "sample", "--work", "test", "--repo", str(repo))
    assert "modules_missing" in result.stderr


@pytest.mark.parametrize("later", ["src/late.py", "docs/system/testing/input.md", "README.md"])
def test_merged_report_follows_its_own_history(tmp_path, later):
    from mdf_core.lifecycle.coverage_gate import fresh_increment
    from support_delivery import local_repo, commit

    repo = local_repo(tmp_path)
    base = git(repo, "rev-parse", "HEAD").stdout.strip()
    git(repo, "checkout", "-b", "incoming")
    rel = "changes/unreleased/example/catch-up-coverage-report.json"
    (repo / rel).parent.mkdir(parents=True)
    (repo / rel).write_text("{}")
    commit(repo)
    (repo / later).parent.mkdir(parents=True, exist_ok=True)
    (repo / later).write_text("late change")
    commit(repo)
    git(repo, "checkout", "master")
    (repo / "NOTES.md").write_text("local docs")
    commit(repo)
    git(repo, "merge", "--no-ff", "--no-edit", "incoming")
    head = git(repo, "rev-parse", "HEAD").stdout.strip()
    assert fresh_increment(repo, {"base": base, "head": head}, rel) == (later == "README.md")
