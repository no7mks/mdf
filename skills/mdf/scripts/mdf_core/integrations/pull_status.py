"""GitHub 和 GitLab 的 PR/MR、review 与 CI 快照。"""
from collections import Counter
from hashlib import sha256
import re
from urllib.parse import urlencode, urlsplit

from mdf_core.foundation.errors import MDFError
from mdf_core.integrations import integration_gate as gate

INTEGRATION_GATE_PUSH_SKIPS = {"Integration Gate", "Prepare Workspace", "matrix.job_id || 'Checks'", "build", "summary"}


def pages(forge, endpoint, key=None, **query):
    page = 1
    while True:
        raw = forge.api(f"{endpoint}?{urlencode(dict(query, per_page=100, page=page))}")
        rows = raw.get(key) if key and isinstance(raw, dict) else raw
        if not isinstance(rows, list):
            raise MDFError("平台未返回完整的分页列表", code="forge_invalid_response")
        yield from rows
        if len(rows) < 100:
            if isinstance(raw, dict) and raw.get("total_count", 0) > (page - 1) * 100 + len(rows):
                raise MDFError("平台分页未覆盖全部结果", code="forge_invalid_response")
            return
        page += 1


def github_check(item, kind, *, url=None, attempt=None):
    status = item["status"]
    conclusion = item.get("conclusion") if status == "completed" else None
    if status == "completed" and not conclusion:
        raise MDFError("已结束的 GitHub 检查缺少 conclusion", code="forge_invalid_response")
    return {"kind": kind, "id": item.get("id", item.get("number")), "name": item.get("name"),
            "url": item.get("html_url") or item.get("details_url") or url, "status": status, "conclusion": conclusion,
            "attempt": attempt, "head": item.get("head_sha")}


def github_jobs(forge, run_endpoint, attempt, *, completed):
    newer_names = Counter()
    oldest = 1 if completed else attempt
    for number in range(attempt, oldest - 1, -1):
        jobs = list(pages(forge, f"{run_endpoint}/attempts/{number}/jobs", "jobs"))
        names = Counter(job["name"] for job in jobs)
        for job in jobs:
            name = job["name"]
            if name in newer_names:
                if names[name] != 1 or newer_names[name] != 1:
                    raise MDFError("无法按 job 名称归并 GitHub 部分重跑", code="forge_invalid_response")
            else:
                yield job, number
        newer_names = names | newer_names


def add_github_run(runs, run):
    run_id, attempt = run["id"], run["run_attempt"]
    if type(run_id) is not int or run_id <= 0 or type(attempt) is not int or attempt <= 0:
        raise MDFError("GitHub run 缺少有效 ID 或 attempt", code="forge_invalid_response")
    if run_id in runs:
        fields = ("run_attempt", "status", "conclusion", "check_suite_id", "head_sha")
        if any(runs[run_id].get(field) != run.get(field) for field in fields):
            raise MDFError("同一 GitHub run 的查询结果不一致", code="forge_invalid_response")
    runs[run_id] = run


def github_run_from_check(forge, project, runs_endpoint, item):
    # Actions 的 check 可能已可见，run 列表尚未更新，或 run 使用了不同的 head SHA。
    details = urlsplit(item.get("details_url") or "")
    path = re.fullmatch(re.escape("/" + project.removeprefix("repos/")) + r"/actions/runs/([0-9]+)(?:/job/[0-9]+)?",
                        details.path, re.IGNORECASE)
    if not path:
        raise MDFError("GitHub Actions check 缺少关联 run 证据", code="forge_invalid_response")
    run_id = int(path[1])
    run = forge.api(f"{runs_endpoint}/{run_id}")
    if run["id"] != run_id or run["check_suite_id"] != item["check_suite"]["id"]:
        raise MDFError("GitHub Actions check 与 run 的身份不一致", code="forge_invalid_response")
    return run


def github_run_matches_pull(pulls, number, head):
    return any(pr["number"] == number and pr["head"]["sha"] == head for pr in pulls)


