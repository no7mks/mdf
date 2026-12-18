"""按固定 Git 对象分类维护改动和单模块内部改动。"""
import hashlib
import json
import re
from mdf_core.foundation.globutil import glob
from pathlib import PurePosixPath

from mdf_home import ENTRY_PATHS, HomeError
from mdf_core.execution.modules import match, path_ignored, source_modules
from mdf_core.foundation.errors import MDFError
from mdf_core.inspection.entry_upgrade import MAINTENANCE, denied, entry_verifier, raw, upstream
from mdf_core.lifecycle.incremental_plan import config_paths, dependents
from mdf_core.workspace.merge_policy import ancestor, commit_paths, configured, git, manifest_at, paths, sha
from mdf_core.workspace.project_rules import validate_rules
from mdf_core.workspace.workflow_policy import integration_branch, is_github_flow, trunk_branch

DEFAULTS = {"enabled": True, "deny_paths": [], "max_files": 5, "max_lines": 150}
DENY = ("**/AGENTS.md", "**/CLAUDE.md", "**/.agents/**", "**/.claude/**", "**/.kiro/**", "**/.cursor/**",
        "**/.openclaw/**", "**/.codex/**", ".github/workflows/**", ".gitlab-ci.yml", "docs/**", "changes/**",
        "**/auth/**", "**/permission*", "**/permission*/**", "**/security/**", "**/billing/**", "**/migrations/**",
        "**/schema*", "**/schema*/**", "**/openapi*", "**/templates/**", "**/.gitattributes", ".gitmodules", "README.md", "PROJECT.md", "GLOSSARY.md", "CHANGELOG.md")
MANIFESTS = {"package.json", "pyproject.toml", "setup.py", "setup.cfg", "Cargo.toml", "go.mod", "Gemfile",
             "pom.xml", "build.gradle", "build.gradle.kts", "composer.json"}


def validate_fast_lane(manifest):
    values = manifest.get("fast_lane", {})
    if not isinstance(values, dict) or values.keys() - DEFAULTS.keys():
        denied("fast_lane 含未知键或格式错误")
    config = {**DEFAULTS, **values}
    if (type(config["enabled"]) is not bool or not isinstance(config["deny_paths"], list)
            or any(not isinstance(p, str) or not p.strip() for p in config["deny_paths"])
            or any(type(config[k]) is not int or config[k] <= 0 for k in ("max_files", "max_lines"))):
        denied("fast_lane 须声明布尔 enabled、非空 pattern 的列表及正整数护栏")
    return config


def is_entry_upgrade(source):
    return (source or "").startswith("pm/entry-")


def scope_digest(repo, base, head):
    data = raw(repo, "diff", "--raw", "--no-abbrev", "--no-renames", "-z", base, head)
    return hashlib.sha256(data).hexdigest()


def ordinary_source(source):
    """仅按名称预筛。交付资格由 eligible_source 使用目标 policy 判定。"""
    from mdf_core.lifecycle.roster import parse_role_branch
    from mdf_core.workspace.gitutil import branch_details
    return (not (source.startswith("fast/") and not re.fullmatch(r"fast/[a-z0-9]+(?:-[a-z0-9]+)*", source))
            and branch_details(source)["kind"] == "adhoc" and not source.startswith(("adhoc/", "codex/", "dev/", "qa/"))
            and not parse_role_branch(source))


def valid_code_target(repo, policy, head, target):
    return target == integration_branch(repo, policy) and ancestor(repo, policy, head)


def eligible_source(repo, source, head, policy):
    if not source:
        return True
    from mdf_core.workspace.gitutil import branch_details
    details = branch_details(source, repo=repo, ref=head, policy_ref=policy)
    if details["kind"] not in {"fast", "adhoc"} or not ordinary_source(source):
        return False
    from mdf_core.reviewing.context import blob
    from mdf_core.reconciliation.context import metadata
    default = details["slug"]
    for path in git(repo, "ls-tree", "-rz", "--name-only", head, "--", "changes/unreleased").stdout.split("\0"):
        parts = path.split("/")
        if len(parts) != 4 or parts[-1] not in {"delivery.json", "objectives.md", "CHANGE.md"}:
            continue
        if parts[2] == default:
            return False
        if parts[-1] == "delivery.json":
            try:
                record = json.loads(blob(repo, head, path))
            except ValueError as exc:
                raise MDFError("交付记录损坏", code="invalid_delivery") from exc
            if not isinstance(record, dict) or record.get("branch") == source:
                return False
        if parts[-1] == "CHANGE.md" and metadata(blob(repo, head, path))[0].get("source_branch") == source:
            return False
    return True


