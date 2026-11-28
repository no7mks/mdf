"""轮询 PR/MR、核验合并历史并返回返工证据。"""
import json
import re
import sys
from time import sleep

from mdf_core.foundation.errors import MDFError, emit
from mdf_core.integrations.pull_status import pull_status
from mdf_core.lifecycle.pull_finish import Forge, lookup_pull, origin, verified_merge
from mdf_core.workspace.gitutil import current_branch, repo_path, require_git_root
from mdf_core.workspace.merge_policy import configured_delivery, git


def record_poll(report, result):
    if report is not None:
        with report.open("a", encoding="utf-8") as stream:
            stream.write(json.dumps(result, ensure_ascii=False) + "\n")


def watch(repo, source, forge, origin_runs, allow_skipped, *, number=None, expected_head=None,
          handled_reviews=(), handled_comments=(), report=None):
    accepted = {"success"} | ({"skipped", "neutral"} if allow_skipped else set())
    handled = set(handled_reviews)
    handled_comments = set(handled_comments)
    if expected_head is not None and re.fullmatch(r"[0-9a-f]{40}", expected_head) is None:
        raise MDFError("--head 需要完整 commit SHA", code="invalid_arguments")
    target = previous = None
    associated_runs = set()
    while True:
        try:
            if target is None:
                pull, target = lookup_pull(repo, forge, source, number=number)
                if pull is None:
                    raise MDFError("先用 pr 创建 PR/MR，再开始轮询", code="pull_not_recorded")
                number = pull["id"]
                expected_head = expected_head or pull["head"]
            snapshot = pull_status(forge, number, origin_runs, associated_runs, handled_comments, expected_head)
        except MDFError as exc:
            if exc.code not in {"forge_failed", "forge_invalid_response"}:
                raise
            record_poll(report, {"source": source, "error": str(exc), "code": exc.code})
            previous = None
            print(f"pr-watch {source} · {exc.code} · 120 秒后重试", file=sys.stderr, flush=True)
            sleep(120)
            continue
        pull = snapshot["pull_request"]
        if (pull["id"] != number or pull["source"] != source or pull["target"] != target
                or pull["state"] not in {"open", "closed", "merged"}):
            raise MDFError("无法确认 PR/MR 身份或状态", code="forge_invalid_response")
        result = {"source": source, **snapshot}
        record_poll(report, result)
        if pull["head"] != expected_head:
            raise MDFError("PR/MR 的源提交已变化", code="pull_state_changed",
                           details={**result, "expected_head": expected_head})
        if pull["state"] == "closed":
            return {**result, "status": "closed_without_merge"}

        if "status_error" in snapshot:
            return {**result, "status": "comments_updated"}
        checks = snapshot["checks"]
        successful_entry_runs = {
            item["id"] for item in checks if item.get("kind") == "workflow"
            and item.get("event") == "pull_request_target" and item["conclusion"] == "success"
        }
        failures = [
            item for item in checks if item["conclusion"] is not None and item["conclusion"] not in accepted
            and not (item["conclusion"] == "skipped" and item.get("kind") in {"job", "step"}
                     and item.get("run_id") in successful_entry_runs)
            and not (item["conclusion"] == "skipped" and item.get("kind") == "job" and item.get("expected_skip") is True)
        ]
        if failures:
            return {**result, "status": "ci_failed", "failures": failures}
        if pull["state"] == "open" and (snapshot.get("review_identity_unknown")
                                      or any(review not in handled for review in snapshot["change_requests"])):
            return {**result, "status": "changes_requested"}
        if pull["state"] == "open" and snapshot["conflicts"]:
            return {**result, "status": "merge_conflict"}
        if snapshot.get("comments"):
            return {**result, "status": "comments_updated"}
        runs = {(item["kind"], item.get("project_id"), item["id"])
                for item in checks if item.get("kind") in {"workflow", "pipeline"}}
        missing_runs = not associated_runs <= runs
        if missing_runs:
            record_poll(report, {"source": source, "code": "forge_invalid_response", "error": "此前已关联的运行未出现在查询结果中"})
        associated_runs.update(runs)
        if pull["state"] == "merged" and not missing_runs and all(item["conclusion"] is not None for item in checks):
            merged = pull.get("merge_commit")
            if isinstance(merged, str) and re.fullmatch(r"[0-9a-f]{40}", merged):
                # Ignore pagination order. Compare run IDs, attempts and CI status along with the PR identity.
                evidence = (pull, sorted(json.dumps(check, sort_keys=True) for check in checks))
                if evidence == previous:
                    return {**result, "status": "merged"}
                if previous is None:
                    try:
                        git(repo, "fetch", "--no-tags", "--no-write-fetch-head", "--no-recurse-submodules", "--refmap=",
                            "origin", f"+refs/heads/{target}:refs/remotes/origin/{target}")
                        verified_merge(repo, pull, source, target, expected_head)
                    except MDFError as exc:
                        if exc.code != "command_failed":
                            raise
                        record_poll(report, {"source": source, "error": str(exc), "code": exc.code})
                    else:
                        previous = evidence
                        continue
            else:
                record_poll(report, {"source": source, "code": "forge_invalid_response", "error": "缺少有效的 merge commit SHA"})
        previous = None
        print(f"pr-watch #{number} · {pull['state']} · {len(checks)} 项检查 · 120 秒后复查", file=sys.stderr, flush=True)
        sleep(120)


def command_pr_watch(args):
    repo = repo_path(args.repo)
    require_git_root(repo)
    source = args.source or current_branch(repo)
    settings = configured_delivery(repo, source)
    if settings["mode"] != "pr":
        raise MDFError("pr-watch 仅适用于 PR mode", code="invalid_closeout")
    if any(run_id <= 0 for run_id in args.origin_run):
        raise MDFError("--origin-run 需要正整数 ID", code="invalid_run_id")
    identity = origin(repo, settings["provider"])
    try:
        result = watch(repo, source, Forge(repo, identity), args.origin_run, args.allow_skipped,
                       number=args.pull, expected_head=args.head, handled_reviews=args.handled_review,
                       handled_comments=args.handled_comment, report=args.log_path / "polls.jsonl")
    except KeyboardInterrupt:
        raise SystemExit(130) from None
    emit({"ok": True, "operation": "pr-watch", **result})
