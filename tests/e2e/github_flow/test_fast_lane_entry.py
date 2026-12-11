"""薄入口的上游对象、三端点核验与 pm PR 生命周期。"""
from contextlib import contextmanager
import importlib.util
from pathlib import Path
from types import SimpleNamespace
import shutil

import pytest

import mdf_home as home
from mdf_core.inspection import fast_lane
from mdf_core.inspection.push_audit import audit
from mdf_core.lifecycle import pull_finish
from mdf_core.workspace.squash import record_analysis
from mdf_test_support import git, mdf, payload, skill_dir
from support_delivery import commit
from support_github_flow import github_flow_repo, error_of
from support_pull import Platform


def revision(repo, ref="HEAD"):
    return git(repo, "rev-parse", ref).stdout.strip()


@pytest.fixture
def upstream(tmp_path):
    origin = tmp_path / "core"
    core = origin / "skills/mdf"
    for name in ("assets/host/mdf_entry.py", "assets/host/SKILL.md", "agents/openai.yaml",
                 "scripts/mdf_home.py", "scripts/mdf_core/foundation/constants.py", "scripts/mdf_core/inspection/fast_lane.py"):
        dest = core / name
        dest.parent.mkdir(parents=True, exist_ok=True)
        shutil.copyfile(skill_dir("mdf") / name, dest)
    git(origin, "init", "-b", "master")
    commit(origin)
    @contextmanager
    def fetch(repo, source, oid):
        yield origin, revision(origin, "master")
    return origin, core, fetch


def install(repo, core, rev, source=home.DEFAULT_SOURCE):
    home.install_entry(repo / home.ENTRY_DIR, home._host_files(core, rev, source))
    home.ensure_project_gitignore(repo)
    commit(repo)


def classify(repo, fetch, base):
    return fast_lane.classify(repo, base, "HEAD", fetch=fetch)["tier"]


@pytest.mark.parametrize("damage", ["fork", "rollback", "schema", "literal", "oid41", "local", "extra", "symlink", "template", "mode"])
def test_entry_proves_source_history_schema_and_tree(tmp_path, upstream, damage):
    repo = github_flow_repo(tmp_path, pr=True)
    origin, core, fetch = upstream
    old = revision(origin)
    install(repo, core, old)
    if damage == "fork":
        git(origin, "checkout", "-b", "side")
    if damage == "schema":
        (core / "scripts/mdf_core/foundation/constants.py").write_text("SCHEMA_VERSION = 77\n")
    if damage == "literal":
        (core / "scripts/mdf_home.py").write_text("MDF_IGNORE_HEADER = 'h'\nMDF_IGNORE_LINES = tuple(['x'])\n")
    (core / "assets/host/SKILL.md").write_text("upgraded\n")
    commit(origin)
    new = revision(origin)
    base = revision(repo)
    if damage == "rollback":
        install(repo, core, new)
        base = revision(repo)
        git(origin, "checkout", "--detach", old)
        install(repo, core, old)
    else:
        install(repo, core, "a" * 41 if damage == "oid41" else new, str(origin) if damage == "local" else home.DEFAULT_SOURCE)
    if damage in {"extra", "symlink", "template", "mode"}:
        assert classify(repo, fetch, base) == "maint"
        dest = repo / home.ENTRY_DIR
        if damage == "extra":
            (dest / "extra.md").write_text("extra")
        elif damage == "symlink":
            (dest / "SKILL.md").unlink()
            (dest / "SKILL.md").symlink_to("mdf_entry.py")
        elif damage == "mode":
            (repo / ".gitignore").chmod(0o755)
        else:
            (dest / "SKILL.md").write_text("candidate")
        commit(repo)
    assert classify(repo, fetch, base) == "standard"


