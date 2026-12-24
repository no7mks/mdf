"""从固定 Git 对象提取审查上下文，不读取开发机配置。"""
import hashlib
import json
from pathlib import Path, PurePosixPath

from mdf_core.reviewing.scope import review_changes
from .evidence import current_session
from .planning import freeze
from mdf_core.execution.modules import source_modules
from mdf_core.foundation.errors import MDFError, emit
from mdf_core.foundation.textutil import stable_semver
from mdf_core.lifecycle.delivery_state import read_json
from mdf_core.lifecycle.objectives import parse_items, unique
from mdf_core.lifecycle.roster import require_roster
from mdf_core.workspace.gitutil import branch_details, repo_path, require_git_root, unreleased_slug
from mdf_core.workspace.merge_policy import ancestor, git, manifest_at, sha


def blob(repo, ref, path, *, required=True):
    parts = PurePosixPath(path).parts
    if not parts or path.startswith("/") or ".." in parts:
        raise MDFError("审查材料路径必须位于仓库内", code="invalid_review_context")
    from mdf_core.workspace.gitutil import policy_file
    session = current_session(repo)
    if session is not None:
        item = session.policy_file(
            ref,
            path,
            replace=True,
            check=True,
            loader=lambda: policy_file(repo, ref, path),
            consumer="context.blob",
        )
    else:
        item = policy_file(repo, ref, path)
    if item is None:
        if required:
            raise MDFError(f"固定提交缺少 {path}", code="missing_review_artifact")
        return None
    plain, text = item
    if not plain:
        raise MDFError(f"审查材料必须为普通文件：{path}", code="invalid_review_context")
    return text


def fingerprint(value):
    return hashlib.sha256(json.dumps(value, ensure_ascii=False, sort_keys=True).encode()).hexdigest()


def rules_fingerprint(rules):
    """协议全文仍交给 reviewer；指纹显式绑定本次 Review 契约修订。"""
    from mdf_core.foundation.constants import PROTOCOL_VERSION
    stamped = dict(rules)
    stamped["mdf"] = [PROTOCOL_VERSION, "review-4"]
    return fingerprint(stamped)


def backmerge_identity(repo, source, head):
    version = source.removeprefix("codex/backmerge/")
    if stable_semver(version) is None:
        raise MDFError("回合 source 需要稳定版本号", code="invalid_review_context")
    tag = f"refs/tags/v{version}"
    if git(repo, "cat-file", "-t", tag).stdout.strip() != "tag":
        raise MDFError("回合审查需要 annotated 发布 tag", code="invalid_review_context")
    merged = sha(repo, tag)
    if not ancestor(repo, merged, head):
        raise MDFError("回合 source 未包含固定发布提交", code="invalid_review_context")
    history = git(repo, "rev-list", "--reverse", "--first-parent", "--parents", head).stdout.splitlines()
    for line in history:
        fields = line.split()
        if len(fields) == 3 and fields[2] == merged:
            return {"version": version, "merge_commit": merged, "base_commit": fields[1]}
    raise MDFError("无法定位引入发布提交的 no-ff 回合", code="invalid_review_base")


def effective_rules(repo, policy_ref, head):
    """交付审查生效的规则集合及其 module 范围配置；review-prepare 与 context 共用。"""
    manifest = manifest_at(repo, policy_ref)
    from .fact_rules import declared_rule_paths, load_rule_at_tree
    rule = dict(declared_rule_paths(manifest)).get("code-review")
    project = {"path": rule, "content": load_rule_at_tree(repo, policy_ref, "code-review", rule)["content"]} if rule else None
    agents = blob(repo, policy_ref, "AGENTS.md", required=False)
    protocol = (Path(__file__).resolve().parents[3] / "references/reviewer-protocol.md").read_text(encoding="utf-8")
    scope_config, scope_raw = source_modules(repo, head)
    return {"mdf": protocol, "project": project, "agents": agents, "modules": scope_raw}, scope_config


def replay(repo, previous):
    """按时间顺序从 Git 重建每一轮，历史数组只存报告，不接受外部计划。"""
    from .report import validate, require
    prior = plan = None
    try:
        history = previous['history']
        for i, raw in enumerate([*history, previous]):
            report = dict(raw, history=history[:i])
            base = prior['review_head'] if prior else report['review_base']
            ctx = context(repo, report['source'], report['review_head'], report['policy_ref'], base, prior, _prior=plan)
            validate(ctx, report)
            require(report['decision'] in {'pass', 'changes_requested'}, '上轮未完整验收')
            prior, plan = report, ctx['review_plan']
    except (MDFError, KeyError, TypeError, ValueError) as exc:
        raise MDFError(f"上轮报告不完整或与固定上下文不符：{exc}", code="invalid_previous_review") from exc
    return plan


