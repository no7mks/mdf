"""Fact 规则路径规范化、历史 manifest 与受控计划读取。"""
import shutil

import pytest

from mdf_core.foundation.errors import MDFError
from mdf_core.lifecycle.incremental_plan import build_plan
from mdf_core.reviewing.fact_rules import normalize_rule_path, rule_paths_at
from mdf_test_support import FIXTURE, git, init_git


@pytest.mark.parametrize("raw,expected", [
    ("./.agents/rules/design.md", ".agents/rules/design.md"),
    (".agents//rules/./design.md", ".agents/rules/design.md"),
    (".agents/rules/design.md", ".agents/rules/design.md"),
])
def test_normalize_rule_path_collapses_relative_segments(raw, expected):
    assert normalize_rule_path(raw) == expected


@pytest.mark.parametrize("raw", ["/tmp/rule.md", "../rule.md", "rules/../design.md", "", "  "])
def test_normalize_rule_path_rejects_escape(raw):
    with pytest.raises(MDFError, match="rules"):
        normalize_rule_path(raw)


def _plain_then_fixture(tmp_path):
    repo = tmp_path / "repo"
    repo.mkdir()
    git(repo, "init", "-b", "master")
    (repo / "README.md").write_text("plain\n")
    git(repo, "add", ".")
    git(repo, "commit", "-m", "plain")
    base = git(repo, "rev-parse", "HEAD").stdout.strip()
    for path in FIXTURE.rglob("*"):
        if path.is_file():
            target = repo / path.relative_to(FIXTURE)
            target.parent.mkdir(parents=True, exist_ok=True)
            shutil.copy2(path, target)
    git(repo, "add", ".")
    git(repo, "commit", "-m", "init mdf")
    head = git(repo, "rev-parse", "HEAD").stdout.strip()
    return repo, base, head


def test_independent_missing_manifest_uses_contracts_only(tmp_path):
    repo, base, head = _plain_then_fixture(tmp_path)
    assert rule_paths_at(repo, base, required=False) == {".mdf/manifest.yaml", ".mdf/modules.yaml", "AGENTS.md"}
    with pytest.raises(MDFError, match="缺少"):
        rule_paths_at(repo, base, required=True)
    assert "AGENTS.md" in rule_paths_at(repo, head, required=True)


def test_controlled_plan_rejects_missing_base_manifest(tmp_path):
    repo, base, head = _plain_then_fixture(tmp_path)
    with pytest.raises(MDFError, match="缺少"):
        build_plan(repo, None, {"branch": "master", "start_commit": head}, base,
                   explicit_head=head, ref_oids={})


def test_required_manifest_reads_declared_rules(tmp_path):
    repo = tmp_path / "repo"
    shutil.copytree(FIXTURE, repo)
    init_git(repo)
    head = git(repo, "rev-parse", "HEAD").stdout.strip()
    assert "AGENTS.md" in rule_paths_at(repo, head, required=True)


def test_illegal_historical_manifest_is_not_treated_as_missing(tmp_path):
    repo, _, head = _plain_then_fixture(tmp_path)
    (repo / ".mdf/manifest.yaml").write_text("rules: []\n")
    git(repo, "add", ".mdf/manifest.yaml")
    git(repo, "commit", "-m", "bad manifest")
    bad = git(repo, "rev-parse", "HEAD").stdout.strip()
    with pytest.raises(MDFError):
        rule_paths_at(repo, bad, required=False)
    assert head != bad
