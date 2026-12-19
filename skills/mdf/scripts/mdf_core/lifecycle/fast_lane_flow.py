"""免账本快车道的 worktree、验证、升舱与合入。"""
import contextlib
import io
import re
from argparse import Namespace

from mdf_core.execution.modules import match, source_modules
from mdf_core.foundation.errors import MDFError, emit
from mdf_core.inspection.fast_lane import classify, scope_digest, validate_fast_lane
from mdf_core.lifecycle.delivery_state import read_json, safe, write_json
from mdf_core.lifecycle.incremental_plan import config_paths
from mdf_core.reviewing.context import fingerprint
from mdf_core.reviewing.light_context import light_context, review, validate_light
from mdf_core.reviewing.reviewer_cli import Backend, invoke, require_codex
from mdf_core.workspace.gitutil import (
    add_linked_worktree, current_branch, delivery_kind, ensure_clean, repo_path, require_git_root, sibling_worktree, worktree_map,
)
from mdf_core.workspace.merge_policy import ancestor, configured, git, manifest_at, sha
from mdf_core.workspace.squash import analysis_receipt, common_dir, inspect, record_analysis
from mdf_core.workspace.workflow_policy import integration_branch, is_github_flow


def register(parsers):
    actions = parsers.add_parser("fast-lane").add_subparsers(dest="action", required=True)
    for name in ("classify", "start", "check", "promote", "finish"):
        p = actions.add_parser(name)
        p.add_argument("--repo", required=True)
        if name == "classify":
            p.add_argument("--policy-ref", required=True)
            p.add_argument("--head", default="HEAD")
            p.add_argument("--source")
        if name == "start":
            p.add_argument("--slug", required=True)
        if name == "promote":
            p.add_argument("--work", required=True)
        if name == "finish":
            p.add_argument("--message")
            p.add_argument("--backend", action=Backend)
        p.set_defaults(func=command)


def target_ref(repo):
    from mdf_core.workspace.gitutil import primary_worktree
    source = current_branch(repo)
    frozen = git(repo, "config", "--local", "--get", f"branch.{source}.mdf-start-commit", check=False).stdout.strip()
    primary = primary_worktree(repo)
    target = integration_branch(repo, frozen) if frozen else integration_branch(primary, "HEAD")
    local = f"refs/heads/{target}"
    remote = f"refs/remotes/origin/{target}"
    if configured(repo, local)["mode"] == "pr":
        from mdf_core.lifecycle.pull_history import refresh
        refresh(repo, target)
        if integration_branch(repo, remote) != target or configured(repo, remote)["mode"] != "pr":
            raise MDFError("本地与远端交付配置不一致", code="pull_state_changed")
        return target, remote
    if integration_branch(repo, local) != target:
        raise MDFError("实际 target 与目标策略不符", code="pull_state_changed")
    return target, local


def start(repo, slug):
    if not re.fullmatch(r"[a-z0-9]+(?:-[a-z0-9]+)*", slug):
        raise MDFError("需要 kebab-case slug", code="invalid_slug")
    target, ref = target_ref(repo)
    base = sha(repo, ref)
    if not validate_fast_lane(manifest_at(repo, base))["enabled"]:
        raise MDFError("目标已禁用快车道", code="fast_lane_standard")
    branch = f"fast/{slug}"
    work = sibling_worktree(repo, branch)
    add_linked_worktree(repo, branch, work, base)
    git(repo, "config", "--local", f"branch.{branch}.mdf-start-commit", base)
    return {"source": branch, "target": target, "base": base, "worktree": str(work)}


def promote(repo, source, policy, work):
    if not re.fullmatch(r"fast/[a-z0-9]+(?:-[a-z0-9]+)*", source) or not work.strip():
        raise MDFError("升舱需要 fast 分支与工作描述", code="invalid_adhoc")
    if delivery_kind(repo, source) == "adhoc":
        from mdf_core.lifecycle.delivery_state import locate
        return locate(repo, owner=source)[1]
    slug = source.split("/")[1]
    from mdf_core.lifecycle.adhoc import create_ledger
    base = git(repo, "merge-base", policy, "HEAD").stdout.strip()
    target = integration_branch(repo, policy) if is_github_flow(repo, policy) else None
    return create_ledger(repo, source, slug, base, work, target=target)


def code_result(repo, source, policy):
    result = classify(repo, policy, "HEAD", source=source)
    if result["tier"] != "code":
        raise MDFError("须升舱到标准流程：" + result.get("reason", result["tier"]), code="fast_lane_standard")
    return result


