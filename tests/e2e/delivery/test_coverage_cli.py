"""smoke/release 通过单次项目命令提供 JUnit 与 coverage。"""
from mdf_test_support import *  # noqa: F403
from support_delivery import commit


def configure(repo, *, covered=85, exit_code=0, suite="smoke", override=None, junit=True):
    script = repo / "coverage_command.py"
    script.write_text(
        "import json, os\nfrom pathlib import Path\n"
        "out = Path(os.environ['MDF_REPORT_DIR'])\n"
        "flag = os.environ['MDF_COVERAGE']\n"
        "with (out.parent / 'calls').open('a') as f: f.write(flag)\n"
        f"if {junit}: (out / 'test.xml').write_text('<testsuite><testcase/></testsuite>')\n"
        f"data = {{'metrics': {{'lines': {{'covered': {covered}, 'total': 100}}, "
        "'branches': {'covered': 3, 'total': 4}}}\n"
        "if flag == '1': (out / 'coverage.json').write_text(json.dumps(data))\n"
        f"raise SystemExit({exit_code})\n"
    )
    command = f"{sys.executable} coverage_command.py"
    path = repo / ".mdf/modules.yaml"
    before, after = path.read_text().split(f"    {suite}:\n", 1)
    text = before + f"    {suite}:\n      command: {command}\n"
    text += "      coverage:\n        targets:\n          lines: 85\n          branches: 75\n"
    text += after.split("\n", 1)[1]
    if override:
        text += f"\nverification:\n  {suite}:"
        text += f" {command}\n" if override == "string" else f"\n    command: {command}\n"
        if override == "aggregate":
            text += "    coverage:\n      targets:\n        lines: 80\n"
    path.write_text(text)


@pytest.mark.parametrize("suite", ["smoke", "release"])
@pytest.mark.parametrize("override", [None, "string", "mapping", "aggregate"])
def test_single_run_and_override(python_exe, tmp_path, suite, override):
    repo = copy_fixture(tmp_path)
    configure(repo, suite=suite, override=override)
    init_git(repo)
    args = ("verify", suite, "--repo", str(repo))
    item = payload(mdf(python_exe, *args))["result"]["results"][0]
    directory = repo / item["log"]
    enabled = override in (None, "aggregate")
    assert (directory.parent / "calls").read_text() == ("1" if enabled else "0")
    assert item["report"]["tests"] == json.loads((directory / "summary.json").read_text())["tests"] == 1
    assert ("coverage" in item) == enabled
    if enabled:
        assert item["coverage"] == json.loads((directory / "coverage-summary.json").read_text())
        assert item["coverage_targets"] == ({"lines": 80} if override else {"lines": 85, "branches": 75})
    cached = payload(mdf(python_exe, *args))["result"]["results"][0]
    assert cached["clear_commit"] and cached.get("coverage") == item.get("coverage")


@pytest.mark.parametrize("damage", ["missing", "corrupt", "threshold", "metric"])
def test_cache_miss_and_debug(python_exe, tmp_path, damage):
    repo = copy_fixture(tmp_path)
    configure(repo)
    init_git(repo)
    args = ("verify", "smoke", "--repo", str(repo))
    snapshot = repo / ".git/mdf/verify_smoke.json"
    assert "coverage" not in payload(mdf(python_exe, *args, "--no-coverage"))["result"]["results"][0]
    assert not snapshot.exists() and not (snapshot.parent / "clear-commits.json").exists()
    item = payload(mdf(python_exe, *args))["result"]["results"][0]
    raw = snapshot.read_text()
    assert "coverage" not in payload(mdf(python_exe, *args, "--no-coverage"))["result"]["results"][0]
    assert snapshot.read_text() == raw
    if damage == "missing":
        snapshot.unlink()
    elif damage == "corrupt":
        snapshot.write_text("{")
    else:
        snapshot.write_text(raw.replace('"lines": 85', '"lines": 84') if damage == "threshold"
                            else raw.replace('"covered": 85', '"covered": 0'))
    assert "clear_commit" not in payload(mdf(python_exe, *args))["result"]["results"][0]
    assert (repo / item["log"]).parent.joinpath("calls").read_text() == "0101"


@pytest.mark.parametrize("covered,exit_code,junit", [(84, 0, True), (85, 3, True), (85, 0, False)])
def test_failure_preserves_both_reports(python_exe, tmp_path, covered, exit_code, junit):
    repo = copy_fixture(tmp_path)
    configure(repo, covered=covered, exit_code=exit_code, junit=junit)
    init_git(repo)
    result = mdf(python_exe, "verify", "smoke", "--repo", str(repo))
    assert result.returncode != 0 and "verify_command_failed" in result.stderr
    assert '"coverage"' in result.stderr and '"report"' in result.stderr
    assert not (repo / ".git/mdf/clear-commits.json").exists()


