"""incremental-integration-plan：按 base..HEAD 的拓扑图（0/1/多次 merge）独立判定 review/verify/fact 动作；只读。"""
import re
from pathlib import PurePosixPath

from mdf_core.execution.verification import FIXED_INPUTS, LOCKFILES
from mdf_core.execution.modules import match, source_modules
from mdf_core.foundation.errors import MDFError, emit
from mdf_core.foundation.paths import is_evidence_lock
from mdf_core.lifecycle.delivery_state import locate, safe, split_objectives_steps
from mdf_core.reviewing.fact_rules import CONTRACTS, declared_rule_paths, manifest_at_tree, rule_paths_at
from mdf_core.workspace.gitutil import repo_path, require_git_root
from mdf_core.workspace.merge_policy import ancestor, git, sha
from mdf_core.workspace.workflow_policy import integration_branch, trunk_branch, target_for

MATERIAL_NAMES = {"objectives.md", "code-review.md", "fact-audit.md", "CHANGE.md", "incremental-integration-verification-report.json"}
BASELINE = re.compile(r"(?m)^[ \t]*(?:- )?incremental-integration 基线：([0-9a-f]{40})")
REWORK = re.compile(r"(?m)^[ \t]*(?:- )?PR 返工：([0-9a-f]{40})\.\.[0-9a-f]{40}")


def classify(path):
    """fact：事实页；material：账本/文档；code：其余（是否被 module 拥有另判）。"""
    if path == "GLOSSARY.md" or (path.endswith(".md") and path.startswith(("docs/user-guide/", "docs/system/"))):
        return "fact"
    name = path.rsplit("/", 1)[-1]
    if (is_evidence_lock(path) or name in MATERIAL_NAMES or path.startswith(("changes/", "docs/")) or ("/" not in path and name.endswith(".md"))):
        return "material"
    return "code"


def _lines(repo, *args):
    return [x for x in git(repo, *args).stdout.split("\0") if x]


def commit_paths(repo, commit):
    return set(_lines(repo, "diff-tree", "--no-commit-id", "--name-only", "-r", "--root", "--no-renames", "-z", commit))


def resolve_base(repo, root, explicit):
    if explicit:
        return sha(repo, explicit)
    objectives = safe(repo, root / "objectives.md").read_text(encoding="utf-8")
    for pattern in (BASELINE, REWORK):
        found = pattern.findall(objectives)
        if found:
            return found[-1]
    relative = (root / "objectives.md").relative_to(repo).as_posix()
    commits = git(repo, "log", "--reverse", "--format=%H", "-G^- \\[[xX]\\] fact", "--", relative).stdout.split()
    for commit in commits:
        version = git(repo, "show", f"{commit}:{relative}", check=False)
        _, steps, _ = split_objectives_steps(version.stdout)
        if not version.returncode and re.search(r"(?m)^- \[[xX]\] fact", steps):
            return commit
    raise MDFError("无法确定 incremental-integration 基线，请用 --base 指定", code="missing_integration_base")


def target_refs(repo, data, head):
    target = target_for(repo, data["branch"], data=data, policy_ref=head)
    names = {target, integration_branch(repo, head), trunk_branch(repo, head)} - {None}
    refs = [f"refs/{kind}/{name}" for name in sorted(names) for kind in ("remotes/origin", "heads")]
    result = {}
    for ref in refs:
        resolved = git(repo, "--no-replace-objects", "rev-parse", "--verify", "-q", f"{ref}^{{commit}}", check=False)
        if not resolved.returncode:
            result[ref] = resolved.stdout.strip()
        elif resolved.returncode != 1:
            raise MDFError(f"无法核对增量目标 {ref}", code="command_failed")
    return result


def upstream_merge(repo, parents, refs):
    return len(parents) > 1 and all(any(ancestor(repo, p, ref) for ref in refs) for p in parents[1:])


def graph(repo, left, refs, head):
    """left..HEAD 的 merge 与普通提交划分：上游并入集、本分支自身提交、各 merge 冲突解决净改动。"""
    merges = []
    own, incoming = _partition_commits(repo, left, refs, head, merges=merges)
    return merges, own, incoming