def test_pm_entry_end_to_end_and_rework_boundary(python_exe, tmp_path, monkeypatch, upstream):
    repo, remote = github_flow_repo(tmp_path, origin=True, pr=True)
    origin, core, fetch = upstream
    monkeypatch.setattr(fast_lane, "upstream", fetch)
    platform = Platform()
    platform.repo, platform.remote = repo, remote
    monkeypatch.setattr(pull_finish, "origin", lambda *_: {})
    monkeypatch.setattr(pull_finish, "Forge", lambda *_: platform)
    old = revision(origin)
    install(repo, core, old)
    git(repo, "push", "origin", "master")
    (core / "assets/host/SKILL.md").write_text("new core\n")
    commit(origin)
    install(repo, core, revision(origin))
    (core / "agents/openai.yaml").write_text("interface: {}\n")
    commit(origin)
    install(repo, core, revision(origin))
    head = revision(repo)
    base = revision(repo, "origin/master")
    prep = payload(mdf(python_exe, "trunk-pr", "--repo", str(repo)))["result"]
    source = prep["source"]
    assert source.startswith("pm/entry-" + revision(origin)[:12]) and Path(prep["worktree"]) == repo
    assert revision(repo) == base and not (repo / "changes/unreleased").exists()
    clone = tmp_path / "ci"
    git(tmp_path, "clone", str(repo), str(clone))
    git(clone, "checkout", "--detach", head)
    spec = importlib.util.spec_from_file_location("ci_entry", skill_dir("mdf") / "assets/ci/review.py")
    runner = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(runner)
    args = SimpleNamespace(repo=str(clone), head=head, target="master", source=source, policy_ref=base,
                           output_dir=str(tmp_path / "proof"), backend="codex")
    assert runner.run(args) == 0 and (tmp_path / "proof/entry-upgrade.json").is_file()
    assert error_of(mdf(python_exe, "pr", "--repo", str(repo), "--source", source))["error"] == "squash_required"
    record_analysis(repo, source, head, reason="两笔独立上游升级")
    payload(mdf(python_exe, "pr", "--repo", str(repo), "--source", source))
    work = Path(payload(mdf(python_exe, "pm", "rework", "--repo", str(repo), "--source", source))["worktree"])
    assert error_of(mdf(python_exe, "pr", "--repo", str(repo), "--source", source))["error"] == "pm_rework_pending"
    payload(mdf(python_exe, "pm", "finish-rework", "--repo", str(repo), "--source", source))
    (repo / "unrelated").write_text("target")
    commit(repo)
    before = revision(repo)
    git(repo, "push", "origin", "master")
    payload(mdf(python_exe, "pm", "rework", "--repo", str(repo), "--source", source))
    merged = platform.merge(1, tmp_path)
    payload(mdf(python_exe, "pm", "finish-rework", "--repo", str(repo), "--source", source))
    git(repo, "fetch", "origin")
    evidence = {"pull_requests": platform.pulls}
    assert audit(repo, "master", before, merged, evidence)["verdict"] == "pass"
    payload(mdf(python_exe, "finish-gitflow", "--repo", str(repo), "--source", source))
    assert revision(repo) == merged
    # 第二个维护 PR 的返工包含额外更改，CAS 前须保留两端。
    (core / "assets/host/SKILL.md").write_text("next core\n")
    commit(origin)
    install(repo, core, revision(origin))
    prep = payload(mdf(python_exe, "trunk-pr", "--repo", str(repo)))["result"]
    source = prep["source"]
    work = Path(payload(mdf(python_exe, "pm", "rework", "--repo", str(repo), "--source", source))["worktree"])
    (work / "extra").write_text("outside")
    commit(work)
    assert error_of(mdf(python_exe, "pm", "finish-rework", "--repo", str(repo), "--source", source))["error"] == "fast_lane_standard"
    assert revision(repo, source) == prep["head"] and (work / "extra").exists()

    other = tmp_path / "collaborator"
    git(tmp_path, "clone", str(repo), str(other))
    git(other, "checkout", "-b", source, "origin/" + source)
    (other / "remote-work").write_text("远端追加")
    commit(other)
    git(other, "push", str(remote), source)
    assert error_of(mdf(python_exe, "pm", "finish-rework", "--repo", str(repo), "--source", source))["error"] == "pull_state_changed"
    assert revision(repo, source) == prep["head"] and (work / "extra").exists()