@pytest.mark.parametrize("args", [("coverage",), ("named", "--suites", "coverage"), ("branch", "--no-coverage"),
                                  ("quick", "--no-coverage"), ("named", "--suites", "smoke,release", "--no-coverage")])
def test_reject_invalid_scope(python_exe, tmp_path, args):
    repo = copy_fixture(tmp_path)
    init_git(repo)
    assert mdf(python_exe, "verify", *args, "--repo", str(repo)).returncode != 0


def configured_start(python_exe, tmp_path, *, covered=85, kind="feature", dirty=True):
    from support_delivery import commit, local_repo

    repo = local_repo(tmp_path)
    if kind != "hotfix":
        git(repo, "checkout", "-q", "develop")
    configure(repo, covered=covered, suite="release" if kind == "release" else "smoke")
    commit(repo)
    git(repo, "checkout", "-q", "master")
    if dirty:
        (repo / ".mdf/modules.yaml").write_text("bad: configuration\n")
    args = ("--proposal", PRP_ID, "--objectives-file", str(write_work_objectives(tmp_path)))
    if kind == "adhoc":
        args = ("--name", "sample", "--work", "test")
    elif kind == "manual":
        obj = tmp_path / "manual.md"
        steps = ("人工工作", "lint", "code-review", "verify smoke", "fact update", "catch-up", "consolidate")
        obj.write_text("# 交付目标\n\n## 步骤\n\n- [x] start\n" + "".join(f"- [ ] {step}\n" for step in steps))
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
def test_suite_config_adds_no_delivery_step(python_exe, tmp_path, kind):
    work, root = configured_start(python_exe, tmp_path, kind=kind)
    text = (root / "objectives.md").read_text()
    assert "coverage" not in text
    scope = {"adhoc": "smart", "manual": "smoke"}.get(kind, "branch")
    assert f"- [ ] verify {scope}" in text


def test_branch_cache_and_stage_validate_targets(python_exe, tmp_path):
    from test_stage_route import complete, route, set_steps

    work, root = configured_start(python_exe, tmp_path, dirty=False)
    set_steps(work, root, [("verify branch", False), ("fact audit", False)])
    first = payload(mdf(python_exe, "verify", "smoke", "--repo", str(work)))["result"]["results"][0]
    shutil.rmtree(work / first["log"])
    assert_ok(mdf(python_exe, "verify", "branch", "--repo", str(work)))
    report = json.loads((root / "verification-report.json").read_text())
    assert report["results"][-1]["clear_commit"]
    assert report["results"][-1]["coverage"] == first["coverage"]
    assert route(python_exe, work)["auto_completable"]
    config = work / ".mdf/modules.yaml"
    config.write_text(config.read_text().replace("lines: 85", "lines: 86"))
    assert not route(python_exe, work)["auto_completable"]
    assert complete(python_exe, work, "verify").returncode != 0
    assert complete(python_exe, work, "coverage").returncode != 0


def test_start_missing_committed_modules_uses_config_error(python_exe, tmp_path):
    from support_delivery import local_repo, commit
    repo = local_repo(tmp_path)
    git(repo, "checkout", "develop")
    (repo / ".mdf/modules.yaml").unlink()
    commit(repo)
    result = mdf(python_exe, "start", "--kind", "adhoc", "--name", "sample", "--work", "test", "--repo", str(repo))
    assert "modules_missing" in result.stderr


def test_release_reuse_and_consolidate_reject_changed_targets(python_exe, tmp_path):
    from mdf_core.lifecycle.commands_release import reusable_results, repo_branch_commands
    from test_stage_route import set_steps

    work, root = configured_start(python_exe, tmp_path, kind="release", dirty=False)
    set_steps(work, root, [("verify branch", True), ("consolidate", False)])
    assert_ok(mdf(python_exe, "verify", "branch", "--repo", str(work)))
    commands = repo_branch_commands(work, "release")
    result = reusable_results(work, commands)
    assert result["results"][-1]["coverage"]["all_passed"]
    config = work / ".mdf/modules.yaml"
    config.write_text(config.read_text().replace("lines: 85", "lines: 84"))
    commit(work)
    assert reusable_results(work, commands) is None
    assert "verification_report_not_reusable" in mdf(python_exe, "consolidate", "--repo", str(work)).stderr