def _partition_commits(repo, left, refs, head, *, merges=None):
    """按当前目标划分普通提交，仅在调用方需要 merge 明细时读取冲突解决。"""
    incoming, ordinary = set(), []
    # 同一次 Git 遍历中保留原生顺序和双亲顺序，不在 Python 中推断可达性。
    for line in git(repo, "rev-list", "--reverse", "--parents", f"{left}..{head}").stdout.splitlines():
        commit, *parents = line.split()
        if len(parents) < 2:
            ordinary.append(commit)
            continue
        kind = "upstream" if upstream_merge(repo, parents, refs) else "internal"
        if kind == "upstream":
            incoming |= set(git(repo, "rev-list", "--no-merges", commit, f"^{parents[0]}").stdout.split())
        if merges is None:
            continue
        merged = git(repo, "show", "--remerge-diff", "--format=", "--name-only", "--no-renames", "-z", commit, check=False)
        known = not merged.returncode and len(parents) == 2
        resolution = _lines(repo, "diff", "--name-only", "--no-renames", "-z", f"{commit}^1", commit) \
            if not known else [x for x in merged.stdout.split("\0") if x]
        merges.append({"commit": commit, "kind": kind, "parents": len(parents),
                       "resolution_known": known, "resolution_paths": sorted(resolution)})
    own = [c for c in ordinary if c not in incoming]
    return own, incoming


def surface(repo, commits):
    from mdf_core.reviewing.git_evidence import batch
    if not commits:
        return set()
    raw = batch(repo, ["diff-tree", "--stdin", "--no-commit-id", "--name-only", "-r", "--root", "--no-renames", "-z"], commits)
    return set(raw.decode().split("\0")) - {""}


def rule_paths(repo, ref=None):
    from mdf_core.foundation.paths import load_manifest
    from mdf_core.workspace.merge_policy import manifest_at
    manifest = manifest_at(repo, ref) if ref else load_manifest(repo)
    return CONTRACTS | {path for _, path in declared_rule_paths(manifest)}


def config_paths(paths):
    """影响验证环境的配置：固定输入、lockfile、requirements*.txt。"""
    return sorted(p for p in paths if any(match(p, f) for f in FIXED_INPUTS) or p.rsplit("/", 1)[-1] in LOCKFILES
                  or (p.rsplit("/", 1)[-1].startswith("requirements") and p.endswith(".txt")))


def dependents(config, touched):
    """沿 depends_on 反向传递；未声明任何依赖图时只返回 touched。"""
    result, changed = set(touched), True
    while changed:
        changed = False
        for module in config.modules.values():
            if module.name not in result and result & set(module.depends_on):
                result.add(module.name)
                changed = True
    return sorted(result)


def verify_scope(repo, config, local, upstream, branch, rules):
    """只过滤 Verify 的普通实现。配置与规则仍按各自身份触发。"""
    reasons, excluded = [], set()
    declared = any(m.depends_on for m in config.modules.values())
    up_config = config_paths(upstream)
    configs = set(config_paths(local)) | set(up_config)
    branch_config = config_paths(branch)
    local, upstream, branch = ({p for p in paths if classify(p) == "code"} for paths in (local, upstream, branch))
    if declared or not (upstream or up_config):
        branch = set()
    owners = {}
    ignore_rules = config.all_ignore_rules()
    for path in sorted(local | upstream | branch | rules | configs):
        owners[path] = config.modules_for_paths(repo, [path])
        matches = sorted({(name, rule.pattern, rule.reason) for name, rule in ignore_rules
                          if config.ignore_matches(path, name, rule)})
        for name, pattern, reason in matches:
            reasons.append(dict(kind="ignore", path=path, module=name, pattern=pattern, reason=reason))
        if matches and not owners[path]:
            excluded.add(path)

    paths = ((local | upstream) - excluded) | configs
    selected = set()
    for path in sorted(paths | rules):
        if path in rules:
            reasons.append(dict(kind="rule", path=path, modules=owners[path]))
        if path in configs:
            reasons.append(dict(kind="config", path=path))
        elif not owners[path]:
            reasons.append(dict(kind="unowned", path=path))
        selected.update(config.modules if path in configs or not owners[path] else owners[path])
    if not declared and (upstream - excluded or up_config) and (branch - excluded or branch_config):
        for path in sorted(branch - excluded):
            if owners[path]:
                reasons.append(dict(kind="branch", path=path, modules=owners[path]))
                selected.update(owners[path])
    if not selected:
        reasons.append(dict(kind="skip", reason="本轮没有需要验证的代码、配置或直接规则变动"))
    return dict(action="smart" if selected else "skip", modules=dependents(config, selected),
                paths=sorted(paths), depends_on_declared=declared, reasons=reasons)


