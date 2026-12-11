"""快车道配置、递归 glob 和 receipt 边界。"""
import pytest

from mdf_core.foundation.errors import MDFError
from mdf_core.inspection.fast_lane import glob, validate_fast_lane
from mdf_core.inspection.validate_manifest import validate_manifest
from mdf_test_support import copy_fixture


@pytest.mark.parametrize(("path", "pattern", "expected"), [
    ("auth/service.py", "**/auth/**", True), ("src/one/auth/service.py", "**/auth/**", True),
    ("src/a/b/c.py", "src/**/c.py", True), ("src/c.py", "src/**/c.py", True),
    ("src/a/c.py", "src/*.py", False), ("billingx/test.py", "**/billing/**", False)])
def test_recursive_glob(path, pattern, expected):
    assert glob(path, pattern) is expected


@pytest.mark.parametrize("config", [None, {"enabled": 1}, {"deny_path": []}, {"deny_paths": [" "]},
                                    {"deny_paths": "a"}, {"max_files": True}, {"max_lines": 0}, {"max_lines": 1.2}])
def test_bad_configuration_fails_closed(config):
    with pytest.raises(MDFError):
        validate_fast_lane({"fast_lane": config})


def test_actual_manifest_validation(tmp_path):
    repo = copy_fixture(tmp_path)
    manifest = repo / ".mdf/manifest.yaml"
    manifest.write_text(manifest.read_text() + "fast_lane:\n  deny_path: []\n")
    findings = []
    validate_manifest(repo, findings)
    assert "manifest.fast_lane" in {f.code for f in findings}


@pytest.mark.parametrize(("target_current", "same_tree", "expected"), [
    (True, True, "pass"), (False, True, "violation"), (True, False, "violation"),
])
def test_platform_audit_checks_ordinary_light_review(monkeypatch, target_current, same_tree, expected):
    from types import SimpleNamespace
    from mdf_core.inspection import fast_lane, push_audit
    from mdf_core.workspace import gitutil

    def read_git(repo, command, *args):
        if command == "rev-parse":
            assert args == ("candidate^{tree}", "merged^{tree}")
            return SimpleNamespace(stdout="tree-a tree-a" if same_tree else "tree-a tree-b")
        assert command == "show"
        return SimpleNamespace(stdout="target candidate")
    monkeypatch.setattr(push_audit, "git", read_git)
    monkeypatch.setattr(push_audit, "commit_paths", lambda *_: [])
    monkeypatch.setattr(push_audit, "_platform_merge", lambda *_: {"source": "topic/internal"})
    monkeypatch.setattr(gitutil, "delivery_kind", lambda *args, **kwargs: "adhoc")
    monkeypatch.setattr(fast_lane, "eligible_source", lambda *_: True)
    monkeypatch.setattr(fast_lane, "classify", lambda *args, **kwargs: {"tier": "code"})
    monkeypatch.setattr(fast_lane, "integration_branch", lambda *_: "develop")
    monkeypatch.setattr(fast_lane, "ancestor", lambda *_: target_current)
    verdict, reason, _ = push_audit.classify(None, "merged", "develop", {}, "", trunk="master", github=False)
    assert verdict == expected
    assert reason == ("platform_merge" if expected == "pass" else "invalid_fast_merge")
