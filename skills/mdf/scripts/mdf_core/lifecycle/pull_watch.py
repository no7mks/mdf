"""轮询 PR/MR、核验合并历史并返回返工证据。"""
import json
import re
import hashlib
from time import sleep

from mdf_core.foundation import waiting
from mdf_core.workspace.squash import common_dir
from mdf_core.foundation.errors import MDFError, emit
from mdf_core.integrations.pull_status import check_failures, pull_status
from mdf_core.integrations.forge import require_same
from mdf_core.lifecycle.pull_finish import Forge, lookup_pull, origin
from mdf_core.lifecycle.pull_history import inspect_pull, commit, path
from mdf_core.workspace.gitutil import current_branch, repo_path, require_git_root
from mdf_core.workspace.merge_policy import configured_delivery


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
    state["number"] = state.get("number") or number
    state.setdefault("head", None)
    if state.setdefault("allow_skipped", allow_skipped) != allow_skipped:
        raise MDFError("续接时的 CI 接受条件发生变化", code="invalid_arguments")
    for key, values in (("origins", origin_runs), ("reviews", handled_reviews), ("comments", handled_comments)):
        state[key] = sorted(set(state.get(key, [])) | set(values))
    try:
        with waiting.until(state["deadline"]):
            result = _watch(repo, source, forge, report, checkpoint, state, expected_head)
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


def current_pull(forge, pull):
    return forge.get(pull["id"])


def watch_identity(forge, pull):
    if "origin" in forge.identity and origin(forge.repo, forge.identity["provider"]) != forge.identity:
        raise MDFError("origin 身份已变化", code="pull_state_changed")
    return {**{key: forge.identity[key] for key in ("provider", "host", "project")}, "repo_id": pull["repo_id"]}


def _watch(repo, source, forge, report, checkpoint, state, explicit_head):
    known_attempts = {(run["kind"], run["project_id"], run["id"]): run["attempt"] for run in state.get("runs", [])}
    resume_delay = min(state.get("next_check", 0) - waiting.time.time(), waiting.remaining())
    if resume_delay > 0:
        sleep(resume_delay)
    expected_head, number = state["head"] or explicit_head, state["number"]

    def run_attempts():
        return [{"kind": kind, "project_id": project, "id": run_id, "attempt": attempt}
                for (kind, project, run_id), attempt in known_attempts.items()]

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
            pull, target = lookup_pull(repo, forge, source, number=number)
            if pull is None:
                raise MDFError("先用 pr 创建 PR/MR，再开始轮询", code="pull_not_recorded")
            identity = {**watch_identity(forge, pull), "source": source, "target": target, "number": pull["id"], "head": pull["head"]}
            if any(state.get(key) not in (None, value) for key, value in identity.items()):
                raise MDFError("PR/MR 等待身份变化", code="pull_state_changed")
            number = pull["id"]
            expected_head = expected_head or pull["head"]
            proof = inspect_pull(repo, pull, source, target, expected=expected_head, watch=True,
                                 explicit=explicit_head is not None or state.get("head_source") == "explicit")
            state.update(identity, head_source=proof["head_source"])
            waiting.save_wait(checkpoint, state)
            result = {**proof, "pull_request": pull}
            if proof["delivery_succeeded"] or pull["state"] == "closed":
                if not proof["delivery_succeeded"]:
                    result["status"] = "closed_without_merge"
                record_poll(report, result)
                return result
            if pull["state"] == "merged":
                state["negatives"] = state.get("negatives", 0) + 1
                state["last"] = {**result, "code": "head_not_in_target"}
                record_poll(report, state["last"])
                if state["negatives"] >= 3 or any(commit(repo, oid) and path(repo, oid, proof["target_tip"])
                                                   for oid in (pull["merge_commit"], pull.get("squash_commit"))):
                    raise MDFError("远端 target 不含平台已合并的 head", code="head_not_in_target", details=result)
                pause()
                continue
            snapshot = pull_status(forge, number, state["origins"], set(known_attempts), state["comments"], expected_head, pull)
            require_same(pull, snapshot["pull_request"])
            current = current_pull(forge, pull)
            require_same(pull, current)
            if current["state"] != "open":
                continue
            if snapshot["pull_request"]["state"] != "open":
                continue
        except MDFError as exc:
            failure = {"source": source, "error": str(exc), "code": exc.code}
            if exc.details:
                failure["details"] = exc.details
            record_poll(report, failure)
            if exc.code not in {"forge_failed", "forge_invalid_response", "command_failed"}:
                raise
            if report is not None:
                state["log"] = str(report)
            if not pause(str(exc)):
                return {"status": "query_failed"}
            continue
        result = {"source": source, **snapshot}
        record_poll(report, result)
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
        state["runs"] = run_attempts()
        waiting.save_wait(checkpoint, state)

        if "status_error" in snapshot:
            return {**result, "status": "comments_updated"}
        if stale_attempt:
            if not pause("平台只返回早于已观察轮次的 CI attempt"):
                return {"status": "query_failed"}
            continue
        checks = snapshot["checks"]
        failures = check_failures(checks, state["allow_skipped"])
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