def current_files(repo, base, head, paths, merges):
    """按 literal 路径分批核实文件及父目录，区分历史缺席和异常对象。"""
    from mdf_core.reviewing.git_evidence import batch, reachable

    parents = set()
    for path in paths:
        item = PurePosixPath(path)
        if item.is_absolute() or not item.parts or item.as_posix() != path or any(part.lower() in {"..", ".git"} for part in item.parts):
            raise MDFError(f"非法增量路径：{path}", code="audit.scope_path")
        parents.update(str(parent) for parent in item.parents if parent.parts)
    names = paths | parents
    entries, links = {}, set()
    ordered = sorted(names)
    for start in range(0, len(ordered), 128):
        rows = _lines(repo, "--no-replace-objects", "--literal-pathspecs", "ls-tree", "-z", head, "--", *ordered[start:start + 128])
        for row in rows:
            meta, path = row.split("\t", 1)
            mode, kind, oid = meta.split()
            if path not in names or (mode == "040000" and kind == "tree"):
                continue
            if mode == "120000" and kind == "blob" and path not in parents:
                links.add(path)
            elif mode not in {"100644", "100755"} or kind != "blob":
                raise MDFError(f"{head}:{path} 不是普通文件或目录", code="audit.scope_path")
            if path in paths:
                entries[path] = oid
    if entries:
        oids = sorted(set(entries.values()))
        info = batch(repo, ["cat-file", "--batch-check=%(objectname) %(objecttype)"], oids)
        verified = set(info.decode().splitlines())
        for path, oid in entries.items():
            if f"{oid} blob" not in verified:
                raise MDFError(f"{head}:{path} 无法核对文件对象 {oid}", code="audit.scope_path")
    if links:
        # 嵌套 merge 的 incoming 可含 base 已有的提交。仅历史触及的链接仍留在审查与 Fact 原集合。
        touched = surface(repo, reachable(repo, "--no-merges", head, "^" + base))
        for path in sorted(links):
            before = _lines(repo, "--no-replace-objects", "--literal-pathspecs", "ls-tree", "-z", base, "--", path)
            if (before != [f"120000 blob {entries[path]}\t{path}"] or path in touched
                    or any(not m["resolution_known"] or path in m["resolution_paths"] for m in merges)):
                raise MDFError(f"{head}:{path} 无法证明 symlink 仅在基线前触及", code="audit.scope_path")
    return entries.keys() - links


def path_inputs(repo, base, head, manifest, config, fact, merges):
    """只投影固定树中能给 paths 的普通文件，原始列表仍用于历史对账。"""
    from mdf_core.foundation.constants import FACT_ROOTS
    from mdf_core.inspection.code_size import is_source

    roots = manifest.get("implementation_roots")
    if not isinstance(roots, list) or not roots or any(
            not isinstance(r, str) or not r.strip() or PurePosixPath(r).is_absolute() or ".." in PurePosixPath(r).parts for r in roots):
        raise MDFError(f"{head} 的 implementation_roots 非法", code="invalid_manifest")
    roots = {PurePosixPath(r) for r in roots}
    implementation, facts = set(fact["implementation"]), set(fact["facts"])
    files = current_files(repo, base, head, implementation | facts, merges)

    def applicable(name):
        path = PurePosixPath(name)
        return roots.intersection(path.parents) or is_source(path) or config.fact_owns(name)

    return dict(implementation=sorted(p for p in implementation & files if applicable(p)),
                documents=sorted(p for p in facts & files if p.endswith(".md")
                                 and any(p.startswith(root + "/") for root in FACT_ROOTS)))


