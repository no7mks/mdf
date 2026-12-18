"""常驻分支的分类、配置来源与普通交付限制。"""
from mdf_test_support import *  # noqa: F403
from support_github_flow import set_workflow


@pytest.mark.parametrize("model,trunk,branch,kind", [
    ("github-flow", "main", "main", "permanent"),
    ("github-flow", None, "master", "permanent"),
    ("github-flow", "main", "develop", "unsupported"),
    ("github-flow", "stable/2026", "stable/2026", "permanent"),
    ("gitflow", "prod", "prod", "permanent"),
    ("gitflow", "release", "release", "permanent"),
])
def test_branch_check_and_verify_agree(python_exe, tmp_path, model, trunk, branch, kind):
    repo = copy_fixture(tmp_path)
    set_workflow(repo, model, trunk or "master")
    if trunk is None:
        replace(repo / ".mdf/manifest.yaml", "  trunk: master\n", "")
    init_git(repo)
    if branch != "main":
        git(repo, "checkout", "-b", branch)
    args = ("--repo", str(repo))
    expected = dict(name=branch, kind=kind, slug="", version=None, supported=False)
    data = payload(mdf(python_exe, "branch", *args))
    assert {key: data[key] for key in expected} == expected
    for profile in ("entry", "objects", "dev", "closeout"):
        extra = ("--against", "HEAD") if profile in ("dev", "closeout") else ()
        checked = payload(mdf(python_exe, "check", *args, "--profile", profile, *extra))
        assert checked["branch"] == expected
        assert checked["state"] == "ready" and checked["normal_workflows_allowed"] is True
    result = payload(mdf(python_exe, "verify", "smart", *args, "--module", "default"))["result"]
    assert (result["branch"], result["kind"]) == (branch, kind)
    assert not {"supported", "slug", "version"} & result.keys()
    assert not list(repo.rglob("verification-report.json"))


@pytest.mark.parametrize("problem,diagnostic", [
    ("missing", "not_initialized"), ("symlink", "managed_symlink"),
    ("yaml", "invalid_yaml"), ("state", "manifest_not_ready"), ("workflow", None),
])
def test_manifest_diagnostics(python_exe, tmp_path, problem, diagnostic):
    repo = copy_fixture(tmp_path)
    init_git(repo)
    git(repo, "checkout", "-b", "master")
    path = repo / ".mdf/manifest.yaml"
    if problem == "missing":
        path.unlink()
    elif problem == "symlink":
        path.symlink_to(path.rename(repo / "other.yaml"))
    elif problem == "yaml":
        path.write_text("bad yaml\n")
    elif problem == "state":
        replace(path, "state: ready", "state: initializing")
    else:
        set_workflow(repo, "svn", "master")
    args = ("--repo", str(repo))
    checked = payload(mdf(python_exe, "check", *args, "--profile", "entry"))
    assert checked["branch_error"] is None
    codes = {item["code"] for item in checked["findings"]}
    assert "branch.invalid" not in codes
    if problem in ("yaml", "workflow"):
        assert ("manifest.invalid" if problem == "yaml" else "manifest.workflow") in codes
    if problem != "state":
        assert checked["branch"]["kind"] == payload(mdf(python_exe, "branch", *args))["kind"] == "unsupported"
    result = mdf(python_exe, "verify", "smart", *args, "--module", "default")
    if diagnostic:
        assert result.returncode and diagnostic in result.stderr
    else:
        assert payload(result)["result"]["kind"] == "unsupported"


@pytest.mark.parametrize("trunk,folder", [("prod", "prod"), ("stable/2026", "stable-2026"), ("stable/2026", "stable/2026")])
def test_smart_reads_uncommitted_manifest_and_preserves_report(python_exe, tmp_path, trunk, folder):
    repo = copy_fixture(tmp_path)
    path = repo / ".mdf/manifest.yaml"
    original = path.read_bytes()
    path.unlink()
    init_git(repo)
    git(repo, "checkout", "-b", trunk)
    path.write_bytes(original)
    set_workflow(repo, "github-flow", trunk)
    report = repo / "changes/unreleased" / folder / "verification-report.json"
    report.parent.mkdir(parents=True)
    report.write_text("original")
    args = ("verify", "smart", "--repo", str(repo), "--module", "default")
    assert payload(mdf(python_exe, *args))["result"]["kind"] == "permanent"
    assert report.read_text() == "original"
    refused = mdf(python_exe, *args, "--report-file", str(report))
    assert refused.returncode and "invalid_arguments" in refused.stderr
    assert report.read_text() == "original"
    separate = repo / "separate.json"
    assert_ok(mdf(python_exe, *args, "--report-file", str(separate)))
    assert json.loads(separate.read_text())["kind"] == "permanent"


