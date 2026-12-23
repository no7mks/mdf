"""`$mdf` CLI 的 module 级 verify：smart / branch / named。"""
from __future__ import annotations

from pathlib import Path
from typing import Any

from mdf_core.lifecycle.delivery_state import safe, write_json, read_json, material_root
from mdf_core.foundation.errors import MDFError, emit
from mdf_core.workspace.gitutil import (
    branch_details,
    current_branch,
    git_is_clean,
    repo_path,
    require_git_root,
    unreleased_slug,
)
from mdf_core.execution.modules import SUITE_DOC_DIR, load_modules, match
from mdf_core.execution.modules_check import module_commands
from mdf_core.foundation.paths import load_manifest
from mdf_core.execution.project_verify import associated_suites, run_targets
from mdf_core.execution.verification import (
    ENTRIES,
    NAME_RE,
    RESERVED,
    STEPS,
    SUITES,
    parse_named_commands,
    required_suite,
    required_suites,
    suites_cover,
    recorded_suites,
)
from mdf_core.foundation.yamlutil import read_frontmatter
from mdf_core.workspace import clear_commits
from mdf_core.workspace.merge_policy import sha


def evidence_file(repo: Path, slug: str) -> Path:
    return safe(
        repo,
        material_root(repo, slug) / "verification-report.json",
    )


def _delivery_slug(repo: Path) -> tuple[str, str, str]:
    branch = current_branch(repo)
    details = branch_details(branch, repo=repo)
    kind = details["kind"]
    if kind not in {"feature", "bugfix", "hotfix", "release"}:
        raise MDFError("verify 需要 Gitflow 交付分支", code="stage_branch")
    return branch, kind, unreleased_slug(details)


def plan_branch(repo: Path, kind: str) -> list[dict[str, Any]]:
    from mdf_core.execution.verification import repo_verification

    suite = required_suite(kind)
    return repo_verification(repo).plan(suite) + branch_playbooks(repo, suite)


def branch_playbooks(repo: Path, suite: str) -> list[dict[str, Any]]:
    from mdf_core.execution.playbooks import PLAYBOOK_SUITES, playbook_items

    return playbook_items(repo, suite) if suite in PLAYBOOK_SUITES else []


def plan_smart(repo: Path, modules: list[str]) -> list[dict[str, Any]]:
    config = load_modules(repo)
    if not modules:
        raise MDFError("smart 必须指定至少一个 module", code="verify_modules")
    for name in modules:
        config.get(name)
    targets: list[dict[str, Any]] = []
    for entry in (*STEPS, "quick"):
        targets.extend(module_commands(config, modules, entry))
    return targets


def entry_parallel(repo: Path, entry: str) -> bool:
    """五固定入口是否并行；lint/build 与 override 单命令为 False。"""
    config = load_modules(repo)
    if entry in config.overrides or entry in STEPS:
        return False
    if entry not in SUITES:
        return False
    return any(config.get(name).suite(entry).parallel for name in config.names())


def resolve_named_suite(repo: Path, name: str) -> tuple[list[dict[str, Any]], bool]:
    """解析单个 suite 名为 targets + parallel。"""
    if name in ENTRIES:
        from mdf_core.execution.verification import repo_verification

        targets = repo_verification(repo)._items_for_entry(name)
        if name == "lint":
            targets = [{**item, "lint_modules": None} for item in targets]
        return targets, entry_parallel(repo, name)
    if (
        not isinstance(name, str)
        or not NAME_RE.fullmatch(name)
        or name in RESERVED
    ):
        raise MDFError(
            f"suite 名称无效或保留: {name}",
            code="invalid_delivery_suite",
        )
    owners = load_modules(repo).named_owner()
    if name not in owners:
        raise MDFError(
            f"未知 named suite: {name}",
            code="unknown_named_suite",
        )
    path = repo / SUITE_DOC_DIR / f"{name}.md"
    if not path.is_file():
        raise MDFError(
            f"缺少 named suite 文档 {SUITE_DOC_DIR}/{name}.md",
            code="missing_named_suite_doc",
        )
    meta, _ = read_frontmatter(path)
    commands, parallel = parse_named_commands(meta)
    if not commands:
        from mdf_core.execution.playbooks import playbooks_for

        if not playbooks_for(repo, name):
            raise MDFError(
                f"named suite {name} 既无 command 也无 playbook",
                code="invalid_named_suite",
            )
    targets = [
        {
            "id": name if len(commands) == 1 else f"{name}:{index}",
            "entry": name,
            "command": command,
            "budget": None,
            "junit": True,
        }
        for index, command in enumerate(commands, 1)
    ]
    return targets, parallel


