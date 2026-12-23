import argparse
import json
import sys
import traceback
from copy import deepcopy
from functools import cache
from pathlib import Path

from mdf_core.commands_misc import (
    command_archive,
    command_branch,
    command_info,
    command_init,
    command_make_id,
    command_make_jot_id,
    command_semver,
    command_validate,
)
from mdf_core.inspection.audit import command_audit, command_fact_record_full
from mdf_core.inspection.check_engine import PROFILES, command_check
from mdf_core.lifecycle.commands_release import command_release_closeout
from mdf_core.foundation.errors import MDFError
from mdf_core.execution.run_logs import RunLog, command_run
from mdf_core.workspace.gitflow import command_finish_gitflow, command_start


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(
        description="Mars Development Flow deterministic core"
    )
    subparsers = parser.add_subparsers(dest="command", required=True)
    from mdf_core.lifecycle.fast_lane_flow import register as register_fast_lane
    register_fast_lane(subparsers)
    from mdf_core.hub.commands import register
    register(subparsers)

    from mdf_core.documents.bug_close import command_bug_close

    bug = subparsers.add_parser("bug")
    bug_actions = bug.add_subparsers(dest="action", required=True)
    bug_close = bug_actions.add_parser("close")
    bug_close.add_argument("bug_id")
    bug_close.add_argument("--repo", required=True)
    bug_close.add_argument("--fixed-in", required=True)
    bug_close.add_argument("--delivery-record")
    bug_close.add_argument("--reproduction", action="append", default=[])
    bug_close.add_argument("--review", action="append", default=[])
    bug_close.set_defaults(func=command_bug_close)

    info = subparsers.add_parser("info")
    info.set_defaults(func=command_info)

    from mdf_core.workspace.project_rules import STAGES as RULE_STAGES, command_project_rules
    rules = subparsers.add_parser("project-rules")
    rules.add_argument("--repo", required=True)
    rules.add_argument("--stage", choices=RULE_STAGES, required=True)
    rules.set_defaults(func=command_project_rules)

    check = subparsers.add_parser("check")
    check.add_argument("--repo", required=True)
    check.add_argument("--profile", choices=PROFILES, default="dev")
    check.add_argument("--scope", choices=("full", "branch", "paths"))
    check.add_argument("--base")
    check.add_argument("--against")
    check.add_argument("--implementation-path", action="append", default=[])
    check.add_argument("--document-path", action="append", default=[])
    check.add_argument("--only")
    check.set_defaults(func=command_check)

    from mdf_core.workspace.git_ops import command_merge_no_ff, command_prepare_git

    prepare_git = subparsers.add_parser("prepare-git")
    prepare_git.add_argument("--repo", required=True)
    prepare_git.add_argument("--trunk")
    prepare_git.set_defaults(func=command_prepare_git)

    merge = subparsers.add_parser("merge-no-ff")
    merge.add_argument("--repo", required=True)
    merge.add_argument("--commit", required=True)
    merge.set_defaults(func=command_merge_no_ff)

    init = subparsers.add_parser("init")
    init.add_argument("--repo", required=True)
    init.add_argument("--latest-release", required=True)
    init.add_argument("--baseline", action="append", default=[], required=True)
    for name in ("lint", "build", "quick", "smoke", "release"):
        init.add_argument(f"--{name}", required=True)
    init.add_argument("--budget", action="append", default=[])
    init.add_argument("--workflow", choices=("gitflow", "github-flow"))
    init.add_argument("--trunk")
    init.add_argument("--closeout-mode", choices=("local", "pr"))
    init.add_argument("--closeout-provider", choices=("github", "gitlab"))
    init.add_argument(
        "--implementation-root", action="append", default=[]
    )
    init.set_defaults(func=command_init)

    validate = subparsers.add_parser("validate")
    validate.add_argument("--repo", required=True)
    validate.add_argument("--level")
    validate.set_defaults(func=command_validate)

    audit = subparsers.add_parser("fact-audit")
    audit.add_argument("--repo", required=True)
    audit.add_argument(
        "--scope", choices=("full", "branch", "paths"), default=None
    )
    audit.add_argument("--base")
    audit.add_argument("--delivery-materials", action="store_true")
    audit.add_argument("--against")
    audit.add_argument("--quick", action="store_true")
    audit.add_argument("--force", action="store_true")
    audit.add_argument("--implementation-path", action="append", default=[])
    audit.add_argument("--document-path", action="append", default=[])
    audit.set_defaults(func=command_audit)

    from mdf_core.reviewing.fact_report import command_fact_report_check
    fact_report = subparsers.add_parser("fact-audit-report-check")
    fact_report.add_argument("--repo", required=True)
    fact_report.add_argument("--context-file", required=True)
    fact_report.add_argument("--report-file", required=True)
    fact_report.add_argument("--delivery-materials", action="store_true")
    fact_report.add_argument("--material-basis", action="append", default=[])
    fact_report.set_defaults(func=command_fact_report_check)

    from mdf_core.inspection.evidence_lock import command_evidence_lock

    lock = subparsers.add_parser("evidence-lock").add_subparsers(dest="action", required=True)
    for action in ("record", "prune", "resolve"):
        command = lock.add_parser(action)
        command.add_argument("--repo", required=True)
        command.set_defaults(func=command_evidence_lock, dry_run=False)
        if action == "record":
            command.add_argument("--anchor", default="content")
            for field in ("head", "document", "evidence"):
                command.add_argument("--" + field, required=True)
        elif action == "prune":
            command.add_argument("--dry-run", action="store_true")

    fact_record = subparsers.add_parser("fact-audit-record-full")
    fact_record.add_argument("--repo", required=True)
    fact_record.add_argument("--head", required=True)
    fact_record.set_defaults(func=command_fact_record_full)

    make_id = subparsers.add_parser("make-id")
    make_id.add_argument(
        "--type", choices=("proposal", "bug"), required=True
    )
    make_id.add_argument("--slug", required=True, action="append")
    make_id.add_argument("--repo")
    make_id.set_defaults(func=command_make_id)

    make_jot_id = subparsers.add_parser("make-jot-id")
    make_jot_id.set_defaults(func=command_make_jot_id)

    branch = subparsers.add_parser("branch")
    branch.add_argument("--repo")
    branch.add_argument("--name")
    branch.set_defaults(func=command_branch)

    from mdf_core.inspection.push_audit import command_audit_push
    audit_push = subparsers.add_parser("audit-push")
    for name in ("repo", "branch", "before", "after"):
        audit_push.add_argument(f"--{name}", required=True)
    audit_push.add_argument("--evidence-file")
    audit_push.add_argument("--collect-evidence", action="store_true")
    audit_push.set_defaults(func=command_audit_push)

    from mdf_core.reviewing.context import command_context
    review_context = subparsers.add_parser("review-context")
    review_context.add_argument("--repo", required=True)
    review_context.add_argument("--source")
    for name in ("head", "policy-ref", "against"):
        review_context.add_argument(f"--{name}")
    review_context.add_argument("--review-base")
    review_context.add_argument("--previous-report")
    review_context.add_argument("--output-file")
    review_context.set_defaults(func=command_context)

    from mdf_core.reviewing.prepare import command_review_prepare, command_review_record
    review_prepare = subparsers.add_parser("review-prepare")
    from mdf_core.reviewing.local_context import command_packet
    packet = subparsers.add_parser("review-packet")
    for review_parser in (review_prepare, packet):
        review_parser.add_argument("--repo", required=True)
        review_parser.add_argument("--against")
        review_parser.add_argument("--initial-base")
        review_parser.add_argument("--force", action="store_true")
        review_parser.add_argument("--single-incremental", action="store_true")
        review_parser.add_argument("--no-capacity-guard", action="store_true")
        review_parser.add_argument("--paths-file")
    packet.add_argument("--verify-recheck", action="store_true")
    packet.add_argument("--context-file")
    packet.add_argument("--output-dir", required=True)
    packet.add_argument("--adjudications-file")
    packet.add_argument("--stage", choices=("shards", "boundary", "verify", "recheck", "recheck-next", "adjudicate"), default="shards")
    packet.set_defaults(func=command_packet)
    review_prepare.set_defaults(func=command_review_prepare)

    from mdf_core.reviewing.recovery import command_recovery
    recovery = subparsers.add_parser("review-recovery")
    recovery.add_argument("--repo", required=True)
    recovery.add_argument("--event-file")
    recovery.set_defaults(func=command_recovery)

    review_record = subparsers.add_parser("review-record")
    for name in ("repo", "against", "head"):
        review_record.add_argument(f"--{name}", required=True)
    review_record.add_argument("--initial-base")
    review_record.add_argument("--failed", action="store_true", help="阻断项使同内容的旧 clear 失效")
    review_record.add_argument("--run-dir")
    review_record.set_defaults(func=command_review_record)

    from mdf_core.lifecycle.incremental_plan import command_incremental_plan
    incremental_plan = subparsers.add_parser("incremental-integration-plan")
    incremental_plan.add_argument("--repo", required=True)
    incremental_plan.add_argument("--base", help="缺省取 objectives 记录的 incremental-integration 基线")
    incremental_plan.set_defaults(func=command_incremental_plan)

    from mdf_core.reviewing.report import command_report_check
    report_check = subparsers.add_parser("review-report-check")
    report_check.add_argument("--context-file", required=True)
    report_check.add_argument("--report-file", required=True)
    report_check.set_defaults(func=command_report_check)

    semver = subparsers.add_parser("semver-check")
    semver.add_argument("--previous", required=True)
    semver.add_argument("--candidate", required=True)
    semver.add_argument("--categories")
    semver.add_argument("--breaking", action="store_true")
    semver.set_defaults(func=command_semver)

    archive = subparsers.add_parser("archive")
    archive.add_argument("--repo", required=True)
    archive.add_argument("--epoch", required=True)
    archive.add_argument("--dry-run", action="store_true")
    archive.set_defaults(func=command_archive)

    from mdf_core.lifecycle.release_commits import command as release_commits
    commits = subparsers.add_parser("release-commits")
    for key in ("repo", "base", "head"):
        commits.add_argument("--" + key, required=True)
    commits.set_defaults(func=release_commits)

    closeout = subparsers.add_parser("release-closeout")
    closeout.add_argument("--commit-notes-json")
    closeout.add_argument("--repo", required=True)
    closeout.add_argument("--release-date")
    closeout.add_argument("--closures-json")
    closeout.add_argument("--deferred-acceptance-json")
    closeout.add_argument("--hotfix-change-json")
    closeout.add_argument("--dry-run", action="store_true")
    closeout.set_defaults(func=command_release_closeout)

    merge_cmd = subparsers.add_parser("merge")
    merge_cmd.add_argument("--repo", required=True)
    merge_cmd.add_argument("--source")
    merge_cmd.add_argument("--version")
    merge_cmd.set_defaults(func=command_finish_gitflow, phase="merge", pull=None)

    from mdf_core.lifecycle.consolidation import command_consolidate
    consolidate = subparsers.add_parser("consolidate")
    consolidate.add_argument("--repo", required=True)
    consolidate.add_argument("--incremental", action="store_true")
    for name in ("release-date", "closures-json", "deferred-acceptance-json", "hotfix-change-json", "commit-notes-json"):
        consolidate.add_argument(f"--{name}")
    consolidate.set_defaults(func=command_consolidate, dry_run=False)

    start = subparsers.add_parser("start")
    start.add_argument("--repo", required=True)
    start.add_argument(
        "--kind",
        choices=("feature", "bugfix", "release", "hotfix", "adhoc"),
        required=True,
    )
    start.add_argument("--name")
    start.add_argument("--work")
    start.add_argument("--manual", action="store_true")
    start.add_argument("--proposal")
    start.add_argument("--bug")
    start.add_argument("--objectives-file")
    start.add_argument("--version")
    start.add_argument("--from-commit", help="github-flow release 的历史切点 SHA；创建即冻结")
    start.add_argument("--support", help="github-flow hotfix 的维护线 <major.minor>")
    start.add_argument("--pick-commit", action="append", help="github-flow 修复来源的完整 SHA，可按移植顺序重复")
    start.add_argument("--pick-from", help="github-flow bugfix 的来源 support/<major.minor>")
    route = start.add_mutually_exclusive_group()
    route.add_argument("--external")
    route.add_argument("--no-external", action="store_true")
    start.add_argument("--qa", type=int)
    start.add_argument("--dev", type=int)
    start.add_argument("--reviewers", type=int)
    from mdf_core.lifecycle.roster import add_named_roster_argument, add_strategy_arguments
    add_named_roster_argument(start)
    add_strategy_arguments(start)
    start.set_defaults(func=command_start)

    from mdf_core.lifecycle.adhoc import command_status as command_adhoc_status
    adhoc_status = subparsers.add_parser("adhoc-status")
    adhoc_status.add_argument("--repo", required=True)
    adhoc_status.add_argument("--slug")
    adhoc_status.add_argument("--source")
    adhoc_status.set_defaults(func=command_adhoc_status)

    from mdf_core.documents.list_objects import command_list
    from mdf_core.documents.tree_view import command_tree
    from mdf_core.documents.prp_split import command_split
    from mdf_core.lifecycle.delivery import command_delivery
    from mdf_core.lifecycle.delivery_state import STAGES

    tree_parser = subparsers.add_parser("tree", allow_abbrev=False)
    tree_parser.add_argument("--repo", required=True)
    tree_parser.add_argument("--depth", type=int, default=3)
    tree_parser.add_argument("--markdown", action="store_true")
    tree_parser.set_defaults(func=command_tree)

    listing = subparsers.add_parser("list")
    listing.add_argument("--repo", required=True)
    listing.add_argument("--type", choices=("proposal", "bug"))
    listing.add_argument("--status", action="append", default=[])
    listing.add_argument("--milestone")
    listing.add_argument("--severity")
    listing.set_defaults(func=command_list)

    split = subparsers.add_parser("prp-split")
    split.add_argument("--repo", required=True)
    split.add_argument("--spec-file", required=True)
    split.add_argument("--dry-run", action="store_true")
    split.set_defaults(func=command_split)

    from mdf_core.documents.prp_review import command_prp_review
    prp_review = subparsers.add_parser("prp-review")
    prp_review.add_argument("action", choices=("prepare", "check", "ready", "draft", "commit"))
    prp_review.add_argument("--repo", required=True)
    prp_review.add_argument("--proposal", required=True)
    prp_review.add_argument("--confirmed-sha256")
    prp_review.add_argument("--ready-sha256")
    prp_review.add_argument("--message")
    prp_review.set_defaults(func=command_prp_review)

    delivery = subparsers.add_parser("delivery")
    delivery.add_argument(
        "action",
        choices=("status", "check", "record", "roster-join", "roster", "resolve-version", "seal-materials",
                 "route", "complete-stage"),
    )
    delivery.add_argument("--repo", required=True)
    delivery.add_argument("--version")
    delivery.add_argument("--prepare-closed")
    delivery.add_argument("--delivery-record")
    delivery.add_argument("--reproduction", action="append", default=[])
    delivery.add_argument("--review", action="append", default=[])
    delivery.add_argument("--source", help="route：恢复已收尾的 support hotfix")
    delivery.add_argument("--stage", choices=(*STAGES, "finish", "verify"))
    delivery.add_argument("--yolo", action="store_true", help="route：pr/close-out 入口无需确认")
    delivery.add_argument("--summary")
    delivery.add_argument("--policy-file")
    delivery.add_argument("--test-approval")
    delivery.add_argument("--qa-branch")
    delivery.add_argument("--dev-branch")
    delivery.add_argument("--hub-worker-id", default="native")
    delivery.add_argument("--hub-task")
    delivery.add_argument("--hub-attempt", type=int)
    add_strategy_arguments(delivery)
    delivery.set_defaults(func=command_delivery)

    from mdf_core.workspace.workflow_switch import command_workflow
    workflow = subparsers.add_parser("workflow")
    workflow.add_argument("action", choices=("switch", "ci"))
    workflow.add_argument("--repo", required=True)
    workflow.add_argument("--model", choices=("gitflow", "github-flow"))
    workflow.add_argument("--trunk")
    workflow.add_argument("--provider", choices=("github", "gitlab"), default="github")
    workflow.set_defaults(func=command_workflow)

    from mdf_core.workspace.planning import command_planning
    planning = subparsers.add_parser("planning")
    planning.add_argument("action", choices=("ensure", "land"))
    planning.add_argument("--repo", required=True)
    planning.set_defaults(func=command_planning)

    from mdf_core.workspace.pm import command_pm
    pm = subparsers.add_parser("pm")
    pm_actions = pm.add_subparsers(dest="action", required=True)
    pm_prepare = pm_actions.add_parser("prepare")
    pm_prepare.add_argument("--repo", required=True)
    pm_prepare.add_argument("--for-prp-review", action="store_true")
    pm_commit = pm_actions.add_parser("commit")
    pm_commit.add_argument("--repo", required=True)
    pm_commit.add_argument("--message", required=True)
    for action in ("rework", "finish-rework"):
        pm_rework = pm_actions.add_parser(action)
        pm_rework.add_argument("--repo", required=True)
        pm_rework.add_argument("--source", required=True)
    pm.set_defaults(func=command_pm)

    from mdf_core.workspace.to_target import command_to
    to_cmd = subparsers.add_parser("to")
    to_cmd.add_argument("--repo", required=True)
    to_cmd.add_argument("--target", required=True)
    to_cmd.set_defaults(func=command_to)

    from mdf_core.workspace.dev_pr import command_dev_pr
    dev_pr = subparsers.add_parser("dev-pr")
    dev_pr.add_argument("--repo", required=True)
    dev_pr.add_argument("--slug")
    dev_pr.set_defaults(func=command_dev_pr)
    from mdf_core.lifecycle.catchup import command_catchup
    catchup_cmd = subparsers.add_parser("catch-up")
    catchup_cmd.add_argument("--repo", required=True)
    catchup_cmd.add_argument("--complete", action="store_true")
    catchup_cmd.add_argument("--reviewed-head")
    catchup_cmd.add_argument("--summary")
    catchup_cmd.set_defaults(func=command_catchup)
    from mdf_core.lifecycle.release_publish import command_publish
    publish_cmd = subparsers.add_parser("publish")
    publish_cmd.add_argument("--repo", required=True)
    publish_cmd.add_argument("--source")
    publish_cmd.add_argument("--version", help="恢复同名 support hotfix 时指定版本")
    publish_cmd.add_argument("--pull", type=int)
    publish_cmd.set_defaults(func=command_publish)
    from mdf_core.workspace.changelog_sync import command_sync_changelog
    sync_changelog = subparsers.add_parser("sync-changelog")
    sync_changelog.add_argument("--repo", required=True)
    sync_changelog.add_argument("--source")
    sync_changelog.add_argument("--version")
    sync_changelog.add_argument("--complete", action="store_true")
    sync_changelog.set_defaults(func=command_sync_changelog)
    from mdf_core.lifecycle.target_integration import command_incremental_integration
    integration_cmd = subparsers.add_parser("incremental-integration")
    integration_cmd.add_argument("--repo", required=True)
    integration_cmd.add_argument("--complete", action="store_true")
    integration_cmd.add_argument("--reviewed-head")
    integration_cmd.add_argument("--summary")
    integration_cmd.set_defaults(func=command_incremental_integration)
    from mdf_core.workspace.dev_pr import command_trunk_pr
    trunk_pr = subparsers.add_parser("trunk-pr")
    trunk_pr.add_argument("--repo", required=True)
    trunk_pr.add_argument("--slug")
    trunk_pr.set_defaults(func=command_trunk_pr)

    from mdf_core.workspace.sync import command_sync
    sync_cmd = subparsers.add_parser("sync")
    sync_cmd.add_argument("--repo", required=True)
    sync_cmd.add_argument("--confirm")
    sync_cmd.add_argument("--pr", action="store_true", help="通过 PR/MR 同步受保护 trunk 的本地增量")
    sync_cmd.set_defaults(func=command_sync)

    from mdf_core.workspace.worktree_check import command_worktree_check
    worktree = subparsers.add_parser("worktree-check")
    worktree.add_argument("--repo", required=True)
    worktree.add_argument("--owner", required=True)
    worktree.add_argument("--role", choices=("owner", "qa", "dev"), required=True)
    worktree.add_argument("--index", type=int, default=1)
    worktree.add_argument("--design-commit")
    worktree.add_argument("--expected-head")
    worktree.add_argument("--handoff", action="store_true")
    worktree.set_defaults(func=command_worktree_check)

    from mdf_core.execution.module_verify import command_verify

    verify = subparsers.add_parser("verify")
    verify.add_argument("target", nargs="?", help="scope 或 named suite 名")
    verify.add_argument("--repo", required=True)
    verify.add_argument(
        "--scope",
        choices=("smart", "branch", "named"),
    )
    verify.add_argument(
        "--suites",
        help="named 范围：逗号分隔的 suite 名（固定入口或 named）",
    )
    verify.add_argument(
        "--module",
        action="append",
        default=[],
        help="smart 目标 module；可重复",
    )
    verify.add_argument(
        "--paths",
        action="append",
        default=[],
        help="改动路径，用于推断 smart module",
    )
    verify.add_argument(
        "--test",
        action="append",
        default=[],
        help="smart 额外 test/testcase 命令（Agent+Jev 选题后传入）",
    )
    verify.add_argument("--report-file", help="smart 结果另存到仓库内路径，替代默认报告")
    verify.add_argument("--no-coverage", action="store_true", help="仅限独立 smoke/release 调试，不使用或更新 clear commit")
    verify.add_argument("--force", action="store_true", help="忽略 clear commit，执行请求的 suite")
    verify.add_argument("--record", help="branch/named：收录 pending 报告目录中 Agent 写的 playbook JUnit")
    verify.set_defaults(func=command_verify)

    pull = subparsers.add_parser("pr")
    pull.add_argument("--repo", required=True)
    pull.add_argument("--source")
    pull.add_argument("--pull", type=int)
    pull.set_defaults(func=command_finish_gitflow, phase="pr")

    from mdf_core.lifecycle.pull_watch import command_pr_watch
    watch = subparsers.add_parser("pr-watch")
    watch.add_argument("--repo", required=True)
    watch.add_argument("--source")
    watch.add_argument("--pull", type=int)
    watch.add_argument("--head")
    watch.add_argument("--origin-run", type=int, action="append", default=[])
    watch.add_argument("--handled-review", action="append", default=[])
    watch.add_argument("--handled-comment", action="append", default=[])
    watch.add_argument("--allow-skipped", action="store_true")
    watch.add_argument("--timeout", type=float, default=3600)
    watch.add_argument("--renew", action="store_true")
    watch.set_defaults(func=command_pr_watch)

    finish = subparsers.add_parser("finish-gitflow")
    finish.add_argument("--repo", required=True)
    finish.add_argument("--source")
    finish.add_argument("--pull", type=int)
    finish.add_argument("--version")
    finish.set_defaults(func=command_finish_gitflow)

    from mdf_core.workspace.finish_hook import command_pre_gitflow_finish
    finish_hook = subparsers.add_parser("pre-gitflow-finish")
    finish_hook.add_argument("--repo", required=True)
    finish_hook.add_argument("--after")
    finish_hook.set_defaults(func=command_pre_gitflow_finish)

    from mdf_core.workspace.detach import command_detach
    detach = subparsers.add_parser("detach")
    detach.add_argument("--repo", required=True)
    detach.add_argument("--dry-run", action="store_true")
    detach.set_defaults(func=command_detach)

    from mdf_core.workspace.contract_switch import command_contract_switch
    contract = subparsers.add_parser("contract-switch")
    contract.add_argument("--repo", required=True)
    contract.set_defaults(func=command_contract_switch)

    run = subparsers.add_parser("run")
    run.add_argument("--repo", required=True)
    run.add_argument("--name", default="run")
    run.add_argument("command", nargs=argparse.REMAINDER)
    run.set_defaults(func=command_run)

    from mdf_core.integrations.integrate import command_integrate

    integrate = subparsers.add_parser("integrate")
    integrate.add_argument(
        "action",
        choices=("init", "peer", "send", "poll", "listen", "status", "received"),
    )
    integrate.add_argument("--repo", required=True)
    integrate.add_argument("--name")
    integrate.add_argument("--target")
    integrate.add_argument("--token")
    integrate.add_argument("--to")
    integrate.add_argument(
        "--kind",
        choices=("ping", "courtesy", "ack", "heartbeat", "send", "bug-request", "end"),
    )
    integrate.add_argument("--reply-to")
    integrate.add_argument("--body")
    integrate.add_argument("--observed")
    integrate.add_argument("--expected")
    integrate.add_argument("--repro")
    integrate.add_argument("--impact")
    integrate.add_argument("--timeout", type=float)
    integrate.add_argument("--new-round", action="store_true", help="init：开始另一次独立联调")
    integrate.add_argument("--renew", action="store_true")
    integrate.add_argument("--id")
    integrate.add_argument("--wait", type=float)
    integrate.add_argument("--bind", default="127.0.0.1:8765")
    integrate.set_defaults(func=command_integrate)
    from mdf_core.reconciliation.commands import register as register_reconcile
    register_reconcile(subparsers)
    return parser