def test_key(repo, result):
    config, config_text = source_modules(repo, result["policy_ref"])
    patterns = set()
    for name in result["modules"]:
        module = config.get(name)
        if module.external_state or module.quick.external_state:
            return None
        patterns.update((*module.sourceset, *module.extra_inputs, *module.quick.tests, *module.quick.extra_inputs))
    objects = []
    for record in git(repo, "ls-tree", "-rz", result["head"]).stdout.split("\0"):
        if record:
            _, path = record.split("\t", 1)
            if config_paths([path]) or any(match(path, pat) for pat in patterns):
                objects.append(record)
    return fingerprint([result["fast_scope_digest"], result["modules"], config_text, objects])


def verification(repo, result, slug, *, source=None):
    from mdf_core.execution.module_verify import _verify_smart
    report = safe(repo, f".mdf/reports/fast-lane/{slug}-verify.json")
    if git(repo, "ls-files", "--", str(report.relative_to(repo))).stdout:
        raise MDFError("候选不得跟踪本机验证收据", code="fast_lane_standard")
    key = test_key(repo, result)
    saved = read_json(report) if report.is_file() else {}
    if source or key is None or saved.get("inputs") != key or saved.get("all_passed") is not True:
        with contextlib.redirect_stdout(io.StringIO()):
            args = Namespace(module=result["modules"], paths=[], test=[], report_file=str(report))
            _verify_smart(repo, args, source=source, fast_scope=result["fast_scope_digest"])
        saved = read_json(report)
        saved["inputs"] = key
        write_json(report, saved)
    closeout_check(repo, result)
    ensure_clean(repo)
    if sha(repo, "HEAD") != result["head"]:
        raise MDFError("验证期间 HEAD 已变化", code="pull_state_changed")
    return str(report.relative_to(repo))


def closeout_check(repo, result):
    from mdf_core.inspection.check_engine import check_payload
    checked, code = check_payload(repo, "closeout", "branch", base=result["base"])
    if code:
        raise MDFError("快车道 closeout check 未通过", code="audit_not_passed", details=checked["findings"])


def normalized_target_merge(repo, source, head, policy):
    parents = git(repo, "show", "-s", "--format=%P", head).stdout.split()
    if len(parents) != 2 or not ancestor(repo, parents[1], policy) or ancestor(repo, parents[0], parents[1]):
        return False
    # finish 在尝试合回 target 前已整理第一父节点。手工解决冲突后保留实际 merge。
    receipt = analysis_receipt(repo, source)
    if receipt.get("reason") == "fast-lane" and receipt.get("head") in (parents[0], head):
        return True
    # 新 clone 可从已整理的 source 提交重建此判定。
    bases = git(repo, "merge-base", "--all", *parents).stdout.split()
    if len(bases) != 1:
        return False
    parent_scope = scope_digest(repo, bases[0], parents[0])
    trailers = git(repo, "show", "-s", "--format=%(trailers:key=MDF-Fast-Scope,valueonly)", parents[0]).stdout.splitlines()
    return parent_scope in trailers


def normalize(repo, source, result, message):
    head = result["head"]
    info = inspect(repo, source)
    floor = info["floor"]
    trailer = "MDF-Fast-Scope: " + result["fast_scope_digest"]
    original = git(repo, "show", "-s", "--format=%B", head).stdout.strip()
    shared = git(repo, "rev-parse", "--verify", "--quiet", f"refs/remotes/origin/{source}", check=False)
    boundaries = [result["policy_ref"]]
    if not shared.returncode:
        if not ancestor(repo, shared.stdout.strip(), head):
            raise MDFError("同名远端分支有新增提交，先合回并重验", code="catchup_required")
        boundaries.append(shared.stdout.strip())
    unpublished = set(git(repo, "rev-list", "--no-merges", head, "--not", *boundaries).stdout.split())
    remaining = unpublished.difference(info["commits"])
    if len(remaining) + bool(info["commits"]) > 1:
        raise MDFError("合回 target 前的多笔提交受保护，须升舱以保留历史", code="squash_required")
    if info["noop"] and trailer in original.splitlines() and (not message or original.splitlines()[0] == message):
        record_analysis(repo, source, head, reason="fast-lane")
        return
    if not info["commits"]:
        if normalized_target_merge(repo, source, head, result["policy_ref"]):
            record_analysis(repo, source, head, reason="fast-lane")
            return
        raise MDFError("已共享或受保护的历史不能改写；请新增规范返工提交或升舱", code="squash_required")
    subject = message or original.partition("\n")[0]
    if not re.fullmatch(r"[a-z]+(?:\([^\r\n()]+\))?!?: \S[^\r\n]*", subject):
        raise MDFError("提供单行 Conventional Commit --message", code="invalid_arguments")
    tree = git(repo, "rev-parse", f"{head}^{{tree}}").stdout.strip()
    new = git(repo, "commit-tree", tree, "-p", floor, "-m", subject, "-m", trailer).stdout.strip()
    ensure_clean(repo)
    git(repo, "update-ref", "-m", "mdf: fast-lane 单提交", f"refs/heads/{source}", new, head)
    record_analysis(repo, source, new, reason="fast-lane", old_tip=head)