def parse_suites_arg(raw: str | None) -> list[str]:
    if raw is None or not str(raw).strip():
        raise MDFError(
            "named 需要 --suites",
            code="verify_suites",
        )
    names = [part.strip() for part in str(raw).split(",") if part.strip()]
    if not names:
        raise MDFError("named 需要 --suites", code="verify_suites")
    seen: set[str] = set()
    for name in names:
        if name in seen:
            raise MDFError(
                f"suite 名称重复: {name}",
                code="invalid_delivery_suite",
            )
        seen.add(name)
    return names


def valid_branch(repo: Path) -> dict[str, Any] | None:
    """已落盘且声称通过的 branch 报告；不对照 HEAD / commit。"""
    branch, kind, slug = _delivery_slug(repo)
    path = evidence_file(repo, slug)
    if not path.is_file():
        return None
    from mdf_core.execution.coverage import valid_coverage
    result = read_json(path)
    if (
        result.get("branch") != branch
        or result.get("scope") != "branch"
        or not suites_cover(recorded_suites(result), required_suites(kind))
        or not result.get("all_passed")
        or not valid_coverage(load_modules(repo).verification(), branch, result)
    ):
        return None
    return result


def command_verify(args) -> None:
    repo = repo_path(args.repo)
    require_git_root(repo)
    manifest = load_manifest(repo)
    if manifest.get("state") != "ready":
        raise MDFError("verify 需要 ready", code="manifest_not_ready")
    scope = args.scope
    target = args.target
    if target:
        if scope or (args.suites and target != "named"):
            raise MDFError(
                "位置参数不能与 --scope 同用；仅 named 可带 --suites",
                code="invalid_verify_scope",
            )
        if target in {"smart", "branch", "named"}:
            scope = target
        else:
            scope = "named"
            args.suites = target
    if not scope:
        raise MDFError(
            "verify 需要 scope 或 named suite 名",
            code="invalid_verify_scope",
        )
    if args.no_coverage and (scope != "named" or args.record):
        raise MDFError("--no-coverage 仅限独立 smoke/release 调试", code="invalid_verify_scope")
    if getattr(args, "report_file", None) and scope != "smart":
        raise MDFError("--report-file 仅用于 smart", code="invalid_verify_scope")
    if getattr(args, "record", None) and scope == "smart":
        raise MDFError("--record 仅用于 branch 或 named", code="invalid_verify_scope")
    if scope == "named":
        _verify_named(repo, args)
        return
    if getattr(args, "suites", None):
        raise MDFError(
            "--suites 仅用于 --scope named",
            code="invalid_verify_scope",
        )
    if scope == "branch" and (args.module or args.paths or args.test):
        raise MDFError(
            "branch 不接受 --module / --paths / --test",
            code="invalid_verify_scope",
        )
    if scope == "branch":
        branch, kind, slug = _delivery_slug(repo)
        if getattr(args, "record", None):
            _record_branch(repo, branch, kind, slug, args.record)
        else:
            _verify_branch(repo, branch, kind, slug, bool(getattr(args, "force", False)))
    elif scope == "smart":
        _verify_smart(repo, args)
    else:
        raise MDFError(
            "verify --scope 须为 smart、branch 或 named",
            code="invalid_verify_scope",
        )


def _branch_groups(repo, kind):
    """branch：按 lint→build→quick→smoke|release 分组。"""
    from mdf_core.execution.verification import repo_verification

    suite = required_suite(kind) if kind else "quick"
    names = [*STEPS, "quick"] + ([suite] if suite != "quick" else [])
    verification = repo_verification(repo)
    groups: list[tuple[list[dict[str, Any]], bool]] = []
    for entry in names:
        items = verification._items_for_entry(entry)
        if entry == "lint":
            items = [{**item, "lint_modules": None} for item in items]
        groups.append((items, entry_parallel(repo, entry)))
    return groups


def _run_groups(repo, groups) -> list[dict[str, Any]]:
    """按组顺序执行。"""
    grand_total = sum(len(items) for items, _ in groups)
    results: list[dict[str, Any]] = []
    offset = 0
    for items, parallel in groups:
        results.extend(run_targets(repo, items, parallel=parallel, index_base=offset,
                                   grand_total=grand_total))
        offset += len(items)
    return results


