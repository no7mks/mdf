"""PR mode 配置、路径例外与 Git 历史检查。"""
from pathlib import Path
from fnmatch import fnmatchcase

from mdf_core.foundation.errors import MDFError
from mdf_core.foundation.paths import load_manifest, manifest_path
from mdf_core.foundation.yamlutil import parse_yaml
from mdf_core.workspace.gitutil import run

HOSTS = (".agents/", ".claude/", ".codex/", ".cursor/", ".kiro/", ".openclaw/")


def git(repo, *args, check=True):
    return run(["git", *args], cwd=repo, check=check)


def config(manifest):
    value = manifest.get("closeout", {"mode": "local"})
    if (not isinstance(value, dict) or set(value) - {"mode", "provider", "trivial_paths"}
            or value.get("mode") not in ("local", "pr")
            or (value.get("mode") == "pr" and value.get("provider") not in ("github", "gitlab"))
            or ("provider" in value and value["provider"] not in ("github", "gitlab"))):
        raise MDFError("closeout 需要 mode: local|pr；pr 需要 provider: github|gitlab", code="invalid_closeout")
    patterns = value.get("trivial_paths")
    if patterns is not None and (not isinstance(patterns, list)
                                 or any(not isinstance(p, str) or not p.strip() for p in patterns)):
        raise MDFError("closeout.trivial_paths 必须为非空路径 pattern 的列表", code="invalid_closeout")
    if "trivial_paths" in value and patterns is None:
        raise MDFError("closeout.trivial_paths 不能为 null", code="invalid_closeout")
    return dict(value)


def manifest_at(repo, ref):
    commit = sha(repo, ref)
    from mdf_core.reviewing.evidence import current_session
    session = current_session(repo)
    if session is not None:
        raw = session.manifest_show(
            commit,
            lambda: git(repo, "show", f"{commit}:.mdf/manifest.yaml").stdout,
            consumer="merge_policy.manifest_at",
        )
        return parse_yaml(raw)
    return parse_yaml(git(repo, "show", f"{commit}:.mdf/manifest.yaml").stdout)


def configured(repo, ref=None):
    if ref is not None:
        return config(manifest_at(repo, ref))
    return config(load_manifest(repo)) if manifest_path(repo).is_file() else {"mode": "local"}


def configured_delivery(repo, source, *, data=None, ref=None):
    from mdf_core.lifecycle.support_line import support_hotfix
    from mdf_core.workspace.changelog_sync import sync_version, state_path
    from mdf_core.lifecycle.delivery_state import read_json
    version = sync_version(source)
    if version and state_path(repo, version).is_file():
        state = read_json(state_path(repo, version))
        if state.get("branch") != source:
            raise MDFError("同步回执与 pm source 不符", code="pull_state_changed")
        return config({"closeout": state["settings"]})
    settings = configured(repo)
    if settings["mode"] == "pr" and support_hotfix(repo, source, data=data, ref=ref):
        settings["mode"] = "local"
    return settings


def sha(repo, ref):
    from mdf_core.reviewing.evidence import current_session
    session = current_session(repo)
    if session is not None:
        return session.commit_oid(
            ref,
            "replace",
            lambda: git(repo, "rev-parse", "--verify", f"{ref}^{{commit}}").stdout.strip(),
            consumer="merge_policy.sha",
        )
    return git(repo, "rev-parse", "--verify", f"{ref}^{{commit}}").stdout.strip()


def local_head(repo, branch):
    ref = git(repo, "rev-parse", "--verify", "--quiet", f"refs/heads/{branch}", check=False)
    if ref.returncode not in (0, 1):
        raise MDFError("无法核对本地分支", code="command_failed", details={"branch": branch})
    return ref.stdout.strip() if ref.returncode == 0 else None


