"""evidence 仅为 path 列表。"""
from mdf_test_support import *  # noqa: F403


def test_frontmatter_evidence_accepts_paths_only():
    load_core_module()
    from mdf_core.inspection.validate_evidence import frontmatter_evidence

    assert frontmatter_evidence({"evidence": ["src/a.py", "src/b.py"]}) == [
        "src/a.py",
        "src/b.py",
    ]
    from mdf_core.foundation.errors import MDFError
    import pytest
    for invalid in ({"evidence": [{"path": "src/a.py", "verification": "ignored"}]},
                    {"evidence": {"paths": ["src/a.py"]}}, {}):
        with pytest.raises(MDFError) as exc:
            frontmatter_evidence(invalid)
        assert exc.value.code == "evidence.invalid_anchor"
