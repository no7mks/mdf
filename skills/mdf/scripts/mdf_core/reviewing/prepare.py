"""交付 code-review 的范围、体积与 clear commit。"""
from pathlib import Path

from mdf_core.execution.modules import load_modules
from mdf_core.foundation.errors import MDFError, emit
from mdf_core.foundation.paths import load_manifest
from mdf_core.foundation.yamlutil import parse_yaml
from mdf_core.lifecycle.delivery_state import locate, read_json
from mdf_core.lifecycle.roster import owner_branch
from mdf_core.reviewing.context import effective_rules, rules_fingerprint
from mdf_core.reviewing.evidence import current_session
from mdf_core.reviewing.history import instance_pointer
from mdf_core.reviewing.scope import changed_paths, review_paths
from mdf_core.reviewing.planning import freeze
from mdf_core.workspace import clear_commits
from mdf_core.workspace.gitutil import branch_details, branch_name, git_is_clean, repo_path, require_git_root
from mdf_core.workspace.merge_policy import git, manifest_at, sha
from mdf_core.workspace.project_rules import load_project_rule
from mdf_core.workspace.workflow_policy import trunk_branch


def delivery_of(repo):
    session = current_session(repo)
    if session is not None:
        return session.live_delivery(lambda: _delivery_of(repo, session), consumer="prepare.delivery_of")
    return _delivery_of(repo, None)


def _delivery_of(repo, session):
    branch = branch_name(repo)
    if not branch_details(branch, repo=repo)["supported"]:
        return None
    branch = owner_branch(repo, branch)
    details = branch_details(branch, repo=repo)
    if details["kind"] not in {"feature", "bugfix", "hotfix", "release", "adhoc"}:
        return None
    if details["kind"] == "adhoc":
        ledger = repo / "changes/unreleased" / details["slug"] / "delivery.json"
        if not ledger.exists():
            return None
    if session is not None:
        return session.live_locate(lambda: locate(repo), consumer="prepare.delivery_of")[1]
    return locate(repo)[1]


def left_endpoint(repo, against, data, initial_base=None):
    if against:
        return sha(repo, against)
    if data is None:
        raise MDFError("非交付分支需要 --against 指定审查左端点", code="missing_review_base")
    if branch_details(data["branch"])["kind"] == "release":
        version = manifest_at(repo, trunk_branch(repo)).get("versioning", {}).get("latest_release")
        if not version:
            if initial_base:
                return sha(repo, initial_base)
            raise MDFError("首次 release 需要 --initial-base 指定审查左端点", code="missing_review_base")
        return sha(repo, f"refs/tags/v{version}")
    return sha(repo, data["start_commit"])


def rule_changes(repo, base, head, dirty):
    paths = {".mdf/modules.yaml", "AGENTS.md"}
    session = current_session(repo)
    if session is not None and not dirty:
        base_oid = sha(repo, base)
        raw_old = session.manifest_show_optional(
            base_oid,
            lambda: (lambda p: None if p.returncode else p.stdout)(git(repo, "show", f"{base_oid}:.mdf/manifest.yaml", check=False)),
            consumer="prepare.rule_changes",
        )
        old = parse_yaml(raw_old) if raw_old is not None else {}
    else:
        old_manifest = git(repo, "show", f"{base}:.mdf/manifest.yaml", check=False)
        old = parse_yaml(old_manifest.stdout) if not old_manifest.returncode else {}
    new = load_manifest(repo) if dirty else manifest_at(repo, head)
    from .fact_rules import declared_rule_paths
    old_rule = dict(declared_rule_paths(old)).get("code-review")
    new_rule = dict(declared_rule_paths(new)).get("code-review")
    paths.update(p for p in (old_rule, new_rule) if p)
    schema_changed = old.get("schema_version") != new.get("schema_version")
    return schema_changed or old_rule != new_rule or bool(
        changed_paths(repo, base, head, dirty=dirty) & paths
    )