def _failure(code: str, message: str, details, log: RunLog | None = None) -> int:
    print(
        json.dumps(
            {
                "ok": False,
                "error": code,
                "message": message,
                "details": details,
                "log": str(log.path) if log is not None else None,
            },
            ensure_ascii=False,
            sort_keys=True,
        ),
        file=sys.stderr,
    )
    return 1


def _drift(args) -> None:
    repo = getattr(args, "repo", None)
    if not isinstance(repo, str) or not repo:
        return
    try:
        from mdf_core.workspace.contract_switch import drift_hint
        hint = drift_hint(Path(repo))
    except Exception:
        return
    if hint:
        print(hint, file=sys.stderr)


# 进程内只复用静态命令定义。argparse 会直接返回未传参数的可变默认值。
_parser = cache(build_parser)


def _parse_args(argv):
    return deepcopy(_parser().parse_args(argv))


def _run(argv: list[str], log: RunLog | None) -> int:
    try:
        args = _parse_args(argv)
    except SystemExit as exc:
        if exc.code == 2 and argv and argv[0] in {"check", "validate", "fact-audit"}:
            return _failure("invalid_arguments", "命令参数无效", None, log)
        raise
    if log is not None:
        args.log_path = log.path
        _drift(args)
    try:
        args.func(args)
        return 0
    except MDFError as exc:
        return _failure(exc.code, str(exc), exc.details, log)
    except (OSError, UnicodeError) as exc:
        traceback.print_exc(file=sys.stderr)
        return _failure("operation_failed", str(exc), None, log)
    except Exception as exc:  # pragma: no cover - defensive CLI boundary
        traceback.print_exc(file=sys.stderr)
        return _failure("internal_error", str(exc), None, log)


def main(argv: list[str] | None = None) -> int:
    argv = list(sys.argv[1:] if argv is None else argv)
    if argv[:1] == ["hub"]:
        return _run(argv, None)
    try:
        log = RunLog(argv)
    except MDFError as exc:
        return _failure(exc.code, str(exc), exc.details)
    except OSError as exc:
        return _failure("log_dir_unwritable", str(exc), None)
    code = 1
    with log:
        try:
            code = _run(argv, log)
        except SystemExit as exc:
            code = exc.code if isinstance(exc.code, int) else int(exc.code is not None)
            raise
        finally:
            log.finish(code)
    return code
