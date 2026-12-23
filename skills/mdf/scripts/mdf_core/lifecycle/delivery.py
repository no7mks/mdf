"""确定性交付 gate；语义结论由调用 intent 审查并记录。"""
from pathlib import Path

from mdf_core.lifecycle.delivery_state import (
    STAGES,
    fingerprints,
    gate,
    git,
    locate,
    read_json,
    require_design,
    require_finish,
    roster_delivery,
    safe,
    write_json,
)
from mdf_core.foundation.errors import MDFError, emit
from mdf_core.workspace.gitutil import branch_details, current_branch, repo_path, require_git_root
from mdf_core.foundation.paths import load_manifest
from mdf_core.lifecycle.roster import (
    apply_roster_patch,
    models_from_args,
    owner_branch,
    parse_role_branch,
    read_roster_config,
    role_branch,
    write_roster_config,
)
from mdf_core.execution.verification import parse_suite_names
from mdf_core.inspection.validate_links import require_existing_local_links


def policy_input(raw):
    policy = read_json(Path(raw)) if raw else None
    if not policy or set(policy) != {"protected_paths", "suites"}:
        raise MDFError(
            "design 需要 protected_paths 与本交付 named suite 列表 suites",
            code="invalid_policy",
        )
    paths = policy["protected_paths"]
    if (not isinstance(paths, list) or not paths
            or any(not isinstance(p, str) or not p.strip() or p.startswith("/")
                   or ".." in p.split("/") for p in paths)):
        raise MDFError("protected_paths 必须列出测试、fixture 和验证配置路径", code="invalid_policy")
    policy["suites"] = parse_suite_names(policy["suites"])
    return policy


def require_stage_branch(repo, stage, data):
    branch = current_branch(repo)
    owner = data["branch"]
    roster = data["roster"]
    parsed = parse_role_branch(branch)
    if stage == "write-tests":
        if roster["qa"] == 0:
            allowed = branch == owner
        else:
            allowed = parsed is not None and parsed[1] == "qa"
    elif stage == "implement":
        if roster["dev"] == 0:
            allowed = branch == owner
        else:
            allowed = parsed is not None and parsed[1] == "dev"
    else:
        allowed = branch == owner
    if not allowed:
        raise MDFError("该阶段不允许在当前角色分支执行", code="stage_branch")


def record_stage(repo, root, data, args):
    stage = args.stage
    if stage not in STAGES:
        raise MDFError("record 需要有效阶段", code="invalid_stage")
    require_stage_branch(repo, stage, data)
    if not args.summary or not args.summary.strip():
        raise MDFError("gate 需要非空语义审查摘要", code="missing_review")
    needs_design = data.get("needs_design", True)
    if stage in {"write-tests", "implement"} and not needs_design:
        raise MDFError("needs_design 为 false 时不记录 write-tests/implement",
                       code="invalid_stage")
    if stage == "design":
        if not needs_design:
            raise MDFError("needs_design 为 false 时不记录 design", code="invalid_stage")
        policy = policy_input(args.policy_file)
        require_existing_local_links(
            repo, [root / "objectives.md", root / "design.md"]
        )
        write_json(safe(repo, root / "design-policy.json"), policy)
        current = fingerprints(repo, root, data, policy)
    else:
        current = require_design(repo, root, data)
        policy = (gate(repo, root, "design")["policy"] if needs_design else {})
    if stage == "implement":
        baseline = gate(repo, root, "design")
        if (root / "gates/write-tests.json").exists():
            baseline = gate(repo, root, "write-tests")
        if baseline["fingerprints"]["tests"] != current["tests"]:
            raise MDFError("implement 不得修改测试或验证规则", code="test_approval_required")
    if stage == "converge":
        if needs_design:
            for prerequisite in ("write-tests", "implement"):
                record = gate(repo, root, prerequisite)
                if record.get("fingerprints", {}).get("design") != current["design"]:
                    raise MDFError("两路产出必须来自同一设计", code="stale_gate")
            original = gate(repo, root, "write-tests")["fingerprints"]["tests"]
            roster = data["roster"]
            if roster["qa"] >= 2 and roster["qa_strategy"] == "partition":
                original = gate(repo, root, "roster-join").get("tests")
                if not original:
                    raise MDFError("缺少多路测试合并基线", code="stale_roster_join")
            if original != current["tests"] and not args.test_approval:
                raise MDFError("测试或验证规则变化，需要用户批准记录",
                               code="test_approval_required")
    record = {"stage": stage, "summary": args.summary, "fingerprints": current,
              "head": git(repo, "rev-parse", "HEAD").stdout.strip()}
    if stage == "design":
        record["policy"] = policy
    if args.test_approval:
        record["test_approval"] = args.test_approval
    write_json(safe(repo, root / "gates" / f"{stage}.json"), record)
    return record


def check(repo, root, data, stage):
    if stage not in (*STAGES, "finish"):
        raise MDFError("check 需要有效阶段", code="invalid_stage")
    if stage == "finish":
        return require_finish(repo, root, data)
    current = require_design(repo, root, data)
    needs_design = data.get("needs_design", True)
    if stage in {"write-tests", "implement"}:
        if not needs_design:
            raise MDFError("needs_design 为 false 时无 write-tests/implement",
                           code="invalid_stage")
        require_stage_branch(repo, stage, data)
        return current
    if stage == "converge":
        if needs_design:
            for prerequisite in ("write-tests", "implement"):
                record = gate(repo, root, prerequisite)
                if record.get("fingerprints", {}).get("design") != current["design"]:
                    raise MDFError("并行阶段设计不一致", code="stale_gate")
        return current
    return current