def options(args):
    frozen = read_json(Path(args.paths_file)) if args.paths_file else None
    if frozen is not None:
        if not isinstance(frozen.get("paths"), list) or not isinstance(frozen.get("interaction"), dict):
            raise MDFError("paths-file 需要 review.paths 与 interaction", code="invalid_arguments")
        if any(not isinstance(p, str) or not p or Path(p).is_absolute() or ".." in Path(p).parts for p in frozen["paths"]):
            raise MDFError("非法审查路径", code="invalid_arguments")
    result = dict(against=args.against, force=args.force, initial_base=args.initial_base,
                  single=args.single_incremental or frozen is not None, waive=args.no_capacity_guard, frozen=frozen)
    if getattr(args, 'verify_recheck', False):
        result['verify_recheck'] = True
    return result


def local(repo, against=None, force=False, initial_base=None, *, single=False, waive=False, frozen=None, observed=None,
          ref=None, previous=None, prior_plan=None, prior_clear=None, saved=None, history_verified=False,
          verify_recheck=False, purpose=None, identity=None, left=None, head=None, parent_sha256=None, recovery=None, anchor=None,
          bound_plan=None, repair=False, planned=None):
    if ref is None:
        from .record_publish import read_consistent
        return read_consistent(
            repo,
            lambda: _local(
                repo, against, force, initial_base, single=single, waive=waive, frozen=frozen, observed=observed,
                ref=ref, previous=previous, prior_plan=prior_plan, prior_clear=prior_clear, saved=saved,
                history_verified=history_verified, verify_recheck=verify_recheck, purpose=purpose, identity=identity,
                left=left, head=head, parent_sha256=parent_sha256, recovery=recovery, anchor=anchor,
                bound_plan=bound_plan, repair=repair, planned=planned,
            ),
        )
    return _local(
        repo, against, force, initial_base, single=single, waive=waive, frozen=frozen, observed=observed,
        ref=ref, previous=previous, prior_plan=prior_plan, prior_clear=prior_clear, saved=saved,
        history_verified=history_verified, verify_recheck=verify_recheck, purpose=purpose, identity=identity,
        left=left, head=head, parent_sha256=parent_sha256, recovery=recovery, anchor=anchor,
        bound_plan=bound_plan, repair=repair, planned=planned,
    )