def ancestor(repo, older, newer):
    from mdf_core.reviewing.evidence import current_session
    session = current_session(repo)
    if session is not None:
        def _probe():
            proc = git(repo, "merge-base", "--is-ancestor", older, newer, check=False)
            return proc.returncode, proc.stderr

        return session.is_ancestor(older, newer, "replace", _probe, consumer="merge_policy.ancestor")
    return git(repo, "merge-base", "--is-ancestor", older, newer, check=False).returncode == 0


def maintenance(path):
    return path == "AGENTS.md" or path.startswith((".mdf/", *HOSTS))


def trivial(repo, path):
    patterns = configured(repo).get("trivial_paths")
    return maintenance(path) if patterns is None else any(fnmatchcase(path, p) for p in patterns)


def trivial_commits(repo, before, after):
    """逐笔检查全部独有历史，避免最终 diff 或 revert 掩盖 non-trivial。"""
    commits = git(repo, "rev-list", f"{before}..{after}").stdout.split()
    return all(all(trivial(repo, p) for p in commit_paths(repo, c)) for c in commits)


def document(path):
    return maintenance(path) or path.startswith(("docs/", "changes/")) or ("/" not in path and path.endswith(".md"))


def paths(repo, before, after):
    return [p for p in git(repo, "diff", "--no-renames", "--name-only", "-z", before, after).stdout.split("\0") if p]


def commit_paths(repo, commit, *, parents=None):
    if parents is None:
        parents = git(repo, "show", "-s", "--format=%P", commit).stdout.split()
    if len(parents) > 2:
        raise MDFError("不支持 octopus merge 的例外判定", code="unknown_merge")
    if len(parents) == 2:
        raw = git(repo, "show", "--remerge-diff", "--format=", "--name-only", "--no-renames", "-z", commit).stdout
        return [p for p in raw.split("\0") if p]
    if parents:
        return paths(repo, parents[0], commit)
    return [p for p in git(repo, "ls-tree", "-rz", "--name-only", commit).stdout.split("\0") if p]


def planning_only(repo, before, after):
    if not all(document(p) for p in paths(repo, before, after)):
        return False
    commits = git(repo, "rev-list", f"{before}..{after}").stdout.split()
    return all(all(document(p) for p in commit_paths(repo, commit)) for commit in commits)


def protected_target(repo, target):
    """PR mode 下禁止本地直接合入的分支：gitflow 的 trunk/develop，github-flow 的 trunk 与 support/*。"""
    from mdf_core.workspace.workflow_policy import GITHUB_FLOW, workflow_config
    cfg = workflow_config(repo, "HEAD")
    if cfg["model"] == GITHUB_FLOW:
        return target == cfg["trunk"] or target.startswith("support/")
    return target in {cfg["trunk"], "develop"}


def require_merge(repo, source, target, *, delivery=False):
    from mdf_core.workspace.workflow_policy import forbid_support_to_trunk
    if manifest_path(repo).is_file():
        forbid_support_to_trunk(repo, source, target)
    if (not manifest_path(repo).is_file() or configured(repo, "HEAD")["mode"] != "pr"
            or not protected_target(repo, target)):
        return
    incoming = sha(repo, source)
    if ancestor(repo, incoming, "HEAD"):
        return
    from mdf_core.lifecycle.support_line import support_hotfix
    if target.startswith("support/") and support_hotfix(repo, source, target=target, ref=incoming):
        if not delivery:
            raise MDFError("support hotfix 须通过交付的 merge 核验增量验收后合入", code="delivery_merge_required")
        return
    from mdf_core.workspace.workflow_policy import GITFLOW, workflow_config
    cfg = workflow_config(repo, "HEAD")
    if cfg["model"] == GITFLOW:
        trunk = git(repo, "rev-parse", "--verify", f"refs/heads/{cfg['trunk']}", check=False)
        if target == "develop" and not trunk.returncode and ancestor(repo, incoming, trunk.stdout.strip()):
            return
        if (target == cfg["trunk"] and source in {"planning", "refs/heads/planning"}
                and planning_only(repo, "HEAD", incoming)):
            return
    raise MDFError(f"PR mode 禁止直接合入 {target}；请创建 PR/MR", code="pr_required")
