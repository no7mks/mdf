"""Gitflow 分支名的分类与交付 slug。"""
from mdf_test_support import *  # noqa: F403


def core():
    load_core_module()
    from mdf_core.workspace import gitutil
    from mdf_core.foundation.errors import MDFError
    return gitutil, MDFError


@pytest.mark.parametrize(("name", "kind", "slug", "version"), [
    ("feature/Service_Health", "feature", "service-health", None),
    ("bugfix/bug-CD34", "bugfix", "bug-cd34", None),
    ("adhoc/Update_README", "adhoc", "update-readme", None),
    ("release/1.3.0", "release", "1-3-0", "1.3.0"),
    ("hotfix/1.2.1", "hotfix", "1-2-1", "1.2.1"),
    ("hotfix/fix-login", "hotfix", "fix-login", None),
    ("fix/readme", "adhoc", "fix-readme", None),
    ("scratch", "adhoc", "scratch", None),
])
def test_delivery_branches(name, kind, slug, version):
    gitutil, _ = core()
    details = gitutil.branch_details(name)
    assert (details["kind"], details["slug"], details["version"], details["supported"]) == (
        kind, slug, version, True,
    )


@pytest.mark.parametrize("name", ["develop", "master", "main", "planning", "", "feature/"])
def test_other_branches_are_unsupported(name):
    gitutil, _ = core()
    assert gitutil.branch_details(name)["kind"] == "unsupported"


@pytest.mark.parametrize("name", [
    "release/1.3", "hotfix/1.3.0-rc.1", "release/v1.3.0",
    "hotfix/Fix-Login", "hotfix/fix_login", "hotfix/fix--login", "hotfix/fix/login", "hotfix/fix-",
])
def test_release_branches_require_stable_semver(name):
    gitutil, MDFError = core()
    with pytest.raises(MDFError) as error:
        gitutil.branch_details(name)
    assert error.value.code == "bad_release_branch"


@pytest.mark.parametrize(("workflow", "active"), [
    ("", {"master", "develop", "planning"}),
    ("workflow:\n  model: github-flow", {"master"}),
    ("workflow:\n  model: github-flow\n  trunk: main", {"main"}),
    ("workflow:\n  model: github-flow\n  trunk: stable/2026", {"stable/2026"}),
    ("workflow:\n  model: gitflow\n  trunk: prod", {"prod", "develop", "planning"}),
])
def test_workflow_permanent_and_inactive_names(tmp_path, workflow, active):
    gitutil, _ = core()
    repo = copy_fixture(tmp_path)
    with (repo / ".mdf/manifest.yaml").open("a") as manifest:
        manifest.write(workflow + "\n")
    for name in active | {"main", "master", "develop", "planning"}:
        kind = "permanent" if name in active else "unsupported"
        assert gitutil.branch_details(name, repo=repo) == {
            "name": name, "kind": kind, "slug": "", "version": None, "supported": False,
        }
    assert gitutil.branch_details("scratch", repo=repo)["kind"] == "adhoc"


def test_trunk_alone_never_infers_model_or_overrides_prefixes(tmp_path):
    gitutil, error = core()
    repo = copy_fixture(tmp_path)
    for name in ("prod", "develop", "planning", "master"):
        result = gitutil.branch_details(name, "prod", repo=repo)
        assert result["kind"] == "unsupported" and not result["supported"]
    for name, kind in (("support/1.2", "support"), ("pm/setup", "pm"), ("release/1.3.0", "release"), ("feature/x", "feature")):
        assert gitutil.branch_details(name, name, repo=repo)["kind"] == kind
    with pytest.raises(error) as caught:
        gitutil.branch_details("release/1.3", "release/1.3", repo=repo)
    assert caught.value.code == "bad_release_branch"


def test_policy_ref_is_independent_of_candidate_and_worktree(tmp_path):
    gitutil, _ = core()
    from mdf_core.inspection.fast_lane import eligible_source
    repo = copy_fixture(tmp_path)
    with (repo / ".mdf/manifest.yaml").open("a") as manifest:
        manifest.write("workflow:\n  model: github-flow\n  trunk: prod\n")
    init_git(repo)
    policy = git(repo, "rev-parse", "HEAD").stdout.strip()
    replace(repo / ".mdf/manifest.yaml", "model: github-flow\n  trunk: prod", "model: gitflow\n  trunk: other")
    git(repo, "commit", "-am", "test: 切换候选配置")
    assert not eligible_source(repo, "prod", "HEAD", policy)
    assert eligible_source(repo, "other", "HEAD", policy)
    assert gitutil.branch_details("develop", repo=repo, ref="HEAD", policy_ref=policy)["kind"] == "unsupported"
    assert gitutil.branch_details("develop", repo=repo, ref=policy)["kind"] == "permanent"