def github_merge_run_belongs(run, raw, tracked_ids):
    head = raw["head"]["sha"]
    pulls = run.get("pull_requests", ())
    if (run["id"] in tracked_ids or run.get("head_sha") == head
            or (run.get("event") == "push" and run.get("head_sha") == raw["merge_commit_sha"])
            or github_run_matches_pull(pulls, raw["number"], head)):
        return True
    # A merge workflow can start on the old base SHA and finish after the merge.
    merged_at = raw.get("merged_at")
    created_at, updated_at = run.get("created_at"), run.get("updated_at")
    return bool(not pulls and merged_at and created_at and updated_at and created_at < merged_at <= updated_at)


def check_failures(checks, allow_skipped=False):
    accepted = {"success"} | ({"skipped", "neutral"} if allow_skipped else set())
    entries = {item["id"] for item in checks if item.get("kind") == "workflow"
               and item.get("event") == "pull_request_target" and item["conclusion"] == "success"}
    return [
        item for item in checks if item["conclusion"] is not None and item["conclusion"] not in accepted
        and not (item["conclusion"] == "skipped" and item.get("kind") in {"job", "step"} and item.get("run_id") in entries)
        and not (item["conclusion"] == "skipped" and item.get("kind") == "job" and item.get("expected_skip") is True)
    ]


def github_verified_gate_push(run, pull, statuses):
    merge = pull.get("merge_commit_sha")
    status = statuses.get(gate.CONTEXT, {})
    return (
        pull.get("merged") is True and bool(merge)
        and gate.bot(pull.get("merged_by"))
        and run.get("event") == "push" and run["status"] == "completed" and run.get("conclusion") == "success"
        and run.get("head_sha") == merge and run.get("head_branch") == pull["base"]["ref"]
        and (run.get("actor") or {}).get("login") == gate.BOT
        and run.get("path") == gate.WORKFLOW
        and status.get("context") == gate.CONTEXT and status.get("state") == "success" and gate.bot(status.get("creator"))
    )


def merge_run_required(run, raw, tracked_ids, candidate):
    if candidate is None:
        return github_merge_run_belongs(run, raw, tracked_ids)
    return not (
        gate.positive(run["id"]) and gate.positive(run["check_suite_id"])
        and run["id"] != candidate["run"]["id"] and run["id"] not in tracked_ids
        and gate.dispatch(run, raw["merge_commit_sha"], raw["base"]["ref"])
        and isinstance(run.get("pull_requests"), list)
        and not github_run_matches_pull(run["pull_requests"], raw["number"], raw["head"]["sha"])
        and run.get("created_at") and gate.timestamp(run["created_at"]) >= gate.timestamp(raw["merged_at"])
    )