def test_cache_is_source_specific_and_checks_object_payload(tmp_path, upstream, monkeypatch):
    import hashlib
    import zlib
    from mdf_core.inspection import entry_upgrade
    origin, core, _ = upstream
    repo = github_flow_repo(tmp_path, pr=True)
    base = revision(repo)
    good = revision(origin)
    second = tmp_path / "second"
    second.mkdir()
    git(second, "init", "-b", "master")
    (second / "other").write_text("another upstream")
    commit(second)
    sources = {home.DEFAULT_SOURCE: origin, "https://mirror.invalid/mdf.git": second}
    original_raw = entry_upgrade.raw
    def transport(cwd, *args):
        if "fetch" in args:
            source = args[-2]
            args = (*args[:-2], str(sources[source]), args[-1])
        return original_raw(cwd, *args)
    monkeypatch.setattr(entry_upgrade, "raw", transport)
    monkeypatch.delenv("CI", raising=False)
    monkeypatch.delenv("MDF_SOURCE", raising=False)
    install(repo, core, good)
    assert fast_lane.classify(repo, base, "HEAD")["tier"] == "maint"
    cache = repo / ".git/mdf/upstream" / (hashlib.sha256(entry_upgrade.source_url(home.DEFAULT_SOURCE).encode()).hexdigest() + ".git")
    oid = revision(origin, good + ":skills/mdf/assets/host/SKILL.md")
    # 覆盖被引用 blob 的 loose 表示，即使 pack 中仍有原件，校验也必须拒绝。
    loose = cache / "objects" / oid[:2] / oid[2:]
    loose.parent.mkdir(exist_ok=True)
    loose.unlink(missing_ok=True)
    loose.write_bytes(zlib.compress(b"blob 3\0bad"))
    assert fast_lane.classify(repo, base, "HEAD")["tier"] == "standard"
    other = "https://mirror.invalid/mdf.git"
    monkeypatch.setenv("MDF_SOURCE", other)
    git(repo, "checkout", "-b", "other-source", base)
    install(repo, core, good, other)
    for _ in range(2):
        assert fast_lane.classify(repo, base, "HEAD")["tier"] == "standard"
    assert len(list(cache.parent.glob("*.git"))) == 2


def test_ignore_bytes_and_merge_resolution(tmp_path, upstream):
    repo = github_flow_repo(tmp_path, pr=True)
    (repo / ".gitignore").unlink()
    commit(repo)
    base = revision(repo)
    (repo / ".gitignore").write_text(home.project_gitignore_text(""))
    commit(repo)
    source = "pm/entry-ignore-123456789abc"
    head = revision(repo)
    assert fast_lane.require_entry_diff(repo, base, head, source)["revision"] == "ignore"
    git(repo, "checkout", "-b", "target", base)
    (repo / "target.txt").write_text("target")
    commit(repo)
    target = revision(repo)
    git(repo, "merge", "--no-ff", "--no-commit", head)
    (repo / "unrelated").write_text("merge resolution")
    commit(repo)
    merged = revision(repo)
    evidence = {"pull_requests": [{"state": "merged", "id": 1, "target": "master", "source": source, "url": "https://forge.invalid/pr/1",
                                   "merge_commit": merged, "head": head}]}
    assert audit(repo, "master", target, merged, evidence)["verdict"] == "violation"
    origin, core, fetch = upstream
    program = core / "scripts/mdf_home.py"
    program.write_text(program.read_text().replace('"/.mdf/cache/")', '"/.mdf/cache/", "/.mdf/new/")', 1))
    commit(origin)
    git(repo, "checkout", "-b", "new-ignore", head)
    home.install_entry(repo / home.ENTRY_DIR, home._host_files(core, revision(origin), home.DEFAULT_SOURCE))
    path = repo / ".gitignore"
    path.write_text(home.project_gitignore_text(path.read_text(), lines=(*home.MDF_IGNORE_LINES, "/.mdf/new/")))
    commit(repo)
    assert classify(repo, fetch, head) == "maint"