def test_multi_module_targets_and_aggregate_replacement(python_exe, tmp_path):
    from test_incremental_plan import lib_module

    repo = copy_fixture(tmp_path)
    configure(repo)
    config = repo / ".mdf/modules.yaml"
    lib = lib_module().replace('    smoke:\n      command: "true"',
                               f"    smoke:\n      command: {sys.executable} coverage_command.py\n"
                               "      coverage:\n        targets:\n          lines: 86")
    config.write_text(config.read_text() + lib)
    init_git(repo)
    args = ("verify", "smoke", "--repo", str(repo))
    result = mdf(python_exe, *args)
    assert result.returncode != 0
    items = json.loads(result.stderr.splitlines()[-1])["details"]["results"]
    assert [(item["id"], item["passed"]) for item in items] == [("smoke:default", True), ("smoke:lib", False)]
    config.write_text(config.read_text() + f"\nverification:\n  smoke:\n    command: {sys.executable} coverage_command.py\n"
                      "    coverage:\n      targets:\n        lines: 80\n")
    result = payload(mdf(python_exe, *args))["result"]
    assert [item["id"] for item in result["results"]] == ["smoke"]
    assert (repo / ".mdf/reports/calls").read_text() == "111"


@pytest.mark.parametrize("suite", ["smoke", "release"])
def test_document_commit_in_linked_worktree_reuses_snapshot(python_exe, tmp_path, suite):
    repo = copy_fixture(tmp_path)
    configure(repo, suite=suite)
    init_git(repo)
    first = payload(mdf(python_exe, "verify", suite, "--repo", str(repo)))["result"]["results"][0]
    head = git(repo, "rev-parse", "HEAD").stdout.strip()
    work = tmp_path / "other"
    git(repo, "worktree", "add", "-b", "feature/docs", str(work))
    (work / "README.md").write_text("documentation only")
    commit(work)
    cached = payload(mdf(python_exe, "verify", suite, "--repo", str(work)))["result"]["results"][0]
    assert cached["clear_commit"] == head and cached["coverage"] == first["coverage"]
    assert not (work / ".mdf/reports/calls").exists()


def test_debug_normalizes_names_and_rejects_record(python_exe, tmp_path):
    repo = copy_fixture(tmp_path)
    configure(repo)
    init_git(repo)
    args = ("verify", "named", "--repo", str(repo), "--suites", " smoke , ", "--no-coverage")
    item = payload(mdf(python_exe, *args))["result"]["results"][0]
    assert "coverage" not in item
    assert "invalid_verify_scope" in mdf(python_exe, *args, "--record", "pending").stderr


def test_incremental_measurement_at_stage_and_consolidate(python_exe, tmp_path):
    from support_delivery import write_change
    from test_stage_route import complete, set_steps

    work, root = configured_start(python_exe, tmp_path, kind="manual", dirty=False)
    source = git(work, "branch", "--show-current").stdout.strip()
    write_change(work, source, root.name)
    change = root / "CHANGE.md"
    change.write_text(change.read_text().replace("change_kind: fix", "change_kind: feature"))
    set_steps(work, root, [("verify smoke", False), ("consolidate", False)])
    script = work / "coverage_command.py"
    script.write_text(script.read_text().replace("if True:", "if False:"))
    assert mdf(python_exe, "verify", "branch", "--repo", str(work)).returncode != 0
    path = root / "verification-report.json"
    report = json.loads(path.read_text())
    first = report["results"][-1]
    assert first["coverage"]["all_passed"] and not first["passed"]
    original_summary = work / first["log"] / "coverage-summary.json"
    before = original_summary.read_bytes()
    script.write_text(script.read_text().replace("if False:", "if True:").replace("'covered': 85", "'covered': 95"))
    fresh = payload(mdf(python_exe, "verify", "smoke", "--repo", str(work)))["result"]["results"][0]
    report["results"][-1] = {**first, "incremental": {"original": first, "runs": [fresh], "reused": []},
                             "coverage": fresh["coverage"], "passed": True}
    report["all_passed"] = True
    path.write_text(json.dumps(report))
    commit(work)
    assert_ok(complete(python_exe, work, "verify"))
    for damage in ({"scope": "named"}, {"branch": "feature/other"}):
        path.write_text(json.dumps({**report, **damage}))
        commit(work)
        assert "verification_report_not_reusable" in mdf(python_exe, "consolidate", "--repo", str(work)).stderr
    path.write_text(json.dumps(report))
    commit(work)
    assert_ok(mdf(python_exe, "consolidate", "--repo", str(work)))
    assert original_summary.read_bytes() == before