def github_status(forge, endpoint, raw, origin_runs, known_runs=(), review_rows=None, *, candidate=None):
    number, head = raw["number"], raw["head"]["sha"]
    project = forge.endpoint.removesuffix("/pulls")
    reviews = {}
    if review_rows is None:
        review_rows = pages(forge, f"{endpoint}/reviews")
    for review in review_rows:
        if review["state"] in {"APPROVED", "CHANGES_REQUESTED", "DISMISSED"}:
            reviews[review["user"]["login"]] = {
                "id": review["id"], "state": review["state"], "head": review.get("commit_id"),
                "url": review.get("html_url"),
            }
    runs_endpoint = f"{project}/actions/runs"
    heads = [head]
    if ((raw.get("merged_at") or raw.get("merged") or raw.get("mergeable") is True)
            and raw.get("merge_commit_sha") and raw["merge_commit_sha"] != head):
        heads.append(raw["merge_commit_sha"])
    known_ids = {run_id for kind, _, run_id in known_runs if kind == "workflow"}
    origin_ids = set(origin_runs)
    tracked_ids = origin_ids | known_ids
    runs, excluded_suites = {}, set()
    statuses = {}
    if candidate:
        add_github_run(runs, candidate["run"])
    for sha in heads:
        for run in pages(forge, runs_endpoint, "workflow_runs", head_sha=sha):
            if sha == head or merge_run_required(run, raw, tracked_ids, candidate):
                add_github_run(runs, run)
            else:
                excluded_suites.add(run["check_suite_id"])
    for event in ("pull_request", "pull_request_target"):
        for run in pages(forge, runs_endpoint, "workflow_runs", event=event, branch=raw["head"]["ref"],
                         created=f'>={raw["created_at"]}'):
            if github_run_matches_pull(run["pull_requests"], number, head):
                add_github_run(runs, run)
    for run_id in sorted(origin_ids | (known_ids - runs.keys())):
        run = forge.api(f"{runs_endpoint}/{run_id}")
        if run["id"] != run_id:
            raise MDFError("GitHub 未返回指定的 run", code="forge_invalid_response")
        add_github_run(runs, run)
    checks = []
    workflow_suites = {run["check_suite_id"] for run in runs.values()}
    for sha in heads:
        commit = f"{project}/commits/{sha}"
        commit_checks = []
        for item in pages(forge, f"{commit}/check-runs", "check_runs"):
            suite = (item.get("check_suite") or {}).get("id")
            commit_checks.append((suite, item))
            if suite in workflow_suites or (sha != head and suite in excluded_suites):
                continue
            if (item.get("app") or {}).get("slug") != "github-actions":
                continue
            run = github_run_from_check(forge, project, runs_endpoint, item)
            if sha != head and not merge_run_required(run, raw, tracked_ids, candidate):
                excluded_suites.add(suite)
                continue
            add_github_run(runs, run)
            workflow_suites.add(suite)
        # Resolve suite ownership before emitting any checks, regardless of page order.
        for suite, item in commit_checks:
            actions = (item.get("app") or {}).get("slug") == "github-actions"
            if candidate and not actions:
                checks.append(github_check(item, "check"))
                continue
            if sha != head and suite in excluded_suites and suite not in workflow_suites:
                continue
            if suite not in workflow_suites or item["status"] != "completed":
                checks.append(github_check(item, "check"))
        if sha != head and gate.bot(raw.get("merged_by")):
            statuses = candidate["statuses"] if candidate else gate.latest_statuses(pages(forge, f"{commit}/statuses"))
            rows = statuses.values()
        else:
            rows = pages(forge, f"{commit}/status", "statuses")
        for item in rows:
            status = item["state"]
            checks.append({"kind": "commit_status", "id": item["id"], "name": item["context"],
                           "url": item.get("target_url"), "status": status, "head": sha,
                           "conclusion": None if status == "pending" else status})
    if (raw.get("merged_by") or {}).get("login") == "github-actions[bot]":
        merged_at = raw.get("merged_at")
        if not merged_at or not any(run["created_at"] <= merged_at <= run["updated_at"] for run in runs.values()):
            raise MDFError("GitHub Actions 已执行合并，但尚无关联 run 证据", code="forge_invalid_response")
    for run_id, run in sorted(runs.items()):
        attempt = run["run_attempt"]
        checks.append({**github_check(run, "workflow", attempt=attempt), "event": run.get("event")})
        jobs = list(github_jobs(forge, f"{runs_endpoint}/{run_id}", attempt, completed=run["status"] == "completed"))
        if candidate and run["status"] == "completed":
            if not jobs or any(job.get("conclusion") == "success" and not isinstance(job.get("steps"), list) for job, _ in jobs):
                raise MDFError("缺少已结束 run 的 jobs 或 steps", code="forge_invalid_response")
            if run_id == candidate["run"]["id"]:
                if (not any(number == attempt for _, number in jobs)
                        or any(job.get("run_id", run_id) != run_id or job.get("run_attempt", number) != number for job, number in jobs)):
                    raise MDFError("IG job 缺少最新 attempt 或归属不符", code="forge_invalid_response")
                names = Counter(job["name"].rsplit(" / ", 1)[-1] for job, _ in jobs)
                if any(names[name] != 1 for name in candidate["commands"]):
                    raise MDFError("IG 必需 job 缺失或重名", code="invalid_command_jobs")
        expected_gate_skips = github_verified_gate_push(run, raw, statuses) and any(
            job["name"] == "ig-entry" and job["status"] == "completed" and job.get("conclusion") == "success" for job, _ in jobs
        )
        for job, job_attempt in jobs:
            job_check = {**github_check(job, "job", attempt=job_attempt), "run_id": run_id}
            if job_check["conclusion"] == "skipped" and job["name"] in INTEGRATION_GATE_PUSH_SKIPS:
                if expected_gate_skips:
                    job_check["expected_skip"] = True
                elif candidate and run["status"] != "completed" and run.get("event") == "push":
                    # 等待 run 与 ig-entry 终态后再判定是否属于预期跳过。
                    job_check["conclusion"] = None
            checks.append(job_check)
            for step in job.get("steps", []):
                check = github_check(step, "step", url=job.get("html_url"), attempt=job_attempt)
                check.update(job_id=job["id"], run_id=run_id)
                if check["conclusion"] == "skipped":
                    check["conclusion"] = None if job["status"] != "completed" else job["conclusion"]
                checks.append(check)
    changes = [str(review["id"]) for review in reviews.values() if review["state"] == "CHANGES_REQUESTED"]
    return {"checks": checks, "reviews": reviews, "change_requests": changes,
            "conflicts": raw.get("mergeable") is False}