def _local(repo, against=None, force=False, initial_base=None, *, single=False, waive=False, frozen=None, observed=None,
           ref=None, previous=None, prior_plan=None, prior_clear=None, saved=None, history_verified=False,
           verify_recheck=False, purpose=None, identity=None, left=None, head=None, parent_sha256=None, recovery=None, anchor=None,
           bound_plan=None, repair=False, planned=None):
    data = delivery_of(repo)
    head = sha(repo, ref or "HEAD")
    from .attempt import authorize, delivery_at
    if ref and data:
        data = delivery_at(repo, head, data)[1]
    session = current_session(repo)
    clean = session.live_clean(lambda: git_is_clean(repo), consumer="prepare.local") if (session is not None and not ref) else (True if ref else git_is_clean(repo))
    dirty = not ref and not clean
    rules, config = effective_rules(repo, head, head)
    clear = prior_clear if ref else (
        session.live_clear("code_review", lambda: clear_commits.load(repo, "code_review"), consumer="prepare.local")
        if session is not None else clear_commits.load(repo, "code_review")
    )
    pointer = instance_pointer(repo, data) if data and not ref and (not against or single) else None
    if pointer and not against and frozen is None:
        clear = pointer["head"]
    changed_rules = bool(not frozen and not against and clear and rule_changes(repo, clear, head, dirty))
    if frozen and frozen.get("diff_range"):
        base, _, tip = frozen["diff_range"].partition("..")
        if tip != head or (against and sha(repo, against) != base):
            raise MDFError("合流范围与端点不符", code="invalid_review_base")
        against = base
    if saved and not against and data and branch_details(data["branch"])["kind"] == "release":
        # 历史 release 首轮只使用当时已验收的端点，不跟随 trunk 或版本 tag 漂移。
        left = sha(repo, saved["left"])
    else:
        left = (clear if clear and data and not (against or force or changed_rules)
                else left_endpoint(repo, against, data, initial_base))
    if not clear and not against and not frozen:
        changed_rules = rule_changes(repo, left, head, dirty)
    if dirty:
        config = load_modules(repo)
        rules.update(project=load_project_rule(repo, load_manifest(repo), "code-review"),
                     modules=(repo / ".mdf/modules.yaml").read_text(encoding="utf-8"),
                     agents=(repo / "AGENTS.md").read_text(encoding="utf-8") if (repo / "AGENTS.md").is_file() else None)
    roster = data["roster"] if data and (not against or single) else None
    snap = authorize(repo, data, frozen, left, head, saved, observed=observed, anchor=anchor) if frozen is not None else None
    selected = None
    supplemental = set(recovery['paths']) if recovery else set()
    special = verify_recheck or purpose == 'verify_recheck'
    if special:
        from .rechecks import recheck_paths, stamp_plan
        selected, rows = recheck_paths(repo, left, head, data, supplemental)
        force = True
    elif recovery:
        changed = changed_paths(repo, left, head)
        selected = supplemental.intersection(changed) | set(review_paths(changed, config))
    evidence, covered = {}, set()
    if data and not (dirty or against or single or frozen):
        from .rechecks import last_parent, parent_checked
        from .rule_review import direct_rules, policy_diffs, rule_diffs
        from .design_reviews import KEY, review_segments
        if not anchor and pointer:
            anchor = last_parent(repo, data, pointer)
        checked = parent_checked(anchor, anchor) if anchor else left
        diffs = rule_diffs(repo, checked, head)
        if diffs and anchor and not force and not changed_rules:
            fixed = bound_plan.get(KEY, []) if bound_plan is not None else None
            reviews, covered = review_segments(repo, checked, head, data, fixed)
            if reviews:
                evidence[KEY] = reviews
            diffs = [d for d in diffs if (d['head'], d['before'].get('path')) not in covered]
            if diffs:
                raise MDFError('规则指向或评审依据变化，确认后须用 --force 完整审查', code='invalid_review_report')
        if diffs:
            evidence['rule_diffs'] = diffs
        if diffs or anchor and (anchor.get('link') or changed_rules or force):
            policies = policy_diffs(repo, checked, head)
            if policies:
                evidence['policy_diffs'] = policies
        if evidence.keys() & {'rule_diffs', 'policy_diffs'}:
            changed = changed_paths(repo, left, head)
            selected = set(review_paths(changed, config)) | direct_rules(repo, diffs, changed)
            from .rule_review import direct_input
            selected.update(d['path'] for d in evidence.get('policy_diffs', [])
                            if d['path'] in changed and direct_input(d['path'], [config]))
    check_tail = anchor and not (against or single or frozen or dirty) and bool(anchor.get('link') or evidence)
    from .testing_inputs import recorded_testing_selection
    testing_pages = recorded_testing_selection(saved, repair=repair)
    if data and not dirty and frozen is None and (repair or not (against or single)) and testing_pages:
        from .rule_review import ordinary_changes
        from .testing_inputs import input_changes
        changes = input_changes(repo, ordinary_changes(repo, left, head))
        if changes:
            evidence['testing_changes'] = [dict(left=a, head=b, path=p) for a, b, p in changes]
            if selected is None:
                selected = review_paths(changed_paths(repo, left, head), config)
            selected = set(selected) | {path for _, _, path in changes}
    required = force or bool(evidence.keys() & {'rule_diffs', 'policy_diffs'})
    review = freeze(repo, left, head, config, rules, roster=roster, dirty=dirty, required=required, single=single,
                    review_snapshot=snap, history_verified=history_verified,
                    waive=waive, frozen=frozen, rules_changed=changed_rules, previous=previous, prior_plan=prior_plan,
                    selected=selected, repair=repair, planned=planned, testing_pages=testing_pages)
    plan = review['review_plan']
    if recovery:
        evidence['recovery'] = recovery
    if evidence:
        from mdf_core.lifecycle.delivery_state import digest
        plan.pop('plan_sha256')
        plan.update(evidence)
        plan['plan_sha256'] = digest(plan)
    if check_tail:
        from .rechecks import ordinary_tail
        ordinary_tail(repo, checked, head, data, plan, covered)
    if special:
        stamp_plan(review['review_plan'], dict(left=left, head=head, parent_sha256=parent_sha256, rows=rows),
                   dict(identity=identity))
    return dict(**review, review_snapshot=snap, previous_report=previous, review_base=left, review_head=head,
                policy_ref=head, rules=rules, rules_sha256=rules_fingerprint(rules),
                clear_commit=clear, preview=bool(pointer and not previous), force=force, dirty=dirty, rules_changed=changed_rules)