def _suite_clear(repo, suite, head, clean, force, items):
    from mdf_core.execution.verification_inputs import document_path, input_patterns, is_input

    key = f"verify_{suite}"
    base = clear_commits.load(repo, key)
    # 只豁免未声明为任何验证输入的文档；未知实现路径仍然失效。
    config = load_modules(repo)
    external = any(module.external_state or module.suite(suite).external_state
                   for module in config.modules.values())
    if base and not external and clean:
        changes = clear_commits.changed_paths(repo, base, head)
        declared = input_patterns(repo, config)
        if all(document_path(path) and not is_input(path, declared) for path in changes):
            if not force:
                return base, _reused(items, base, clear_commits.snapshot(repo, key, base))
            # 强制重跑后只接受本轮实跑结果，包括需要稍后收录的 playbook。
            if clear_commits.invalidate(repo, key, head, expected=base):
                return None, None
    return base, None


def _record_suite(repo, suite, head, base, results):
    if any("incremental" in r for r in results):
        return
    fields = ("id", "command", "coverage_targets", "coverage")
    items = [{k: r[k] for k in fields if k in r} for r in results if r.get("entry") == suite and "playbook" not in r]
    clear_commits.record(repo, f"verify_{suite}", head, expected=base, items=items)


def _reused(items, base, saved):
    from mdf_core.execution.coverage import matches, same_targets

    if not isinstance(saved, list) or len(items) != len(saved):
        return None
    results = []
    for item, old in zip(items, saved):
        if not isinstance(old, dict) or any(old.get(k) != item[k] for k in ("id", "command")):
            return None
        targets = item.get("coverage_targets", {})
        if not same_targets(old.get("coverage_targets", {}), targets):
            return None
        result = {**item, "passed": True, "exit_code": 0, "clear_commit": base}
        if targets:
            if not matches(old.get("coverage"), targets):
                return None
            result["coverage"] = old["coverage"]
        results.append(result)
    return results


def _reuse_playbooks(repo, suite, base):
    return [{**item, "passed": True, "exit_code": 0, "clear_commit": base} for item in branch_playbooks(repo, suite)]


def _verify_branch(repo, branch, kind, slug, force=False) -> None:
    path = evidence_file(repo, slug)
    clean, head = git_is_clean(repo), sha(repo, "HEAD")
    if kind == "bugfix" and not associated_suites(repo, slug):
        raise MDFError(
            "bugfix 必须在 suites.json 关联 named suite",
            code="missing_delivery_suite",
        )
    from mdf_core.execution.playbooks import PLAYBOOK_SUITES, create_pending, playbooks_for

    suite = required_suite(kind)
    playbooks = playbooks_for(repo, suite) if suite in PLAYBOOK_SUITES else []
    from . import verify_history
    groups = _branch_groups(repo, kind)
    run = verify_history.begin(repo, path, head, clean)
    base, cached = _suite_clear(repo, suite, head, clean, force, groups[-1][0])
    if cached:
        results = _run_groups(repo, groups[:-1])
        if git_is_clean(repo) and sha(repo, "HEAD") == head:
            results += cached + _reuse_playbooks(repo, suite, base)
        else:
            cached = None
            results += _run_groups(repo, groups[-1:])
    else:
        results = _run_groups(repo, groups)
    result = _branch_result(repo, branch, kind, results)
    if playbooks and not cached and all(item["passed"] for item in results):
        result["pending"] = create_pending(
            repo, scope="branch", suite=suite, branch=branch, playbooks=playbooks, results=results,
            clear_state={"base": base} if clean and git_is_clean(repo) and sha(repo, "HEAD") == head else None,
        )
        verify_history.preserve(repo, run, result)
        write_json(path, result)
        emit({"ok": True, "operation": "verify-pending", "result": result})
        return
    if clean and not cached and result["all_passed"]:
        _record_suite(repo, suite, head, base, results)
    verify_history.preserve(repo, run, result)
    _finish_branch(path, result)


def _record_branch(repo, branch, kind, slug, raw) -> None:
    from mdf_core.execution.playbooks import load_pending, record_playbooks

    evidence = evidence_file(repo, slug)
    report_dir, state = load_pending(
        repo, raw, scope="branch", evidence=str(evidence.relative_to(repo)),
    )
    if state.get("branch") != branch or state.get("suite") != required_suite(kind):
        raise MDFError(
            "pending 的分支或 suite 与当前交付不一致",
            code="invalid_playbook_report",
        )
    from . import verify_history
    run = verify_history.begin(repo, evidence, state["head"], git_is_clean(repo))
    results = state["results"] + record_playbooks(repo, report_dir, state)
    result = _branch_result(repo, branch, kind, results)
    verify_history.preserve(repo, run, result)
    _finish_branch(evidence, result)


