"""轮询 PR/MR、核验合并历史并返回返工证据。"""
import json
import re
import hashlib
from time import sleep

from mdf_core.foundation import waiting
from mdf_core.workspace.squash import common_dir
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
          handled_reviews=(), handled_comments=(), report=None, checkpoint=None, timeout=waiting.DEFAULT_TIMEOUT, renew=False):
    duration = waiting.duration(timeout)
    now = waiting.time.time()
    state = waiting.load_wait(checkpoint)
    changed_pull = number is not None and state.get("number") not in (None, number)
    changed_head = expected_head is not None and state.get("head") not in (None, expected_head)
    if state and (changed_pull or changed_head) and not renew and number and expected_head:
        # 明确指定另一个候选时先核验远端，错误的参数不得覆盖原恢复点。
        try:
            with waiting.until(now + duration):
                candidate, _ = lookup_pull(repo, forge, source, number=number)
        except waiting.WaitExpired as exc:
            raise MDFError("核验新候选超时，保留原等待记录", code="wait_timeout") from exc
        if candidate and candidate["id"] == number and candidate["head"] == expected_head:
            state = {}
    if state and any(value is not None and state.get(key) not in (None, value)
                     for key, value in (("number", number), ("head", expected_head))):
        raise MDFError("续接的 PR/MR 或 head 与原等待不符", code="pull_state_changed")
    if expected_head is not None and re.fullmatch(r"[0-9a-f]{40}", expected_head) is None:
        raise MDFError("--head 需要完整 commit SHA", code="invalid_arguments")
    # 评论交接只暂停外部等待。重新进入时仍使用同一份 CI 证据与剩余预算。
    if "remaining_on_handoff" in state:
        state["deadline"] = now + state.pop("remaining_on_handoff")
    if renew and (not state or state["deadline"] > now):
        raise MDFError("仅可对已超时的等待授权续等", code="invalid_arguments")
    if not state or renew:
        state.pop("timeout_reported", None)
        state.update(deadline=now + duration, failures=0, delay=15, next_check=0)
    state.update(number=state.get("number") or number, head=state.get("head") or expected_head)
    if state.setdefault("allow_skipped", allow_skipped) != allow_skipped:
        raise MDFError("续接时的 CI 接受条件发生变化", code="invalid_arguments")
    for key, values in (("origins", origin_runs), ("reviews", handled_reviews), ("comments", handled_comments)):
        state[key] = sorted(set(state.get(key, [])) | set(values))
    waiting.save_wait(checkpoint, state)
    try:
        with waiting.until(state["deadline"]):
            result = _watch(repo, source, forge, report, checkpoint, state)
    except waiting.WaitExpired:
        if report is not None and not state.get("timeout_reported"):
            record_poll(report, {"status": "wait_timeout", "deadline": state["deadline"], "last": state.get("last")})
            state.update(log=str(report), timeout_reported=True)
            waiting.save_wait(checkpoint, state)
        result = {"status": "wait_timeout"}
    if result["status"] in {"wait_timeout", "query_failed"}:
        return {**result, "source": source, "number": state["number"], "head": state["head"],
                "deadline": state["deadline"], "last": state.get("last"), "log": state.get("log"),
                "associated_runs": state.get("runs", []), "origin_runs": state["origins"],
                "error": state.get("error")}
    if result["status"] == "comments_updated":
        state["remaining_on_handoff"] = max(0, state["deadline"] - waiting.time.time())
        waiting.save_wait(checkpoint, state)
    elif checkpoint is not None:
        checkpoint.unlink(missing_ok=True)
    return result