def gitlab_check(item, kind):
    status = item["status"]
    active = {"created", "waiting_for_resource", "preparing", "pending", "running", "scheduled",
              "waiting_for_callback", "canceling"}
    conclusion = None if status in active else status
    if status == "failed" and item.get("allow_failure"):
        conclusion = "success"
    if status == "manual":
        conclusion = "skipped" if item.get("allow_failure") else None
    return {"kind": kind, "id": item["id"], "name": item.get("name"), "url": item.get("web_url"),
            "status": status, "conclusion": conclusion, "head": item.get("sha")}


def gitlab_status(forge, endpoint, raw, origin_runs, known_runs=(), notes=None):
    project = raw["target_project_id"]
    pipelines_endpoint = f"{forge.endpoint.removesuffix('/merge_requests')}/pipelines"
    head = raw["sha"]
    head_pipeline = raw.get("head_pipeline") or {}
    mr_heads = {head, head_pipeline.get("sha")} - {None}
    ids = {item["id"] for item in pages(forge, f"{endpoint}/pipelines") if item["sha"] in mr_heads}
    ids.update(item["id"] for item in pages(forge, pipelines_endpoint, sha=head))
    if raw["state"] == "merged" and raw.get("merge_commit_sha") and raw["merge_commit_sha"] != head:
        ids.update(item["id"] for item in pages(forge, pipelines_endpoint, sha=raw["merge_commit_sha"]))
    ids.update(origin_runs)
    if head_pipeline:
        ids.add(head_pipeline["id"])
    pending = {(project, pipeline_id) for pipeline_id in ids}
    pending.update((owner, pipeline_id) for kind, owner, pipeline_id in known_runs if kind == "pipeline")
    seen, checks = set(), []
    while pending:
        owner, pipeline_id = min(pending)
        pending.remove((owner, pipeline_id))
        seen.add((owner, pipeline_id))
        pipeline = f"projects/{owner}/pipelines/{pipeline_id}"
        item = forge.api(pipeline)
        if item["id"] != pipeline_id:
            raise MDFError("GitLab 未返回指定的 pipeline", code="forge_invalid_response")
        checks.append({**gitlab_check(item, "pipeline"), "project_id": owner})
        for job in pages(forge, f"{pipeline}/jobs"):
            checks.append({**gitlab_check(job, "job"), "project_id": owner, "pipeline_id": pipeline_id})
        for bridge in pages(forge, f"{pipeline}/bridges"):
            checks.append({**gitlab_check(bridge, "bridge"), "project_id": owner, "pipeline_id": pipeline_id})
            downstream = bridge.get("downstream_pipeline")
            if downstream:
                key = (downstream.get("project_id") or owner, downstream["id"])
                if key not in seen:
                    pending.add(key)
    status = raw["detailed_merge_status"]
    reviewers = list(pages(forge, f"{endpoint}/reviewers"))
    requesting = {row["user"]["id"] for row in reviewers if row["state"] == "requested_changes"}
    changes = {}
    if requesting:
        if notes is None:
            notes = pages(forge, f"{endpoint}/notes", sort="desc")
        for note in notes:
            if note.get("system") and note.get("body") == "requested changes":
                reviewer = note["author"]["id"]
                if reviewer in requesting:
                    changes.setdefault(reviewer, str(note["id"]))
    incomplete = bool(requesting - changes.keys()) or (status == "requested_changes" and not changes)
    return {"checks": checks, "reviews": {"status": status, "reviewers": reviewers},
            "change_requests": sorted(changes.values()), "review_identity_unknown": incomplete,
            "conflicts": raw.get("has_conflicts") is True or status == "conflict"}