def record_completed_playbook_clear(repo, report, report_paths):
    """报告提交后，工作区重新 clean 时记录同一份已验证内容。"""
    if any("incremental" in item for item in report.get("results", [])):
        return
    raw = next((item["report"]["path"] for item in report.get("results", [])
                if "playbook" in item and "report" in item), None)
    if not raw:
        return
    from mdf_core.execution.playbooks import PENDING_FILE
    from mdf_core.execution.run_logs import REPORTS

    pending = safe(repo, raw) / PENDING_FILE
    if pending.resolve().parent.parent != (repo / REPORTS).resolve() or not pending.is_file():
        return
    state = read_json(pending)
    saved = state.get("clear_state")
    suite = required_suite(report["kind"])
    if saved is None or state.get("scope") != "branch" or state.get("suite") != suite:
        return
    reports_only = clear_commits.changed_paths(repo, state["head"]) <= set(report_paths)
    if reports_only:
        _record_suite(repo, suite, sha(repo, "HEAD"), saved["base"], report["results"])


def _branch_result(repo, branch, kind, results) -> dict[str, Any]:
    expected = {item["id"] for item in plan_branch(repo, kind)}
    passed = {item["id"] for item in results if item["passed"]}
    return {
        "scope": "branch",
        "branch": branch,
        "kind": kind,
        "modules": load_modules(repo).names(),
        "suites": required_suites(kind),
        "results": results,
        "all_passed": passed == expected,
    }


def _finish_branch(path: Path, result: dict[str, Any]) -> None:
    write_json(path, result)
    if not result["all_passed"]:
        raise MDFError(
            "所需 suite 失败",
            code="verify_command_failed",
            details=result,
        )
    emit({"ok": True, "operation": "verify-branch-run", "result": result})


def _verify_smart(repo, args, *, source=None, fast_scope=None) -> None:
    branch = source or current_branch(repo)
    kind = branch_details(branch, repo=repo, ref="HEAD")["kind"]
    from mdf_core.lifecycle.roster import parse_role_branch
    if parse_role_branch(branch) or branch.startswith("codex/backmerge/"):
        kind = "unsupported"
    report_path = None
    if getattr(args, "report_file", None):
        report_path = safe(repo, args.report_file)
        if kind == "permanent" and report_path.name == "verification-report.json":
            # 同时保护分支原名与按普通分支名生成的材料目录。
            root = repo / "changes/unreleased"
            folders = {branch, branch_details(branch)["slug"]}
            if report_path.resolve().parent in {root / folder for folder in folders if folder}:
                raise MDFError("常驻分支不能写本分支的交付报告", code="invalid_arguments")
        if kind == "fast":
            if not report_path.is_relative_to(repo / ".mdf/reports"):
                raise MDFError("快车道验证报告须位于 .mdf/reports/", code="invalid_arguments")
            if fast_scope is None:
                from mdf_core.lifecycle.fast_lane_flow import code_result, target_ref
                _, policy = target_ref(repo)
                fast_scope = code_result(repo, branch, policy)["fast_scope_digest"]
    elif kind == "adhoc":
        from mdf_core.lifecycle.adhoc_context import material
        report_path = material(repo, branch)[0] / "verification-report.json"
    modules = list(args.module or [])
    if args.paths:
        config = load_modules(repo)
        modules = sorted(
            set(modules) | set(config.modules_for_paths(repo, list(args.paths)))
        )
    # 按入口分组：lint/build 串行组；quick 可并行
    config = load_modules(repo)
    if not modules:
        raise MDFError("smart 必须指定至少一个 module", code="verify_modules")
    groups: list[tuple[list[dict[str, Any]], bool]] = []
    for entry in (*STEPS, "quick"):
        items = module_commands(config, modules, entry)
        groups.append((items, entry_parallel(repo, entry)))
    results = _run_groups(repo, groups)
    extra = list(args.test or [])
    for index, command in enumerate(extra, 1):
        from mdf_core.execution.verify_run import run_verify_command

        try:
            detail = run_verify_command(
                repo,
                command,
                label=f"smart-test-{index}",
                index=index,
                total=len(extra),
                junit=False,
            )
            results.append(
                {
                    "id": f"test:{index}",
                    "command": command,
                    "passed": True,
                    **detail,
                }
            )
        except MDFError as exc:
            results.append(
                {
                    "id": f"test:{index}",
                    "command": command,
                    "passed": False,
                    "error": exc.code,
                    "details": exc.details,
                }
            )
    all_passed = all(item["passed"] for item in results)
    result = {
        "scope": "smart",
        "branch": branch,
        "kind": kind,
        "modules": modules,
        "named_suites": {
            name: load_modules(repo).named_owner().get(name)
            for module_name in modules
            for name in load_modules(repo).get(module_name).named
        },
        "results": results,
        "all_passed": all_passed,
        "selection_hint": {
            "named_suites": [
                name
                for module_name in modules
                for name in load_modules(repo).get(module_name).named
            ],
            "paths": list(args.paths or []),
        },
    }
    if fast_scope is not None:
        result["fast_scope_digest"] = fast_scope
    if report_path is not None:
        write_json(safe(repo, report_path), result)
    if not all_passed:
        raise MDFError(
            "smart 验证失败",
            code="verify_command_failed",
            details=result,
        )
    emit({"ok": True, "operation": "verify-smart-run", "result": result})