def light_receipt(repo, ctx, slug, backend):
    path = common_dir(repo) / "mdf/fast-lane" / (slug + "-review.json")
    saved = read_json(path) if path.is_file() else {}
    policy = saved.pop("policy_ref", None)
    if (saved.get("decision") == "pass" and saved.get("fast_scope_digest") == ctx["fast_scope_digest"]
            and saved.get("rules_sha256") == ctx["rules_sha256"]):
        previous = {**ctx, "head": saved["head"]}
        validate_light(previous, saved)
        if policy != ctx["policy_ref"]:
            write_json(path, dict(saved, policy_ref=ctx["policy_ref"]))
        return
    output = safe(repo, f".mdf/reports/fast-lane/{slug}-review")
    report = review(repo, ctx, backend, output, invoke)
    if report["decision"] != "pass":
        raise MDFError(report["summary"], code=report["decision"])
    write_json(path, dict(report, policy_ref=ctx["policy_ref"]))


def finish(repo, source, target, ref, args):
    settings = configured(repo, ref)
    if settings["mode"] == "pr":
        from mdf_core.lifecycle.pull_finish import Forge, origin, lookup_pull, _finish
        from mdf_core.lifecycle.pull_history import inspect_pull
        forge = Forge(repo, origin(repo, settings["provider"]))
        pull, target = lookup_pull(repo, forge, source)
        if pull and (inspect_pull(repo, pull, source, target)["delivery_succeeded"] or pull["state"] == "closed"):
            _finish(repo, source, settings, phase="pr", number=pull["id"])
            return None
    initial = code_result(repo, source, ref)
    normalize(repo, source, initial, args.message)
    policy = sha(repo, ref)
    if not ancestor(repo, policy, "HEAD"):
        git(repo, "merge", "--no-ff", "--no-commit", policy)
        tree = git(repo, "write-tree").stdout.strip()
        trailer = "MDF-Fast-Scope: " + scope_digest(repo, policy, tree)
        git(repo, "commit", "-m", f"chore(integration): 合回 {target}", "-m", trailer)
    result = code_result(repo, source, policy)
    slug = receipt_slug(source)
    verification(repo, result, slug)
    light_receipt(repo, light_context(repo, result), slug, args.backend)
    ensure_clean(repo)
    if sha(repo, "HEAD") != result["head"] or sha(repo, ref) != policy or current_branch(repo) != source:
        raise MDFError("验证期间 source 或 target 已变化", code="pull_state_changed")
    record_analysis(repo, source, result["head"], reason="fast-lane")
    if configured(repo, policy)["mode"] == "pr":
        from mdf_core.lifecycle.pull_finish import _finish
        _finish(repo, source, configured(repo, policy), phase="pr", number=None, fast_candidate=result)
        return None
    from mdf_core.workspace.gitflow import merge_preserving_checkout
    from mdf_core.workspace.gitutil import primary_worktree
    work = worktree_map(repo).get(target, primary_worktree(repo))
    snapshot = {"source": source, "head": result["head"], "target": target, "target_head": policy}
    merge_preserving_checkout(work, source, target, snapshot)
    return {**result, "merge_commit": sha(repo, ref), "source": source, "target": target}


def receipt_slug(source):
    return source.split("/", 1)[1] if re.fullmatch(r"fast/[a-z0-9-]+", source) else fingerprint(source)


def command(args):
    if args.action == "finish":
        if args.backend is None:
            args.backend = "codex"
        require_codex(args.backend)
    from mdf_core.lifecycle.pull_finish import finish_lock
    repo = repo_path(args.repo)
    require_git_root(repo)
    if args.action == "classify":
        source = args.source
        if source is None:
            ref = git(repo, "rev-parse", "--symbolic-full-name", args.head, check=False).stdout.strip()
            if ref.startswith("refs/heads/"):
                source = ref.removeprefix("refs/heads/")
        result = classify(repo, args.policy_ref, args.head, source=source)
    else:
        with finish_lock(repo):
            if args.action == "start":
                result = start(repo, args.slug)
            else:
                source = current_branch(repo)
                ensure_clean(repo)
                target, ref = target_ref(repo)
                if args.action == "promote":
                    result = promote(repo, source, ref, args.work)
                elif args.action == "check":
                    result = code_result(repo, source, ref)
                    result["report"] = verification(repo, result, receipt_slug(source))
                else:
                    result = finish(repo, source, target, ref, args)
    if result is not None:
        emit({"ok": True, "operation": "fast-lane-" + args.action, "result": result})