def test_target_core_must_implement_entry_channel(upstream, tmp_path, monkeypatch, python_exe):
    repo, _ = github_flow_repo(tmp_path, pr=True, origin=True)
    origin, core, fetch = upstream
    classifier = core / "scripts/mdf_core/inspection/fast_lane.py"
    supported = classifier.read_bytes()
    classifier.unlink()
    commit(origin)
    install(repo, core, revision(origin))
    base = revision(repo)
    git(repo, "push", "origin", "master")
    classifier.write_bytes(supported)
    commit(origin)
    install(repo, core, revision(origin))
    assert classify(repo, fetch, base) == "standard"
    monkeypatch.setenv("MDF_REVISION", revision(origin))
    assert classify(repo, fetch, base) == "maint"
    monkeypatch.delenv("MDF_REVISION")
    base = revision(repo)
    (core / "assets/host/SKILL.md").write_text("second upgrade")
    commit(origin)
    install(repo, core, revision(origin))
    assert classify(repo, fetch, base) == "maint"
    monkeypatch.setattr(fast_lane, "upstream", fetch)
    prepared = payload(mdf(python_exe, "trunk-pr", "--repo", str(repo)))["result"]
    assert prepared["kind"] == "adhoc"
    work = Path(prepared["worktree"])
    from mdf_core.lifecycle.delivery_state import locate
    _, ledger = locate(work)
    assert ledger["branch"] == prepared["source"] and ledger["start_commit"] == revision(repo)


@pytest.mark.parametrize("has_ignore", [True, False])
def test_entry_and_versioned_ignore_can_land_in_separate_commits(tmp_path, upstream, has_ignore):
    repo = github_flow_repo(tmp_path, pr=True)
    origin, core, fetch = upstream
    install(repo, core, revision(origin))
    ignore = repo / ".gitignore"
    if not has_ignore:
        ignore.unlink()
        commit(repo)
    base = revision(repo)
    program = core / "scripts/mdf_home.py"
    program.write_text(program.read_text().replace('"/.mdf/cache/")', '"/.mdf/cache/", "/.mdf/new/")', 1))
    commit(origin)
    home.install_entry(repo / home.ENTRY_DIR, home._host_files(core, revision(origin), home.DEFAULT_SOURCE))
    commit(repo)
    assert classify(repo, fetch, base) == "standard"
    original = ignore.read_text() if has_ignore else ""
    ignore.write_text(home.project_gitignore_text(original, lines=(*home.MDF_IGNORE_LINES, "/.mdf/new/")))
    commit(repo)
    assert classify(repo, fetch, base) == "maint"



def test_managed_ignore_resolution_preserves_target_lines(tmp_path):
    repo = github_flow_repo(tmp_path, pr=True)
    ignore = repo / ".gitignore"
    ignore.unlink()
    commit(repo)
    git(repo, "checkout", "-b", "update-ignore")
    ignore.write_text(home.project_gitignore_text(""))
    commit(repo)
    git(repo, "checkout", "master")
    ignore.write_text("/local-output/\n")
    commit(repo)
    target = revision(repo)
    expected = home.project_gitignore_text(ignore.read_text())
    git(repo, "checkout", "update-ignore")
    import subprocess
    conflict = subprocess.run(["git", "merge", "--no-ff", "--no-commit", target], cwd=repo, capture_output=True)
    assert conflict.returncode == 1 and revision(repo, "MERGE_HEAD") == target
    ignore.write_text(expected)
    commit(repo)
    assert fast_lane.classify(repo, target, "HEAD")["tier"] == "maint"



@pytest.mark.parametrize("change_only", [False, True])
def test_audit_ordinary_platform_merge_with_or_without_change(tmp_path, change_only):
    from support_delivery import write_change
    repo = github_flow_repo(tmp_path, pr=True)
    base = revision(repo)
    source = "topic/internal"
    git(repo, "checkout", "-b", source)
    (repo / "src/internal.py").write_text("# 内部说明\n")
    if change_only:
        write_change(repo, source, "internal")
    commit(repo)
    head = revision(repo)
    expected = "standard" if change_only else "code"
    assert fast_lane.classify(repo, base, head, source=source)["tier"] == expected
    git(repo, "checkout", "master")
    git(repo, "merge", "--no-ff", "--no-edit", head)
    merged = revision(repo)
    pull = {"id": 1, "url": "https://forge.invalid/pr/1", "state": "merged", "source": source,
            "target": "master", "head": head, "merge_commit": merged}
    assert audit(repo, "master", base, merged, {"pull_requests": [pull]})["verdict"] == "pass"