def comment_version(kind, row, author, url):
    body = row.get("body")
    if body is None:
        body = ""
    updated = row.get("updated_at") or row.get("submitted_at") or row.get("created_at") or ""
    digest = sha256(body.encode("utf-8")).hexdigest()
    return {"id": row["id"], "kind": kind, "author": author, "body": body, "url": url,
            "updated_at": updated, "version": f"{kind}:{row['id']}:{updated}:{digest}"}


def pull_status(forge, number, origin_runs, known_runs=(), handled_comments=(), expected_head=None, verify=None):
    endpoint = f"{forge.endpoint}/{number}"
    raw = forge.api(endpoint)
    try:
        pull = forge.normalize(raw)
        if forge.github:
            project = forge.endpoint.removesuffix("/pulls")
            rows = list(pages(forge, f"{endpoint}/reviews"))
            sources = (("issue", pages(forge, f"{project}/issues/{number}/comments")),
                       ("inline", pages(forge, f"{endpoint}/comments")),
                       ("review", (row for row in rows if row.get("body") and row["state"] != "PENDING")))
            comments = [comment_version(kind, row, (row.get("user") or {}).get("login"), row["html_url"])
                        for kind, items in sources for row in items]
            get_status = github_status
        else:
            rows = list(pages(forge, f"{endpoint}/notes", sort="desc"))
            comments = [comment_version("note", row, (row.get("author") or {}).get("username"), f"{pull['url']}#note_{row['id']}")
                        for row in rows if not row["system"]]
            get_status = gitlab_status
        snapshot = {"pull_request": pull, "comments": [item for item in comments if item["version"] not in handled_comments]}
        if verify and forge.github and pull["state"] == "merged":
            try:
                parallel = verify(pull, raw)
            except MDFError as exc:
                if isinstance(exc.details, dict):
                    exc.details.update(snapshot, expected_head=expected_head)
                raise
            snapshot["merge_verified"] = True
            if parallel is not None:
                comment = parallel.pop("result_comment")
                snapshot["comments"] = [item for item in snapshot["comments"] if not (
                    item["kind"] == "issue" and item["id"] == comment["id"] and item["body"] == comment["body"])]
                return {**snapshot, **parallel}
        if pull["state"] == "closed" or (expected_head is not None and pull["head"] != expected_head):
            return snapshot
        try:
            status = get_status(forge, endpoint, raw, origin_runs, known_runs, rows)
        except (MDFError, KeyError, TypeError, AttributeError) as exc:
            code = exc.code if isinstance(exc, MDFError) else "forge_invalid_response"
            if not snapshot["comments"] or code not in {"forge_failed", "forge_invalid_response"}:
                raise
            return {**snapshot, "status_error": {"code": code, "error": str(exc)}}
        return {**snapshot, **status}
    except (KeyError, TypeError, AttributeError) as exc:
        raise MDFError("平台状态响应缺少必要字段", code="forge_invalid_response") from exc
