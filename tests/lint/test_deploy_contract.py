"""内部 mdf-deploy Skill 把源仓库 HEAD 装进目标项目。"""
from __future__ import annotations
import ast
import subprocess
import sys
import textwrap
from _support import REPO_ROOT


SKILL = REPO_ROOT / ".agents" / "skills" / "mdf-deploy" / "SKILL.md"


def _ci_revision_script(template: str) -> str:
    _, after = template.split("<<'PY'\n", 1)
    lines = after.splitlines()
    end = next(index for index, line in enumerate(lines) if line.strip() == "PY")
    return textwrap.dedent("\n".join(lines[:end]))


def test_internal_skill_installs_into_the_project_cache(tmp_path) -> None:
    text = SKILL.read_text(encoding="utf-8")
    commands = text.split("## 命令", 1)[1]

    assert "name: mdf-deploy" in text
    assert "upgrade" in commands
    assert "--source" in commands
    assert "--repo" in commands
    assert "--expected-commit" in commands
    assert "mdf-deploy.sh" not in text
    assert "--home" not in commands
    assert not (REPO_ROOT / "mdf-deploy.sh").exists()
    entry_template = (REPO_ROOT / "skills" / "mdf" / "assets" / "host" / "mdf_entry.py").read_text(encoding="utf-8")
    rendered = tmp_path / "rendered_entry.py"
    rendered.write_text(
        entry_template.replace('REVISION = ""', 'REVISION = "0123456789abcdef0123456789abcdef01234567"', 1),
        encoding="utf-8",
    )
    empty = tmp_path / "empty_entry.py"
    empty.write_text(entry_template, encoding="utf-8")
    for name in ("github-actions.yml", "gitlab-ci.yml"):
        template = (REPO_ROOT / "skills/mdf/assets/ci" / name).read_text(encoding="utf-8")
        assert "MDF_SKILL" not in template
        assert "MDF_HOME" not in template
        assert "mdf_launcher.py" not in template
        assert "MDF_REVISION" in template
        assert ".agents/skills/mdf/mdf_entry.py" in template
        script = _ci_revision_script(template)
        ok = subprocess.run([sys.executable, "-B", "-c", script, str(rendered)], capture_output=True, text=True)
        assert ok.returncode == 0 and ok.stdout.strip() == "0123456789abcdef0123456789abcdef01234567"
        bad = subprocess.run([sys.executable, "-B", "-c", script, str(empty)], capture_output=True, text=True)
        assert bad.returncode != 0
    gitlab = (REPO_ROOT / "skills/mdf/assets/ci/gitlab-ci.yml").read_text(encoding="utf-8")
    assert gitlab.index('git checkout --detach "$MDF_HEAD"') < gitlab.index(".agents/skills/mdf/mdf_entry.py")


def test_entry_template_is_stdlib_only() -> None:
    path = REPO_ROOT / "skills" / "mdf" / "assets" / "host" / "mdf_entry.py"
    text = path.read_text(encoding="utf-8")
    modules = set()
    for node in ast.walk(ast.parse(text)):
        if isinstance(node, ast.Import):
            modules.update(alias.name.split(".", 1)[0] for alias in node.names)
        elif isinstance(node, ast.ImportFrom) and node.module:
            modules.add(node.module.split(".", 1)[0])
    assert modules <= sys.stdlib_module_names
    assert "mdf_home" not in text and "mdf_core" not in text
    assert text.count('REVISION = ""') == 1
    assert text.count('SOURCE = ""') == 1
    skill = (REPO_ROOT / "skills" / "mdf" / "assets" / "host" / "SKILL.md").read_text(encoding="utf-8")
    assert "mdf_entry.py" in skill and "MDF_ROOT" in skill
    assert "git clone" not in skill and ".mdf/cache" not in skill