def context(repo, source=None, head=None, policy_ref=None, review_base=None, previous=None,
            *, against=None, _prior=None):
    if against is not None:
        if not against or any(value is not None for value in (source, head, policy_ref, review_base, previous)):
            raise MDFError('against 不能混用交付或增量参数', code='invalid_arguments')
        from mdf_core.reviewing.standalone import against_context
        return against_context(repo, against)
    elif not source or not head or not policy_ref:
        raise MDFError('需要 source/head/policy-ref 或 against', code='invalid_arguments')
    head, policy_ref = sha(repo, head), sha(repo, policy_ref)
    bases = git(repo, "merge-base", "--all", head, policy_ref, check=False).stdout.split()
    if len(bases) != 1:
        raise MDFError("source 与 target 需要唯一 merge-base", code="invalid_review_base")
    merge_base = bases[0]
    publication = backmerge_identity(repo, source, head) if source.startswith("codex/backmerge/") else None
    details = branch_details(source, repo=repo, ref=head, policy_ref=policy_ref)
    integration_head = None
    if publication:
        details = {"supported": True, "kind": "backmerge", "version": publication["version"]}
    elif not details["supported"]:
        raise MDFError("需要 MDF 交付 source", code="unsupported_branch")
    folder = publication["version"] if publication else unreleased_slug(details)
    artifact_ref = publication["merge_commit"] if publication else head
    root = f"changes/unreleased/{folder}"
    if details["kind"] == "hotfix" and details["version"] is None:
        from mdf_core.lifecycle.hotfix_version import delivery_record
        record = delivery_record(repo, source, ref=artifact_ref)
        if record is None:
            raise MDFError("hotfix 交付身份缺失", code="invalid_review_context")
        root = record[0].rsplit("/", 1)[0]
    if (details["kind"] in {"release", "hotfix", "backmerge"}
            and blob(repo, artifact_ref, f"changes/{folder}/delivery.json", required=False)):
        root = f"changes/{folder}"
    try:
        delivery = json.loads(blob(repo, artifact_ref, root + "/delivery.json"))
        roster = require_roster(delivery["roster"])
    except (ValueError, KeyError, TypeError) as exc:
        raise MDFError("交付身份或 roster 缺失", code="invalid_review_context") from exc
    if publication:
        published = branch_details(delivery.get("branch", ""))
        if (published["kind"] not in {"release", "hotfix"}
                or (published["version"] or delivery.get("version")) != publication["version"]):
            raise MDFError("发布 tag 的交付身份与回合版本不符", code="invalid_review_context")
        publication["source"] = delivery["branch"]
    elif delivery.get("branch") != source:
        raise MDFError("source 与 delivery.json 不符", code="invalid_review_context")
    from mdf_core.workspace.workflow_policy import is_github_flow
    published_version = details.get("version") or delivery.get("version")
    if is_github_flow(repo) and details["kind"] in {"release", "hotfix"} and published_version:
        tag = f"refs/tags/v{published_version}"
        if git(repo, "rev-parse", "--verify", tag, check=False).returncode == 0:
            integration_head = sha(repo, tag)
            if not ancestor(repo, integration_head, head):
                raise MDFError("工作分支未包含已发布 commit", code="invalid_review_context")
    manifest = manifest_at(repo, policy_ref)
    base = integration_head or (publication["base_commit"] if publication else delivery["start_commit"])
    if details["kind"] == "release" and integration_head is None:
        previous_version = manifest.get("versioning", {}).get("latest_release")
        if not previous_version:
            if previous is not None:
                base = previous.get("delivery_base")
                if not base:
                    raise MDFError("上轮报告缺少固定 delivery_base", code="invalid_previous_review")
            elif review_base:
                base = review_base
            else:
                raise MDFError("首次 release 需要显式确认的 --review-base", code="missing_review_base")
        else:
            base = sha(repo, f"refs/tags/v{previous_version}")
            if not ancestor(repo, base, policy_ref):
                raise MDFError("上一版本不在目标历史中", code="invalid_review_base")
    base = sha(repo, base)
    left = sha(repo, review_base) if review_base else base
    if not ancestor(repo, left, head) or not ancestor(repo, base, left):
        raise MDFError("审查基线必须是 head 祖先", code="invalid_review_base")
    if review_base and left != base and previous is None:
        raise MDFError("增量复核需要 --previous-report", code="missing_previous_review")
    rules, scope_config = effective_rules(repo, policy_ref, head)
    prior_plan = None
    rules_changed = False
    target_paths, target_diff = review_changes(repo, merge_base, policy_ref, scope_config)
    artifacts, incomplete = {}, []
    for name in ("objectives.md", "code-review.md", "verification-report.json", "fact-audit.md", "CHANGE.md"):
        raw = blob(repo, artifact_ref, root + "/" + name, required=False)
        if raw is None:
            incomplete.append(root + "/" + name)
        else:
            artifacts[root + "/" + name] = raw
    objectives = artifacts.get(root + "/objectives.md", "")
    from mdf_core.execution.coverage import valid_coverage
    artifact_config = source_modules(repo, artifact_ref)[0] if publication else scope_config
    try:
        review = unique(parse_items(objectives), "code-review")
        if not review["checked"]:
            incomplete.append(f"本地 code-review 尚未完成（objectives.md 第 {review['line']} 行未勾选）")
    except MDFError as exc:
        incomplete.append(f"本地 code-review 尚未完成（{exc}）")
    try:
        verification = json.loads(artifacts.get(root + "/verification-report.json", "{}"))
        if not isinstance(verification, dict) or verification.get("all_passed") is not True:
            incomplete.append("verification-report.json 未声称通过")
        elif (source.startswith("fast/") and (verification.get("branch") != source or verification.get("scope") != "smart"
                or not verification.get("results") or not all(isinstance(r, dict) and r.get("passed") is True for r in verification["results"]))):
            incomplete.append(root + "/verification-report.json")
        elif not valid_coverage(artifact_config.verification(), delivery["branch"], verification, kind=details["kind"] if not publication else None):
            incomplete.append(root + "/verification-report.json")
    except ValueError:
        incomplete.append("verification-report.json 无效")
    if previous is not None:
        if previous.get("policy_ref") != policy_ref:
            raise MDFError("目标已变化；需要完整首轮审查", code="invalid_previous_review")
        if (previous.get("review_head") != left or previous.get("source") != source
                or previous.get("delivery_base") != base):
            raise MDFError("上轮报告与增量左端点不符", code="invalid_previous_review")
        prior_plan = _prior or replay(repo, previous)
        if previous['rules_sha256'] != rules_fingerprint(rules):
            rules_changed = True
            left = base
    review = freeze(repo, left, head, scope_config, rules, roster=roster, single=bool(previous and not rules_changed and previous["decision"] == "changes_requested"),
                    previous=previous, prior_plan=prior_plan, rules_changed=rules_changed)
    from mdf_core.workspace.workflow_policy import target_for
    from mdf_core.workspace.workflow_policy import integration_branch
    delivery_target = integration_branch(repo) if publication else target_for(repo, source, data=delivery)
    result = {"schema_version": 3, "source": source, "kind": details["kind"],
              "delivery_base": base, "review_base": left, "review_head": head, "policy_ref": policy_ref,
              "scope": "delivery", "merge_base": merge_base,
              "target_paths": target_paths,
              "target_diff": target_diff,
              "round": "incremental" if previous and not rules_changed else "initial", "roster": roster,
              "rules": rules, "rules_sha256": rules_fingerprint(rules), "artifacts": artifacts,
              **review,
              "incomplete": incomplete, "previous_report": previous,
              "target": delivery_target}
    if publication:
        result["publication"] = publication
    result["context_sha256"] = fingerprint(result)
    return result


def command_context(args):
    repo = repo_path(args.repo)
    require_git_root(repo)
    previous = read_json(Path(args.previous_report)) if args.previous_report else None
    result = context(repo, args.source, args.head, args.policy_ref, args.review_base, previous, against=args.against)
    if args.output_file:
        from .local_context import destination, write
        output = destination(repo, args.output_file, readonly=bool(args.against))
        output.parent.mkdir(parents=True, exist_ok=True)
        write(output, result)
        plan = result['review_plan']
        result = dict(output_file=str(output), context_sha256=result['context_sha256'], plan_sha256=plan['plan_sha256'],
                      mode=plan['mode'], size=plan['size'])
    emit({"ok": True, "result": result})