def build_plan(repo, root, data, explicit_base=None, *, explicit_head=None, ref_oids=None):
    head = sha(repo, explicit_head or "HEAD")
    base = resolve_base(repo, root, explicit_base)
    config = source_modules(repo, head)[0]
    manifest = manifest_at_tree(repo, head, required=True)
    rules = CONTRACTS | {path for _, path in declared_rule_paths(manifest)}
    if not ancestor(repo, base, head):
        raise MDFError("incremental-integration 基线不是 HEAD 的祖先", code="invalid_integration_base")
    if ref_oids is None:
        ref_oids = target_refs(repo, data, head)
    refs, targets = sorted(ref_oids), list(ref_oids.values())
    merges, own, incoming = graph(repo, base, targets, head)
    start = data.get("start_commit") or base
    branch_own = own if start == base else _partition_commits(repo, start, targets, head)[0]

    def counted_code(paths):
        """无 module 的根脚本、CI 与 lockfile 同样计入 review、verify 与 fact。"""
        return sorted(p for p in paths if classify(p) == "code")

    own_paths, up_paths = surface(repo, own), surface(repo, incoming)
    resolution = sorted({p for m in merges for p in m["resolution_paths"] if classify(p) != "material"})
    unknown = [m["commit"] for m in merges if not m["resolution_known"]]
    branch_paths = own_paths if branch_own == own else surface(repo, branch_own)
    from mdf_core.reviewing.testing_inputs import integration_inputs, testing_page
    touched = own_paths | up_paths | set(resolution)
    inputs = integration_inputs(repo, touched, set(own) | incoming, merges)
    testing = {path for _, _, path in inputs}
    descriptions = {p for p in touched if testing_page(p)} - testing
    own_code, res_code, up_code = counted_code(own_paths), counted_code(resolution), counted_code(up_paths)
    branch_code = counted_code(branch_paths)
    shared = sorted(set(branch_code) & set(up_code))
    interaction_modules = config.interacting(config.modules_for_paths(repo, branch_code),
                                             config.modules_for_paths(repo, up_code))
    module_files = sorted(p for p in up_code if set(config.modules_for_paths(repo, [p])) & set(interaction_modules))
    contract = sorted((own_paths | up_paths | set(resolution)) & rules)
    raw_resolution = {p for m in merges for p in m["resolution_paths"]}
    endpoint_rules = rules if base == head else rules | rule_paths_at(repo, base, required=True)
    fact_rules = sorted((own_paths | up_paths | raw_resolution) & endpoint_rules)
    reasons = [name for name, hit in (("conflict_resolution", resolution or unknown), ("post_base_code", own_code), ("upstream_code", up_code),
                                      ("interaction", shared), ("module_interaction", interaction_modules),
                                      ("rules_or_contract_changed", contract), ("testing_inputs", testing)) if hit]
    review = {"action": "skip" if not reasons else "focused", "reasons": reasons, "diff_range": f"{base}..{head}",
              "paths": sorted(set(own_code) | set(up_code) | set(res_code) | set(shared) | set(module_files) | testing),
              "interaction": {"files": shared, "modules": interaction_modules, "unknown_merges": unknown, "upstream": up_code,
                              "branch_paths": sorted(p for p in branch_code if set(config.modules_for_paths(repo, [p]))
                                                     & set(interaction_modules))},
              "unknown_merges": unknown, "own_commits": own, "incoming_commits": sorted(incoming), "merges": merges}
    if inputs:
        review["testing_changes"] = [dict(left=a, head=b, path=p) for a, b, p in inputs]
    verify = verify_scope(repo, config, (own_paths | set(resolution)) - descriptions, up_paths - descriptions,
                          branch_paths - descriptions, set(contract))
    facts = sorted(p for p in own_paths | up_paths | set(resolution) if classify(p) == "fact")
    contract_paths = {p for p in own_paths | up_paths | raw_resolution
                      if any(module.contract(p) for module in config.modules.values())}
    implementation = sorted(set(own_code) | set(res_code) | set(up_code) | contract_paths)
    conflicting_facts = sorted(set(facts) & ({p for p in resolution if classify(p) == "fact"}
                                              | (set(p for p in branch_paths if classify(p) == "fact") & up_paths)))
    action = ("update_required" if conflicting_facts
              else "audit" if fact_rules or implementation or facts else "skip")
    fact = {"action": action, "implementation": implementation, "facts": facts,
            "conflicting_facts": conflicting_facts, "rules_changed": fact_rules}
    if not fact_rules and action != "skip":
        fact["path_inputs"] = path_inputs(repo, base, head, manifest, config, fact, merges)
    if action == "audit" and fact_rules:
        fact["audit_argv"] = ["fact-audit", "--repo", ".", "--against", base]
    return {"base": base, "head": head, "target_refs": refs, "merges": merges, "own_commits": own,
            "incoming_commits": sorted(incoming), "review": review, "verify": verify, "fact": fact}


def command_incremental_plan(args):
    repo = repo_path(args.repo)
    require_git_root(repo)
    root, data = locate(repo)
    base = args.base
    if base is None:
        from mdf_core.lifecycle.target_integration import state_path
        from mdf_core.lifecycle.delivery_state import read_json
        path = state_path(repo, data["branch"])
        if path.is_file():
            base = read_json(path)["base"]
    emit({"ok": True, "operation": "incremental-integration-plan",
          "result": build_plan(repo, root, data, base, explicit_head=sha(repo, "HEAD"))})

def plan_integration_review(repo, plan, data, snapshot=None):
    """仅按本轮 review 范围分配；不把 clear 或交付起点替换成合流左端点。"""
    if plan["review"]["action"] != "skip":
        from mdf_core.reviewing.context import effective_rules
        from mdf_core.reviewing.planning import freeze
        rules, config = effective_rules(repo, plan["head"], plan["head"])
        ctx = freeze(repo, plan["base"], plan["head"], config, rules, roster=data["roster"],
                     single=True, frozen=plan["review"], review_snapshot=snapshot)
        plan["review_plan"] = ctx["review_plan"]
    return plan