def _verify_named(repo, args) -> None:
    if getattr(args, "module", None) or getattr(args, "paths", None):
        raise MDFError(
            "named 不接受 --module / --paths",
            code="invalid_verify_scope",
        )
    if getattr(args, "test", None):
        raise MDFError(
            "named 不接受 --test",
            code="invalid_verify_scope",
        )
    from mdf_core.execution.playbooks import (
        PLAYBOOK_SUITES, create_pending, load_pending, playbooks_for, record_playbooks,
    )

    names = parse_suites_arg(getattr(args, "suites", None))
    if args.no_coverage and names not in (["smoke"], ["release"]):
        raise MDFError("--no-coverage 仅限独立 smoke/release 调试", code="invalid_verify_scope")
    results: list[dict[str, Any]] = []
    pending: list[dict[str, Any]] = []
    if getattr(args, "record", None):
        if len(names) != 1:
            raise MDFError("--record 只接受单个 suite", code="invalid_verify_scope")
        report_dir, state = load_pending(repo, args.record, scope="named")
        if state.get("suite") != names[0]:
            raise MDFError(
                f"pending 的 suite 为 {state.get('suite')}，与 --suites 不一致",
                code="invalid_playbook_report",
            )
        results = state["results"] + record_playbooks(repo, report_dir, state)
        if state.get("clear_state") is not None and all(item["passed"] for item in results):
            _record_suite(repo, names[0], state["head"], state["clear_state"]["base"], results)
    else:
        runs = []
        clean, head = git_is_clean(repo), sha(repo, "HEAD")
        for name in names:
            targets, parallel = resolve_named_suite(repo, name)
            playbooks = (
                playbooks_for(repo, name)
                if name not in ENTRIES or name in PLAYBOOK_SUITES else []
            )
            at_clean_head = clean and git_is_clean(repo) and sha(repo, "HEAD") == head
            cacheable = name in {"smoke", "release"} and not args.no_coverage
            if args.no_coverage:
                for target in targets:
                    target.pop("coverage_targets", None)
            base, cached = (_suite_clear(repo, name, head, at_clean_head, args.force, targets)
                            if cacheable else (None, None))
            if cached:
                suite_results = cached + _reuse_playbooks(repo, name, base)
                playbooks = []
            else:
                suite_results = run_targets(repo, targets, parallel=parallel)
            can_record = at_clean_head and git_is_clean(repo) and sha(repo, "HEAD") == head
            clear_state = {"base": base} if can_record and not cached and cacheable else None
            runs.append((name, playbooks, suite_results, clear_state))
        results = [item for _, _, suite_results, _ in runs for item in suite_results]
        if all(item["passed"] for item in results):
            pending = [
                create_pending(
                    repo, scope="named", suite=name, branch=None,
                    playbooks=playbooks, results=suite_results, clear_state=clear_state,
                )
                for name, playbooks, suite_results, clear_state in runs
                if playbooks
            ]
            for name, playbooks, suite_results, clear_state in runs:
                if not playbooks and clear_state is not None:
                    _record_suite(repo, name, head, clear_state["base"], suite_results)
    all_passed = not pending and all(item["passed"] for item in results)
    result = {
        "scope": "named",
        "suites": names,
        "results": results,
        "all_passed": all_passed,
    }
    if pending:
        result["pending"] = pending
        emit({"ok": True, "operation": "verify-pending", "result": result})
        return
    if not all_passed:
        raise MDFError(
            "named suite 失败",
            code="verify_command_failed",
            details=result,
        )
    emit({"ok": True, "operation": "verify-named-run", "result": result})