def build(repo, against=None, force=False, initial_base=None, **kwargs):
    ctx = local(repo, against, force, initial_base, **kwargs)
    plan = ctx["review_plan"]
    return dict(left=ctx["review_base"], head=ctx["review_head"], policy_ref=ctx["policy_ref"], plan=plan,
                net_increment=ctx["paths"], skip_review=plan["mode"] == "skip" and not ctx["preview"], size=plan["size"],
                project_rules=ctx["rules"]["project"], **{k: ctx[k] for k in
                ("paths", "clear_commit", "dirty", "rules_changed", "numstat", "rules_sha256", "force")})


def command_review_prepare(args):
    repo = repo_path(args.repo)
    require_git_root(repo)
    emit({"ok": True, "operation": "review-prepare", "result": build(repo, **options(args))})


def _record_rejection_reason(repo, head):
    if not git_is_clean(repo):
        return "dirty_worktree"
    if sha(repo, "HEAD") != head:
        return "head_mismatch"
    return "clear_changed"


def _review_change_reason(repo, base, head, config):
    if base == head:
        return None
    if rule_changes(repo, base, head, False):
        return "rules_changed"
    changed = changed_paths(repo, base, head)
    if review_paths(changed, config) or any(m.contract(p) for p in changed for m in config.modules.values()):
        return "scope_changed"
    return None


def command_review_record(args):
    """由完成语义审查的 owner 调用；只接受完整交付范围或完整 clear 增量。"""
    repo = repo_path(args.repo)
    require_git_root(repo)
    from mdf_core.lifecycle.pull_finish import finish_lock
    with finish_lock(repo):
        try:
            return _review_record(repo, args)
        except clear_commits.ClearLockWaited as waited:
            # 已释放 clear 锁并清除本次未生效的 journal。完整重选一次，连续争用交还原入口。
            return _review_record(repo, args, retry=waited)


def _record_intent(repo, data, left, head, args):
    if args.failed or not data or not args.run_dir or args.head != head:
        return None
    from .attempt import identity
    from .local_context import destination
    try:
        return dict(
            repo=str(repo),
            identity=identity(repo, data),
            left=left,
            head=head,
            initial_base=args.initial_base,
            run_dir=str(destination(repo, args.run_dir)),
        )
    except MDFError:
        return None


def _review_record(repo, args, *, retry=None):
    from contextlib import ExitStack
    from mdf_core.workspace.gitutil import review_object_reads

    # 固定对象从入口读到 A 结束。遇到恢复或幂等重验，先退出本次读取范围。
    with ExitStack() as entry:
        if not args.failed:
            entry.enter_context(review_object_reads(fresh=True))
        return _record_request(repo, args, retry, entry)


