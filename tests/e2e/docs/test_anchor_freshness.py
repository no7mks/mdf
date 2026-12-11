"""真实提交、暂存层、分叉图与精细 evidence.lock 验收。"""
import json

import pytest

from mdf_core.inspection.evidence_lock import parse
from mdf_core.reviewing.fact_context import fact_context
from mdf_core.reviewing.fact_report import validate_fact_report
from mdf_core.foundation.errors import MDFError
from mdf_test_support import git, mdf, payload, run
from test_commit_fact_audit import repository, commit, report_for

DOC = "docs/system/interfaces/contract.md"
SRC = "src/mixed.py"
TEXT = "# mdf:contract:start api\nAPI = 1\n# mdf:contract:end api\nprivate = 1\n"


def page(repo, path, refs, role="system-interfaces"):
    (repo / path).write_text("---\ntitle: 契约\ndoc_type: " + role + "\nevidence:\n" + refs + "\n---\n\n# 契约\n\n行为定义。\n")


def fixture(tmp_path):
    repo, _ = repository(tmp_path)
    (repo / SRC).write_text(TEXT)
    page(repo, DOC, "  - path: " + SRC + "\n    region: api")
    return repo, commit(repo)


def issues(context, code):
    return {f["path"] for f in context["audit"]["findings"] if f["code"] == code}


def lock(python, repo, action, *args):
    return mdf(python, "evidence-lock", action, "--repo", str(repo), *args)


def record(python, repo, key):
    return lock(python, repo, "record", "--head", git(repo, "rev-parse", "HEAD").stdout.strip(), "--document", DOC,
                "--evidence", SRC, "--anchor", key)


@pytest.mark.parametrize("dirty", ["staged", "unstaged", "cancelled"])
def test_dirty_guard_precedes_filter_then_clean_private_change_passes(python_exe, tmp_path, dirty):
    repo, base = fixture(tmp_path)
    (repo / SRC).write_text(TEXT + "# private\n")
    if dirty != "unstaged":
        git(repo, "add", SRC)
    if dirty == "cancelled":
        (repo / SRC).write_text(TEXT)
    ctx = fact_context(repo, base)
    assert DOC in ctx["document_paths"] and issues(ctx, "evidence.stale") == {DOC}
    assert mdf(python_exe, "fact-audit", "--repo", str(repo), "--quick", "--against", base).returncode == 2
    for args in (("check", "--profile", "closeout", "--against", base), ("validate", "--level", "strict")):
        output = mdf(python_exe, *args, "--repo", str(repo))
        assert any(f["code"] == "evidence.stale" and f["path"] == DOC for f in json.loads(output.stdout)["findings"])
    (repo / SRC).write_text(TEXT + "# private\n")
    commit(repo)
    ctx = fact_context(repo, base)
    assert ctx["document_paths"] == [] and ctx["related_documents"] == [DOC]
    assert ctx["implementation_paths"] == [SRC] and "# private" in ctx["diff"]
    for args in (("fact-audit", "--quick", "--against", base), ("check", "--profile", "closeout", "--against", base),
                 ("validate", "--level", "strict")):
        payload(mdf(python_exe, *args, "--repo", str(repo)))
    report = report_for(ctx)
    assert validate_fact_report(ctx, report)["decision"] == "pass"
    report["related_documents"] = []
    with pytest.raises(MDFError):
        validate_fact_report(ctx, report)
    assert not (repo / ".mdf/evidence.lock").exists()


@pytest.mark.parametrize("inside", [False, True])
def test_divergent_merge_compares_doc_tree(tmp_path, inside):
    repo, base = fixture(tmp_path)
    git(repo, "checkout", "-b", "source")
    (repo / SRC).write_text(TEXT.replace("API = 1", "API = 2") if inside else TEXT + "# private\n")
    commit(repo)
    git(repo, "checkout", "main")
    (repo / DOC).write_text((repo / DOC).read_text() + "\n补充说明。\n")
    commit(repo)
    git(repo, "merge", "--no-ff", "--no-edit", "source")
    assert (DOC in issues(fact_context(repo, base), "evidence.stale")) == inside