def guard_anchors(repo, policy, comparisons):
    from mdf_core.foundation.yamlutil import frontmatter_span, parse_yaml
    from mdf_core.inspection.evidence_anchors import declarations
    from mdf_core.inspection.evidence_lock import fact_name
    from mdf_core.inspection.evidence_snapshot import Fingerprints
    from mdf_core.inspection.scan_context import ancestors
    fingerprints = Fingerprints(repo)
    snapshot = fingerprints.snapshot(policy)
    pages = [p for p in snapshot.entries if fact_name(p)]
    snapshot.prefetch(pages)
    anchors = set()
    for p in pages:
        text = snapshot.text(p)
        start, end, _ = frontmatter_span(text)
        anchors.update(a for a in declarations(parse_yaml(text[start:end]), p) if a.kind != "content")
    for before, after, paths in comparisons:
        touched = ancestors(paths)
        for a in anchors:
            if a.path in touched and not fingerprints.unchanged(a, before, after):
                raise MDFError(f"精细锚点已变化或损坏：{a.display}", code="fast_lane_anchor_changed")


def classification(repo, policy, head, fetch, *, source=None):
    manifest = manifest_at(repo, policy)
    config = validate_fast_lane(manifest)
    entry_source = is_entry_upgrade(source) or (source and source == trunk_branch(repo, policy))
    if not config["enabled"] or (not entry_source and not eligible_source(repo, source, head, policy)):
        denied("已禁用快车道或分支有专用交付材料")
    bases = git(repo, "merge-base", "--all", policy, head).stdout.split()
    if len(bases) != 1:
        denied("需要唯一 merge-base")
    base = bases[0]
    commits = git(repo, "rev-list", "--reverse", "--topo-order", f"{policy}..{head}").stdout.split()
    changed = set(paths(repo, base, head))
    if not commits or not changed:
        denied("没有可交付改动")
    rules = {str(PurePosixPath(p)) for p in validate_rules(manifest).values()}
    verify = entry_verifier(repo, policy, fetch)
    touched = set(changed)
    history = []
    for commit in commits:
        parents = git(repo, "show", "-s", "--format=%P", commit).stdout.split()
        actual = set(commit_paths(repo, commit, parents=parents))
        touched.update(actual)
        if actual:
            if not parents:
                denied("独立根提交须走标准流程")
            # 合回已知 target 时，以引入的 target 快照核算 source 的冲突解决。
            before = parents[1] if len(parents) == 2 and ancestor(repo, parents[1], policy) else parents[0]
            history.append((before, commit, actual))
    def forbidden(path):
        return (path in rules or any(ord(c) < 32 for c in path) or PurePosixPath(path).name in MANIFESTS
                or (path.startswith(".mdf/") and path != ".mdf/evidence.lock")
                or any(glob(path, pattern) for pattern in config["deny_paths"])
                or (path not in ENTRY_PATHS and any(glob(path, pattern) for pattern in DENY)))

    code = touched - MAINTENANCE - {".mdf/evidence.lock"}
    if code:
        modules, _ = source_modules(repo, policy)
        if any(m.contract(p) for p in touched for m in modules.modules.values()):
            raise MDFError("历史改动命中 module 契约面", code="fast_lane_contract_touched")
        guard_anchors(repo, policy, [*history, (base, head, changed)])
    if config_paths(touched) or any(forbidden(p) for p in touched):
        denied("历史包含快车道禁区路径")
    revision = None
    for before, commit, actual in history:
        if actual & MAINTENANCE:
            revision = verify(before, commit, actual, final=False)
    if changed & MAINTENANCE:
        revision = verify(base, head, changed)
    result = {"base": base, "policy_ref": policy, "head": head, "paths": sorted(changed)}
    if not code:
        if (not changed <= MAINTENANCE or not touched <= MAINTENANCE or not is_github_flow(repo, policy)
                or configured(repo, policy)["mode"] != "pr"):
            denied("维护快车道仅接受 github-flow PR 的入口与托管 ignore")
        return {**result, "tier": "maint", "revision": revision}
    if entry_source:
        denied("trunk 与入口维护通道的源码改动须在独立工作分支交付")
    from mdf_core.lifecycle.release_commits import BREAKING
    if BREAKING.search(git(repo, "log", "--format=%B", f"{policy}..{head}").stdout):
        denied("历史声明了 breaking change")
    if len(code) > config["max_files"] or not (changed & code):
        denied("源码路径数量不满足护栏")
    owners = set()
    for path in code:
        matches = [m for m in modules.modules.values() if any(match(path, p) for p in m.sourceset)]
        if len(matches) != 1 or path_ignored(path, matches[0]):
            denied(f"路径缺少唯一可验证 module：{path}")
        owners.add(matches[0].name)
    if len(owners) != 1:
        denied("跨 module 改动")
    def check_size(left, right, actual):
        relevant = actual - MAINTENANCE
        specs = [":(literal)" + path for path in sorted(relevant)]
        diff = raw(repo, "diff", "--raw", "--no-renames", "-z", left, right, "--", *specs)
        for header in diff.split(b"\0")[:-1:2]:
            if any(mode not in (b"000000", b"100644", b"100755") for mode in header[1:].split()[:2]):
                denied("非普通文件须走标准流程")
        if not code & relevant:
            return
        records = raw(repo, "diff", "--no-renames", "--numstat", "-z", left, right, "--",
                      *(":(literal)" + path for path in sorted(code & relevant))).split(b"\0")
        total = 0
        for row in filter(None, records):
            adds, deletes, _ = row.split(b"\t", 2)
            if not adds.isdigit() or not deletes.isdigit():
                denied("二进制改动须走标准流程")
            total += int(adds) + int(deletes)
        if total > config["max_lines"]:
            denied("diff 超过 max_lines")
    check_size(base, head, changed)
    for before, commit, actual in history:
        if actual - MAINTENANCE:
            check_size(before, commit, actual)
    return {**result, "tier": "code", "modules": dependents(modules, owners), "module": next(iter(owners)),
            "fast_scope_digest": scope_digest(repo, base, head)}