def _record_request(repo, args, retry, entry):
    from .record_publish import is_already_recorded, journal_path, publish_record, reconcile_pending, verify_idempotent_record

    data = delivery_of(repo)
    left, head = sha(repo, args.against), sha(repo, args.head)
    jpath = journal_path(repo)
    if jpath.exists() or jpath.is_symlink():
        entry.close()
        entry = None
        if reconcile_pending(repo, holding_finish_lock=True, match_intent=_record_intent(repo, data, left, head, args)):
            emit({"ok": True, "operation": "review-record", "result": {"recorded": True}})
            return
    clear = clear_commits.load(repo, "code_review")
    recorded, reason = False, None
    if not data:
        reason = "not_delivery"
    elif not git_is_clean(repo):
        reason = "dirty_worktree"
    elif args.head != head or head != sha(repo, "HEAD"):
        reason = "head_mismatch"
    elif retry is not None and clear != retry.expected_clear:
        reason = "clear_changed"
    else:
        from mdf_core.execution.modules import source_modules
        config, _ = source_modules(repo, head)
        if args.failed:
            from .history import pointer_file
            # 同一 clone 共享 clear，各实例按自己已记录的端点判断旧指针是否失效。
            current_pointer = instance_pointer(repo, data)
            pointer = pointer_file(repo, data)
            prior = current_pointer["head"] if current_pointer else None
            reason = _review_change_reason(repo, clear, head, config) if clear else "no_clear_commit"
            if prior:
                prior_change = reason if prior == clear else _review_change_reason(repo, prior, head, config)
                if not prior_change:
                    from .rechecks import archive_chain
                    archive_chain(repo, data, current_pointer)
                    pointer.unlink()
            if not reason:
                if clear_commits.invalidate(repo, "code_review", head, expected=clear):
                    reason = "invalidated"
                else:
                    reason = _record_rejection_reason(repo, head)
        else:
            pointer = instance_pointer(repo, data)
            if args.run_dir and is_already_recorded(repo, data, left=left, head=head, run_dir=args.run_dir,
                                                    expected_clear=clear, pointer=pointer):
                if entry is not None:
                    entry.close()
                recorded = verify_idempotent_record(repo, data, left=left, head=head, initial_base=args.initial_base,
                                                    run_dir=args.run_dir, pointer=pointer)
            else:
                base = pointer["head"] if pointer else clear
                if base and left == base and not rule_changes(repo, base, head, False):
                    allowed = True
                else:
                    normal = left_endpoint(repo, None, data, args.initial_base)
                    if left == normal:
                        allowed = True
                    elif base and left == base:
                        allowed, reason = False, "rules_changed"
                    else:
                        allowed, reason = False, "invalid_against"
                outcome = None
                if allowed:
                    if not args.run_dir:
                        reason = "run_dir_required"
                    else:
                        from .local_context import ClearChangedError, verify_record_chain
                        try:
                            outcome = verify_record_chain(
                                repo, left, head, pointer, args.run_dir,
                                expected_clear=clear, check_clear=True, entry_scope=entry,
                            )
                        except ClearChangedError:
                            reason = _record_rejection_reason(repo, head)
                if allowed and not reason:
                    from .replay import verify_chain_originals
                    recorded = publish_record(
                        repo, data, left=left, head=head, initial_base=args.initial_base,
                        run_dir=args.run_dir, expected_clear=clear, expected_pointer=pointer,
                        pending_summary=outcome.pending_summary,
                        pre_summary_check=lambda: verify_chain_originals(repo, outcome, summary_written=False),
                        post_summary_check=lambda: verify_chain_originals(repo, outcome, summary_written=True),
                        pre_commit_check=lambda: verify_chain_originals(repo, outcome, summary_written=False),
                        originals_outcome=outcome,
                    )
                    if not recorded:
                        reason = _record_rejection_reason(repo, head)
    result = {"recorded": recorded}
    if reason is not None:
        result["reason"] = reason
    emit({"ok": True, "operation": "review-record", "result": result})