def test_missing_historical_region_requires_review(tmp_path):
    repo, base = fixture(tmp_path)
    (repo / SRC).write_text("private = 0\n")
    (repo / DOC).write_text((repo / DOC).read_text() + "旧快照。\n")
    commit(repo)
    (repo / SRC).write_text(TEXT)
    commit(repo)
    ctx = fact_context(repo, "HEAD~1")
    assert issues(ctx, "evidence.stale") == {DOC}


@pytest.mark.parametrize("suffix", ["json", "toml", "yaml"])
def test_key_projection_isolated_from_other_page_and_format(tmp_path, suffix):
    repo, _ = repository(tmp_path)
    name = "src/runtime." + suffix
    second = DOC.replace("contract.md", "other.md")
    for doc, key in [(DOC, "a"), (second, "b")]:
        page(repo, doc, f'  - path: {name}\n    keys: ["/{key}"]')
    def write(a, reorder):
        pairs = [("a", a), ("b", 2)]
        if reorder:
            pairs.reverse()
        text = json.dumps(dict(pairs), indent=2 if reorder else None) if suffix == "json" else "\n".join(
            k + (" = " if suffix == "toml" else ": ") + str(v) for k, v in pairs)
        (repo / name).write_text(text + "\n")
    write(1, False)
    base = commit(repo)
    write(1, True)
    commit(repo)
    ctx = fact_context(repo, base)
    assert not ctx["document_paths"] and set(ctx["related_documents"]) == {DOC, second}
    write(3, True)
    commit(repo)
    ctx = fact_context(repo, base)
    assert ctx["document_paths"] == [DOC] and issues(ctx, "evidence.stale") == {DOC}


def test_two_regions_independent_lock_prune_and_resolve(python_exe, tmp_path):
    repo, _ = fixture(tmp_path)
    two = TEXT + TEXT.replace("api", "errors").replace("API", "ERROR")
    (repo / SRC).write_text(two)
    page(repo, DOC, f"  - path: {SRC}\n    region: api\n  - path: {SRC}\n    region: errors")
    base = commit(repo)
    changed = two.replace(" = 1", " = 2")
    (repo / SRC).write_text(changed)
    head = commit(repo)
    args = ["--head", head, "--document", DOC, "--evidence", SRC]
    failure = lock(python_exe, repo, "record", *args)
    assert failure.returncode and all(k in failure.stderr for k in ("region:api", "region:errors"))
    git(repo, "branch", "other")
    payload(record(python_exe, repo, "region:api"))
    first = commit(repo)
    ctx = fact_context(repo, base)
    assert [f["message"].split("#")[-1] for f in ctx["audit"]["findings"] if f["code"] == "evidence.stale"] == ["region:errors"]
    git(repo, "checkout", "other")
    payload(record(python_exe, repo, "region:errors"))
    commit(repo)
    assert run(["git", "merge", "--no-ff", first], cwd=repo).returncode != 0
    assert payload(lock(python_exe, repo, "resolve"))["records"] == 2
    git(repo, "commit", "--no-edit")
    (repo / SRC).write_text(changed + "# private\n")
    commit(repo)
    assert not issues(fact_context(repo, base), "evidence.stale")
    assert payload(lock(python_exe, repo, "prune"))["records"] == 2
    (repo / SRC).write_text(two + "# private\n")
    git(repo, "add", SRC)
    assert payload(lock(python_exe, repo, "prune"))["records"] == 0
    assert not parse((repo / ".mdf/evidence.lock").read_bytes())


@pytest.mark.parametrize("broken,code", [("private = 1\n", "anchor_missing"), (TEXT.replace(":end", ":start"), "invalid_anchor"),
                                          (TEXT + TEXT, "invalid_anchor"), (TEXT.replace("API = 1\n", ""), "invalid_anchor")])
