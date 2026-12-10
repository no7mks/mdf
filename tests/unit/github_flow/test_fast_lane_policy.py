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