def test_detached_head_has_no_branch(python_exe, tmp_path):
    repo = copy_fixture(tmp_path)
    set_workflow(repo, "github-flow", "main")
    init_git(repo)
    git(repo, "checkout", "--detach")
    args = ("--repo", str(repo))
    checked = payload(mdf(python_exe, "check", *args, "--profile", "entry"))
    assert checked["branch"] is None and not checked["normal_workflows_allowed"]
    assert "branch.invalid" in {item["code"] for item in checked["findings"]}
    assert "detached_head" in mdf(python_exe, "branch", *args).stderr


def test_gitflow_trunk_ahead_of_develop_cannot_deliver(python_exe, tmp_path):
    repo = copy_fixture(tmp_path)
    set_workflow(repo, "gitflow", "prod")
    init_git(repo)
    git(repo, "branch", "develop")
    git(repo, "checkout", "-b", "prod")
    write_unreleased_change(repo, "prod")
    change = repo / "changes/unreleased/prod/CHANGE.md"
    replace(change, "feature/prod", "prod")
    replace(change, "change_kind: feature", "change_kind: fix")
    replace(change, "proposals: [prp-0001]", "proposals: []")
    git(repo, "add", "--all")
    git(repo, "commit", "-m", "test: 准备领先 develop 的 trunk")
    refs = git(repo, "show-ref").stdout
    for command, error in [
        (("adhoc-status",), "stage_branch"),
        (("worktree-check", "--role", "owner", "--owner", str(repo)), "stage_branch"),
        (("pre-gitflow-finish",), "unsupported_branch"),
        (("catch-up",), "unsupported_branch"),
        (("delivery", "roster", "--qa-strategy", "partition"), "unsupported_branch"),
        (("review-prepare",), "missing_review_base"),
        (("merge",), "unsupported_branch"),
        (("finish-gitflow",), "unsupported_branch"),
    ]:
        result = mdf(python_exe, *command, "--repo", str(repo))
        assert result.returncode and error in result.stderr, (command, result)
    assert git(repo, "show-ref").stdout == refs


def test_review_context_uses_target_workflow(python_exe, tmp_path):
    repo = copy_fixture(tmp_path)
    set_workflow(repo, "github-flow", "prod")
    init_git(repo)
    replace(repo / ".mdf/manifest.yaml", "trunk: prod", "trunk: other")
    git(repo, "commit", "-am", "test: 修改候选 trunk")
    args = ("review-context", "--repo", str(repo), "--head", "HEAD", "--policy-ref", "HEAD^", "--source")
    assert "unsupported_branch" in mdf(python_exe, *args, "prod").stderr
    assert "missing_review_artifact" in mdf(python_exe, *args, "other").stderr


def test_feature_change_from_integration_trunk_keeps_proposals(python_exe, tmp_path):
    repo = copy_fixture(tmp_path)
    set_workflow(repo, "github-flow", "stable/2026")
    write_unreleased_change(repo, "health")
    change = repo / "changes/unreleased/health/CHANGE.md"
    replace(change, "feature/health", "stable/2026")
    init_git(repo)
    args = ("check", "--repo", str(repo), "--profile", "objects")
    checked = json.loads(mdf(python_exe, *args).stdout)
    assert not [item for item in checked["findings"] if item["code"] in {"change.proposals", "change.source_branch"}]
    replace(change, "stable/2026", "scratch")
    assert "change.proposals" in {item["code"] for item in json.loads(mdf(python_exe, *args).stdout)["findings"]}