def test_broken_region_cannot_be_locked(python_exe, tmp_path, broken, code):
    repo, base = fixture(tmp_path)
    (repo / SRC).write_text(TEXT.replace("API = 1", "API = 2"))
    commit(repo)
    payload(record(python_exe, repo, "region:api"))
    commit(repo)
    (repo / SRC).write_text(broken)
    commit(repo)
    assert DOC in issues(fact_context(repo, base), "evidence." + code)
    assert record(python_exe, repo, "region:api").returncode != 0


@pytest.mark.parametrize("label,text,code", [
    ("keys", "a: |\n  private", "anchor_unsupported"), ("keys", "a: {b: 1}", "anchor_unsupported"),
    ("keys", "a: &label 1", "anchor_unsupported"), ("keys", "a: *label", "anchor_unsupported"),
    ("keys", "a: 1\na: 2", "anchor_unsupported"), ("keys", "a: YES", "anchor_unsupported"),
    ("keys", "b: null", "anchor_missing"), ("unknown", "a: 3", "invalid_anchor"),
    ("role", "a: 3", "anchor_role"),
])
def test_current_keys_error_precedes_review_lock(python_exe, tmp_path, label, text, code):
    repo, _ = repository(tmp_path)
    name = "src/data.yaml"
    source = repo / name
    source.write_text("a: 1\n")
    page(repo, DOC, f'  - path: {name}\n    keys: ["/a"]')
    base = commit(repo)
    source.write_text("a: 2\n")
    head = commit(repo)

    def record_keys(head):
        return lock(python_exe, repo, "record", "--head", head, "--document", DOC, "--evidence", name, "--anchor", 'keys:["/a"]')

    payload(record_keys(head))
    commit(repo)
    source.write_text(text + "\n")
    if label == "unknown":
        page(repo, DOC, f"  - path: {name}\n    extra: true")
    elif label == "role":
        page(repo, DOC, "  - path: src\n    topology: files")
    head = commit(repo)
    assert DOC in issues(fact_context(repo, base), "evidence." + code)
    before = (repo / ".mdf/evidence.lock").read_bytes()
    assert record_keys(head).returncode
    assert (repo / ".mdf/evidence.lock").read_bytes() == before


def test_redundant_current_region_record_is_pruned(python_exe, tmp_path):
    repo, _ = fixture(tmp_path)
    assert payload(record(python_exe, repo, "region:api"))["records"] == 1
    assert payload(lock(python_exe, repo, "prune", "--dry-run"))["records"] == 0
    assert payload(lock(python_exe, repo, "prune"))["records"] == 0


def test_dirty_worktree_equal_to_against_still_requires_freshness(python_exe, tmp_path):
    repo, base = fixture(tmp_path)
    (repo / SRC).write_text(TEXT + "# committed private\n")
    commit(repo)
    (repo / SRC).write_text(TEXT)
    ctx = fact_context(repo, base)
    assert issues(ctx, "evidence.stale") == {DOC}
    result = mdf(python_exe, "check", "--profile", "closeout", "--against", base, "--repo", str(repo))
    assert result.returncode == 2
    assert any(f["code"] == "evidence.stale" and f["path"] == DOC for f in json.loads(result.stdout)["findings"])


def test_dev_uses_worktree_and_closeout_keeps_cancelled_index_edits(python_exe, tmp_path):
    repo, base = fixture(tmp_path)
    (repo / SRC).write_text(TEXT.replace("API = 1", "API = 2"))
    git(repo, "add", SRC)
    (repo / SRC).write_text(TEXT + "# private\n")
    args = ("--against", base, "--repo", str(repo))
    dev = payload(mdf(python_exe, "check", "--profile", "dev", *args))
    assert DOC not in dev["document_paths"]
    checked = mdf(python_exe, "check", "--profile", "closeout", *args)
    assert checked.returncode == 2
    assert DOC in json.loads(checked.stdout)["document_paths"]
    ctx = fact_context(repo, base)
    assert "API = 2" in ctx["staged_diff"] and "+# private" in ctx["diff"]