def _watch(repo, source, forge, report, checkpoint, state):
    accepted = {"success"} | ({"skipped", "neutral"} if state["allow_skipped"] else set())
    known_attempts = {(run["kind"], run["project_id"], run["id"]): run["attempt"] for run in state.get("runs", [])}
    resume_delay = min(state.get("next_check", 0) - waiting.time.time(), waiting.remaining())
    if resume_delay > 0:
        sleep(resume_delay)
    expected_head, number = state["head"], state["number"]
    target = previous = None

    def pause(error=None):
        state["failures"] = state["failures"] + 1 if error else 0
        state["error"] = error
        delay = state["delay"]
        state["delay"] = min(120, delay * 2)
        state["next_check"] = waiting.time.time() + delay
        waiting.save_wait(checkpoint, state)
        if state["failures"] >= 3:
            return False
        sleep(min(delay, waiting.remaining()))
        return True

    while True:
        waiting.remaining()
        try:
            if target is None:
                pull, target = lookup_pull(repo, forge, source, number=number)
                if pull is None:
                    raise MDFError("先用 pr 创建 PR/MR，再开始轮询", code="pull_not_recorded")
                if number is not None and number != pull["id"]:
                    raise MDFError("平台返回了不同的 PR/MR", code="pull_state_changed")
                if state.get("target", target) != target:
                    raise MDFError("续接的 PR/MR 目标分支已变化", code="pull_state_changed")
                number = pull["id"]
                expected_head = expected_head or pull["head"]
                state.update(number=number, head=expected_head, target=target)
                waiting.save_wait(checkpoint, state)
            snapshot = pull_status(forge, number, state["origins"], set(known_attempts), state["comments"], expected_head)
        except MDFError as exc:
            if exc.code not in {"forge_failed", "forge_invalid_response"}:
                raise
            record_poll(report, {"source": source, "error": str(exc), "code": exc.code})
            if report is not None:
                state["log"] = str(report)
            previous = None
            if not pause(str(exc)):
                return {"status": "query_failed"}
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
        state["log"] = str(report) if report is not None else None
        state["last"] = {"pull": pull, "runs": [
            {key: item.get(key) for key in ("kind", "id", "project_id", "attempt", "conclusion", "url")}
            for item in snapshot.get("checks", []) if item.get("kind") in {"workflow", "pipeline"}]}
        runs = {(item["kind"], item["project_id"], item["id"]): item["attempt"] or 0
                for item in state["last"]["runs"]}
        missing_runs = not known_attempts.keys() <= runs.keys()
        stale_attempt = any(attempt < known_attempts.get(run, 0) for run, attempt in runs.items())
        for run, attempt in runs.items():
            known_attempts[run] = max(attempt, known_attempts.get(run, 0))
        state["runs"] = [{"kind": kind, "project_id": project, "id": run_id, "attempt": attempt}
                         for (kind, project, run_id), attempt in known_attempts.items()]
        waiting.save_wait(checkpoint, state)
        if pull["state"] == "closed":
            return {**result, "status": "closed_without_merge"}

        if "status_error" in snapshot:
            return {**result, "status": "comments_updated"}
        if stale_attempt:
            previous = None
            if not pause("平台只返回早于已观察轮次的 CI attempt"):
                return {"status": "query_failed"}
            continue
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
                                      or any(review not in state["reviews"] for review in snapshot["change_requests"])):
            return {**result, "status": "changes_requested"}
        if pull["state"] == "open" and snapshot["conflicts"]:
            return {**result, "status": "merge_conflict"}
        if snapshot.get("comments"):
            return {**result, "status": "comments_updated"}
        error = None
        if missing_runs:
            error = "此前已关联的运行未出现在查询结果中"
            record_poll(report, {"source": source, "code": "forge_invalid_response", "error": error})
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
                        error = str(exc)
                        record_poll(report, {"source": source, "error": error, "code": exc.code})
                    else:
                        state.update(failures=0, error=None)
                        waiting.save_wait(checkpoint, state)
                        previous = evidence
                        continue
            else:
                error = "缺少有效的 merge commit SHA"
                record_poll(report, {"source": source, "code": "forge_invalid_response", "error": error})
        previous = None
        if not pause(error):
            return {"status": "query_failed"}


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
    key = hashlib.sha256(json.dumps([identity["provider"], identity["host"], identity["project"], source]).encode()).hexdigest()
    checkpoint = common_dir(repo) / "mdf" / "pr-watch" / f"{key}.json"
    try:
        with waiting.file_lock(checkpoint.with_suffix(".lock"), "此 PR/MR 已有 watcher", "watch_busy"):
            result = watch(repo, source, Forge(repo, identity), args.origin_run, args.allow_skipped,
                           number=args.pull, expected_head=args.head, handled_reviews=args.handled_review,
                           handled_comments=args.handled_comment, report=args.log_path / "polls.jsonl",
                           timeout=args.timeout, renew=args.renew, checkpoint=checkpoint)
    except KeyboardInterrupt:
        raise SystemExit(130) from None
    emit({"ok": True, "operation": "pr-watch", "log": str(args.log_path / "polls.jsonl"), **result})
