"""运行两份 CI 模板中的初始化 shell，确保 Core 只由基线或 runner pin 决定。"""
import os
import subprocess
import textwrap

import pytest

from mdf_test_support import git, skill_dir
from support_delivery import commit


@pytest.mark.parametrize("platform", ["github", "gitlab"])
def test_ci_bootstrap_uses_only_policy_or_pin(tmp_path, platform):
    file = "github-actions.yml" if platform == "github" else "gitlab-ci.yml"
    template = (skill_dir("mdf") / "assets/ci" / file).read_text()
    start = template.index('if [ -z "\x24{MDF_REVISION:-}" ]; then')
    indentation = template[template.rfind("\n", 0, start) + 1:start]
    end = template.index(indentation + "fi\n", start) + len(indentation + "fi\n")
    shell = textwrap.dedent(indentation + template[start:end]) + '\nprintf "%s\\n" "$MDF_REVISION"\n'
    repo = tmp_path / "repo"
    repo.mkdir()
    git(repo, "init", "-b", "trunk")
    (repo / "seed").write_text("project")
    commit(repo)
    absent = git(repo, "rev-parse", "HEAD").stdout.strip()
    entry = repo / ".agents/skills/mdf/mdf_entry.py"
    entry.parent.mkdir(parents=True)
    entry.write_text('REVISION = "' + "a" * 40 + '"\n')
    commit(repo)
    policy = git(repo, "rev-parse", "HEAD").stdout.strip()
    entry.write_text('REVISION = "' + "b" * 40 + '"\n')
    commit(repo)
    def run(ref, pin="", *, push=False):
        env = {**os.environ, "MDF_POLICY": ref, "MDF_REVISION": pin, "CI_COMMIT_BEFORE_SHA": ref}
        if platform == "gitlab" and push:
            env.pop("MDF_POLICY")
        return subprocess.run(["sh", "-ec", shell], cwd=repo, env=env, capture_output=True, text=True)
    for push in (False, True):
        accepted = run(policy, push=push)
        assert accepted.returncode == 0 and accepted.stdout.strip() == "a" * 40
        for first in (absent, "0" * 40):
            failed = run(first, push=push)
            assert failed.returncode and "MDF_REVISION" in failed.stderr
            pinned = run(first, "c" * 40, push=push)
            assert not pinned.returncode and pinned.stdout.strip() == "c" * 40
    assert "--mdf-source" not in template and '--backend "$MDF_BACKEND"' in template
