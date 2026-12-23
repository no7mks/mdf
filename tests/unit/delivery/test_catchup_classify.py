"""incremental-integration-plan 的纯函数：路径分类与 depends_on 反向传递。"""
from __future__ import annotations
from mdf_test_support import *  # noqa: F403

load_core_module()
from mdf_core.execution.modules import parse_modules  # noqa: E402
from mdf_core.foundation.yamlutil import parse_yaml  # noqa: E402
from mdf_core.lifecycle.incremental_plan import classify, dependents  # noqa: E402


@pytest.mark.parametrize("path,kind", [
    ("src/a.py", "code"), ("GLOSSARY.md", "fact"), ("docs/system/interfaces/api.md", "fact"),
    ("docs/user-guide/README.md", "fact"), ("docs/proposals/x.md", "material"),
    ("changes/unreleased/x/objectives.md", "material"), ("README.md", "material"),
    ("src/objectives.md", "material"), ("tests/test_a.py", "code"),
])
def test_classify(path, kind):
    assert classify(path) == kind


def module(name, depends=""):
    return (f"  {name}:\n    sourceset: ['{name}/**']\n    ignore: []\n    lint: 'true'\n    build: 'true'\n"
            + "".join(f"    {s}:\n      command: 'true'\n      tests: ['t/**']\n" for s in ("quick", "smoke", "release"))
            + "    named: []\n" + (f"    depends_on: [{depends}]\n" if depends else ""))


def test_dependents_follow_depends_on_transitively_and_default_to_touched():
    flat = parse_modules(parse_yaml("modules:\n" + module("a") + module("b")))
    assert dependents(flat, {"a"}) == ["a"]
    chain = parse_modules(parse_yaml("modules:\n" + module("a") + module("b", "a") + module("c", "b") + module("d")))
    assert dependents(chain, {"a"}) == ["a", "b", "c"]
    assert dependents(chain, {"d"}) == ["d"]


def selection(*, own=(), upstream=(), branch=(), rules=(), graph="chain", overlap=False, ignore_rule=False):
    from mdf_core.lifecycle.incremental_plan import verify_scope
    first = module("a").replace("'a/**'", "'a/**', 'docs/rules/design.md'")
    ignore = "    ignore:\n      - pattern: a/gen.py\n        reason: 生成代码"
    if ignore_rule:
        ignore += "\n      - pattern: docs/rules/design.md\n        reason: 自动同步"
    last = module("d").replace("'d/**'", "'d/**', 'a/gen.py', 'a/shared.py'") if overlap else module("d")
    config = parse_modules(parse_yaml(
        "modules:\n" + first.replace("    ignore: []", ignore)
        + module("b", "a" if graph == "chain" else "") + module("c", "b" if graph != "flat" else "") + last))
    return verify_scope(Path("."), config, set(own), set(upstream), set(branch), set(rules))


@pytest.mark.parametrize("graph,path,expected", [
    ("chain", "a/x.py", "abc"), ("chain", "c/x.py", "c"), ("partial", "a/x.py", "a"), ("flat", "a/x.py", "ad"),
])
def test_incremental_scope(graph, path, expected):
    scope = selection(upstream=[path], branch=["d/old.py"], graph=graph)
    assert scope["modules"] == list(expected) and scope["paths"] == [path]
    assert scope["depends_on_declared"] == (graph != "flat")
    assert scope["reasons"] == ([dict(kind="branch", path="d/old.py", modules=["d"])] if graph == "flat" else [])


@pytest.mark.parametrize("path", ["tool.py", ".github/workflows/test.yml", "AGENTS.md", ".agents/rules/review.md"])
@pytest.mark.parametrize("mixed", [False, True])
def test_unowned_inputs_expand_even_after_owner_match(path, mixed):
    rule = path.endswith(".md")
    scope = selection(upstream=[path], own=["c/x.py"] if mixed else [], rules=[path] if rule else [])
    assert scope["action"] == "smart" and scope["modules"] == list("abcd")
    assert (path in scope["paths"]) == (classify(path) == "code")
    assert dict(kind="unowned", path=path) in scope["reasons"]
    assert any(r["kind"] == "rule" for r in scope["reasons"]) == rule


@pytest.mark.parametrize("path", ["uv.lock", "requirements-dev.txt", ".mdf/modules.yaml", "docs/system/testing/guide.md"])
def test_configuration_scope(path):
    scope = selection(own=[path])
    assert scope["modules"] == list("abcd") and scope["paths"] == [path]
    assert dict(kind="config", path=path) in scope["reasons"]


def test_rule_ownership_and_ignore_are_independent():
    path = "docs/rules/design.md"
    assert selection(own=[path], rules=[path])["modules"] == list("abc")
    scope = selection(own=[path], rules=[path], ignore_rule=True)
    assert scope["modules"] == list("abcd") and not scope["paths"]
    assert {r["kind"] for r in scope["reasons"]} == {"rule", "unowned", "ignore"}


def test_ignore_precedes_interaction_and_preserves_other_owners():
    gen = "a/gen.py"
    for args in (dict(own=[gen]), dict(upstream=[gen]), dict(upstream=[gen], branch=["d/old.py"])):
        scope = selection(graph="flat", **args)
        assert scope["action"] == "skip" and scope["paths"] == scope["modules"] == []
        assert scope["reasons"][0] == dict(kind="ignore", path=gen, module="a", pattern=gen, reason="生成代码")
        assert scope["reasons"][-1]["kind"] == "skip"
    assert selection(upstream=["c/x.py"], branch=[gen], graph="flat")["modules"] == ["c"]
    assert selection(own=[gen], upstream=["a/x.py"])["paths"] == ["a/x.py"]
    assert selection(upstream=[gen], overlap=True)["modules"] == ["d"]
    assert selection(upstream=["a/shared.py"], overlap=True)["modules"] == list("abcd")


def test_fixed_head_missing_manifest_never_uses_worktree(tmp_path):
    from mdf_core.foundation.errors import MDFError
    from mdf_core.lifecycle.incremental_plan import build_plan
    from mdf_core.workspace.workflow_policy import target_for

    repo = copy_fixture(tmp_path)
    manifest = repo / ".mdf/manifest.yaml"
    original = manifest.read_bytes()
    manifest.unlink()
    init_git(repo)
    head = git(repo, "rev-parse", "HEAD").stdout.strip()
    manifest.write_bytes(original)
    branch = "feature/demo"
    assert target_for(repo, branch, ref=head) == "develop"
    with pytest.raises(MDFError) as missing:
        target_for(repo, branch, policy_ref=head)
    assert missing.value.code == "not_initialized"
    with pytest.raises(MDFError) as missing:
        build_plan(repo, None, {"branch": branch}, head, explicit_head=head, ref_oids={})
    assert missing.value.code == "not_initialized"