def classify(repo, policy, head, *, source=None, fetch=None):
    policy, head = sha(repo, policy), sha(repo, head)
    try:
        return classification(repo, policy, head, fetch or upstream, source=source)
    except (MDFError, HomeError, UnicodeError, ValueError, OSError) as exc:
        return {"tier": "standard", "reason": str(exc), "reason_code": getattr(exc, "code", "fast_lane_standard"),
                "policy_ref": policy, "head": head}


def require_entry_diff(repo, target, head, source, *, fetch=None):
    result = classify(repo, target, head, fetch=fetch)
    if (result["tier"] != "maint" or not re.fullmatch(r"pm/entry-(?:ignore|[a-f0-9]{12})-[a-f0-9]{12}", source)):
        denied("入口维护核验失败，请保留返工提交并改走 adhoc PR：" + result.get("reason", source))
    return result


def require_entry_merge(repo, target, head, merged, source, *, fetch=None):
    require_entry_diff(repo, target, head, source, fetch=fetch)
    changed = set(paths(repo, target, merged))
    if not changed <= MAINTENANCE:
        denied("merge resolution 含维护范围外的改动")
    if changed:
        config = validate_fast_lane(manifest_at(repo, target))
        if any(glob(p, pattern) for p in changed for pattern in config["deny_paths"]):
            denied("merge resolution 命中项目禁区")
        try:
            entry_verifier(repo, target, fetch or upstream)(target, merged, changed)
        except (HomeError, OSError, UnicodeError, ValueError) as exc:
            denied(str(exc))