def roster_patch(args):
    patch = {}
    for key in ("qa_strategy", "dev_strategy", "review_strategy"):
        value = getattr(args, key, None)
        if value is not None:
            patch[key] = value
    models = models_from_args(args)
    if models is not None:
        patch["models"] = models
    return patch


def update_roster(repo, args):
    branch = current_branch(repo)
    owner = owner_branch(repo, branch)
    if owner != branch:
        raise MDFError("仅 owner 可更新 roster", code="stage_branch")
    root, data = roster_delivery(repo, owner)
    current = data["roster"] if data else read_roster_config(repo, owner)
    updated = apply_roster_patch(current, roster_patch(args))
    if data:
        if data["needs_design"] and any(updated[key] != current[key] for key in ("qa_strategy", "dev_strategy")):
            from .objectives import design_item, parse_items, read_text
            text = read_text(safe(repo, root / "objectives.md"))
            if design_item(parse_items(text))["checked"]:
                raise MDFError("design 后不能改 qa/dev strategy", code="roster_locked")
        data["roster"] = updated
        write_json(safe(repo, root / "delivery.json"), data)
    write_roster_config(repo, owner, updated)
    return updated


def command_delivery(args):
    repo = repo_path(args.repo)
    require_git_root(repo)
    from mdf_core.foundation.paths import load_manifest, ensure_safe_managed_paths
    ensure_safe_managed_paths(repo)
    if load_manifest(repo).get("state") != "ready":
        raise MDFError("当前操作需要 ready 仓库", code="manifest_not_ready")
    if args.action == "roster":
        result = update_roster(repo, args)
        emit({"ok": True, "operation": "delivery-roster", "result": result})
        return
    if args.action == "route" and args.source:
        from mdf_core.lifecycle.publish import support_merge_record
        from mdf_core.lifecycle.stage_route import support_completion
        receipt = support_merge_record(repo, args.source, args.version)
        if not receipt:
            raise MDFError("--source 须指定已合入的 support hotfix", code="merge_required")
        result = support_completion(repo, args.source, receipt[0],
                                    {"pending": [], "yolo": args.yolo, "auto_completable": False}, args.yolo)
        emit({"ok": True, "operation": "delivery-route", "result": result})
        return
    root, data = locate(repo)
    if args.action == "seal-materials":
        from .pull_finish import finish_lock
        from mdf_core.reviewing.material_pending import seal, prepare_bug, finish_bug
        with finish_lock(repo):
            root, data = locate(repo)
            if args.prepare_closed:
                from .closeout_objects import active_objects
                item = active_objects(repo).get(args.prepare_closed)
                version = branch_details(data['branch'])['version'] or data.get('version') or args.version
                if not item or item[0] != 'bug' or item[2].get('status') != 'closed' or not version or item[2].get('fixed_in') != version or not args.delivery_record:
                    raise MDFError("已关闭 Bug 的版本或记录不符", code="invalid_arguments")
                path = item[1]
                pending = prepare_bug(repo, root, data, args, args.prepare_closed, path, version, path.read_text())
                result = dict(prepared=pending.stem)
                finish_bug(repo, pending, path, dict(ok=True, result=result))
            else:
                result = dict(sealed=seal(repo, data))
    elif args.action == "resolve-version":
        from mdf_core.lifecycle.hotfix_version import freeze_version
        from mdf_core.workspace.gitutil import ensure_clean
        ensure_clean(repo)
        if current_branch(repo) != data["branch"]:
            raise MDFError("仅 owner 可固定 hotfix 版本", code="stage_branch")
        from .pull_finish import finish_lock
        with finish_lock(repo):
            ensure_clean(repo)
            root, data = locate(repo)
            if current_branch(repo) != data['branch']:
                raise MDFError("仅 owner 可固定 hotfix 版本", code="stage_branch")
            result = freeze_version(repo, root, data, args.version)
    elif args.action == "record":
        result = record_stage(repo, root, data, args)
    elif args.action == "check":
        result = check(repo, root, data, args.stage)
    elif args.action == "route":
        from mdf_core.lifecycle.stage_route import route
        result = route(repo, root, data, args.yolo)
    elif args.action == "complete-stage":
        from mdf_core.lifecycle.stage_route import complete_stage
        result = complete_stage(repo, root, data, args.stage)
    elif args.action == "roster-join":
        from mdf_core.lifecycle.delivery_git import roster_join
        from mdf_core.hub.join import join_guard
        with join_guard(repo, root, data, args.hub_task, args.hub_attempt, args.hub_worker_id,
                        (args.qa_branch, args.dev_branch)) as (expected, winners):
            result = roster_join(
                repo, root, data, args.test_approval,
                *winners, expected=expected,
            )
    else:
        from mdf_core.workspace.gitutil import worktree_map
        trees = worktree_map(repo)
        owner = data["branch"]
        roster = data["roster"]

        def slot(name):
            return {
                "branch": name,
                "path": str(trees[name]) if name in trees else None,
            }

        result = {
            "delivery": data,
            "path": str(root.relative_to(repo)),
            "gates": [stage for stage in STAGES
                      if (root / "gates" / f"{stage}.json").exists()],
            "roster": roster,
            "worktrees": {
                "owner": slot(owner),
                "qa": [
                    {"index": index, **slot(role_branch("qa", owner, index))}
                    for index in range(1, roster["qa"] + 1)
                ],
                "dev": [
                    {"index": index, **slot(role_branch("dev", owner, index))}
                    for index in range(1, roster["dev"] + 1)
                ],
            },
        }
    emit({"ok": True, "operation": f"delivery-{args.action}", "result": result})
