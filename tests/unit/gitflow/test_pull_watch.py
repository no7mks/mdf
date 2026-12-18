"""PR watch 的离线平台快照与退出条件。"""
import json

import pytest

from mdf_core.foundation.errors import MDFError
from mdf_core.integrations import pull_status
from mdf_core.lifecycle import pull_watch


MERGED = {"id": 1, "state": "merged", "source": "adhoc/docs", "target": "master", "head": "a" * 40, "merge_commit": "b" * 40}


@pytest.fixture
def merged_watch(monkeypatch, tmp_path):
    sleeps = []
    verified = []
    monkeypatch.setattr(pull_watch, "lookup_pull", lambda *args, **kwargs: (MERGED, MERGED["target"]))
    monkeypatch.setattr(pull_watch, "sleep", sleeps.append)
    monkeypatch.setattr(pull_watch, "git", lambda *args: None)
    monkeypatch.setattr(pull_watch, "verified_merge", lambda *args: verified.append(args[1]["merge_commit"]))
    report = tmp_path / "polls.jsonl"

    def run(*snapshots, initially_open=False):
        sequence = iter(snapshots)
        first = True

        def status(*_):
            nonlocal first
            checks = next(sequence)
            if isinstance(checks, MDFError):
                raise checks
            if initially_open and first:
                first = False
                return {"pull_request": {**MERGED, "state": "open"}, "checks": checks, "change_requests": [], "conflicts": False}
            return {"pull_request": MERGED, "checks": checks}

        monkeypatch.setattr(pull_watch, "pull_status", status)
        result = pull_watch.watch(tmp_path, MERGED["source"], None, [], False, report=report)
        assert list(sequence) == []
        return result["status"], sleeps, verified, [json.loads(line) for line in report.read_text().splitlines()]

    return run


def test_watch_immediately_rechecks_passing_merge(merged_watch):
    checks = [{"id": 1, "conclusion": "success"}, {"id": 2, "conclusion": "success"}]
    status, sleeps, verified, _ = merged_watch(checks, list(reversed(checks)))
    assert status == "merged"
    assert sleeps == []
    assert verified == [MERGED["merge_commit"]]


@pytest.mark.parametrize("conclusion, expected", [("success", "merged"), ("failure", "ci_failed")])
def test_watch_waits_for_merge_workflow(merged_watch, conclusion, expected):
    pending = [{"id": 9, "kind": "workflow", "head": "base", "conclusion": None}]
    finished = [{**pending[0], "conclusion": conclusion}]
    status, sleeps, _, _ = merged_watch(pending, finished, *([finished] if expected == "merged" else []))
    assert status == expected
    assert sleeps == [15]


@pytest.mark.parametrize("dispatch_conclusion", ["success", "failure", "skipped"])
def test_watch_accepts_skipped_entry_jobs_and_waits_for_dispatch(monkeypatch, tmp_path, dispatch_conclusion):
    pulls_endpoint = "repos/team/project/pulls"
    runs_endpoint = "repos/team/project/actions/runs"
    raw = dict(number=1, head=dict(sha=MERGED["head"], ref=MERGED["source"]), created_at="2026-11-14T00:00:00Z")
    entry = dict(id=10, event="pull_request_target", head_sha="workflow-ref", pull_requests=[raw],
                 run_attempt=1, check_suite_id=10, status="completed", conclusion="success")
    dispatch_results = iter([None, dispatch_conclusion, dispatch_conclusion])
    dispatch = dict(id=11, event="workflow_dispatch", head_sha="workflow-ref", run_attempt=1, check_suite_id=11)
    entry_jobs = ["Prepare Workspace", "Checks", "build", "summary"]

    class Forge:
        github = True
        endpoint = pulls_endpoint

        def api(self, path):
            if path == f"{pulls_endpoint}/1":
                return raw
            assert path == f"{runs_endpoint}/11"
            conclusion = next(dispatch_results)
            dispatch.update(status="in_progress" if conclusion is None else "completed", conclusion=conclusion)
            return dispatch

        def normalize(self, response):
            assert response == raw
            return MERGED

    def pages(forge, path, key=None, **query):
        if path == runs_endpoint and query.get("event") == "pull_request_target":
            return [entry]
        if path == f"{runs_endpoint}/10/attempts/1/jobs":
            return [dict(id=job_id, name=name, status="completed", conclusion="skipped", steps=[
                dict(name="conditional", number=1, status="completed", conclusion="skipped")])
                for job_id, name in enumerate(entry_jobs, 20)]
        if path == f"{runs_endpoint}/11/attempts/1/jobs":
            return [dict(id=24, name="build", status=dispatch["status"], conclusion=dispatch["conclusion"])]
        return []

    sleeps = []
    monkeypatch.setattr(pull_status, "pages", pages)
    monkeypatch.setattr(pull_watch, "lookup_pull", lambda *args, **kwargs: (MERGED, MERGED["target"]))
    monkeypatch.setattr(pull_watch, "sleep", sleeps.append)
    monkeypatch.setattr(pull_watch, "git", lambda *args: None)
    monkeypatch.setattr(pull_watch, "verified_merge", lambda *args: None)

    result = pull_watch.watch(tmp_path, MERGED["source"], Forge(), [11], False)
    assert result["status"] == ("merged" if dispatch_conclusion == "success" else "ci_failed")
    assert sleeps == [15]
    assert [check["name"] for check in result["checks"]
            if check["kind"] == "job" and check["run_id"] == 10 and check["conclusion"] == "skipped"] == entry_jobs
    if dispatch_conclusion != "success":
        assert [(check["kind"], check["id"]) for check in result["failures"]] == [("workflow", 11), ("job", 24)]


@pytest.fixture
def watch_gate_merge(monkeypatch, tmp_path):
    project = "repos/team/project"
    merge = MERGED["merge_commit"]
    gate = {"login": "integration-gate[bot]", "type": "Bot"}
    skipped_names = ("Prepare Workspace", "matrix.job_id || 'Checks'", "build", "summary")

    def watch(*, run_fields=None, pull_fields=None, status_head=merge, status_state="success", entry="success",
              extra_jobs=(), allow_skipped=False):
        raw = dict(number=1, merged=True, merged_by=gate, merge_commit_sha=merge, base=dict(ref=MERGED["target"]),
                   head=dict(sha=MERGED["head"], ref=MERGED["source"]), created_at="2026-11-14T00:00:00Z")
        raw.update(pull_fields or {})
        run = dict(id=10, event="push", actor=gate, path=".github/workflows/integration-gate-checks.yml", head_sha=merge,
                   head_branch=MERGED["target"], run_attempt=1, check_suite_id=10, status="completed", conclusion="success")
        run.update(run_fields or {})
        skipped_jobs = [dict(id=index, name=name, status="completed", conclusion="skipped")
                        for index, name in enumerate(skipped_names, 21)]

        class Forge:
            endpoint = f"{project}/pulls"
            github = True

            def api(self, path):
                assert path == f"{self.endpoint}/1"
                return raw

            def normalize(self, response):
                assert response is raw
                if not raw["merged"]:
                    return {**MERGED, "state": "open", "merge_commit": None}
                return MERGED

        def pages(forge, path, key=None, **query):
            if path == f"{project}/actions/runs" and query.get("head_sha") == run["head_sha"]:
                return [run]
            if path == f"{project}/actions/runs/10/attempts/1/jobs":
                return [dict(id=20, name="ig-entry", status="completed", conclusion=entry), *skipped_jobs, *extra_jobs]
            if path == f"{project}/commits/{status_head}/statuses":
                return [dict(id=30, creator=gate, created_at="2026-11-14T00:00:00Z", context="integration-gate/verified-merge", state=status_state)]
            return []

        def unexpected_sleep(seconds):
            pytest.fail(f"无需等待时执行了 sleep({seconds})")

        monkeypatch.setattr(pull_status, "pages", pages)
        monkeypatch.setattr(pull_watch, "lookup_pull", lambda *args, **kwargs: (MERGED, MERGED["target"]))
        monkeypatch.setattr(pull_watch, "sleep", unexpected_sleep)
        monkeypatch.setattr(pull_watch, "git", lambda *args: None)
        monkeypatch.setattr(pull_watch, "verified_merge", lambda *args: None)
        return pull_watch.watch(tmp_path, MERGED["source"], Forge(), [], allow_skipped)

    return watch


def test_watch_accepts_only_expected_skips_in_verified_gate_merge_push(watch_gate_merge):
    result = watch_gate_merge()
    assert result["status"] == "merged"
    assert [item["id"] for item in result["checks"] if item["conclusion"] == "skipped"] == [21, 22, 23, 24]


@pytest.mark.parametrize("overrides", [
    {"run_fields": {"actor": {"login": "human"}}},
    {"run_fields": {"path": ".github/workflows/other.yml"}},
    {"run_fields": {"head_branch": "other"}},
    {"run_fields": {"head_sha": MERGED["head"]}},
    {"run_fields": {"event": "workflow_dispatch", "head_sha": MERGED["head"]}},
    {"run_fields": {"conclusion": "failure"}},
    {"pull_fields": {"merged_by": {"login": "human"}}},
    {"pull_fields": {"merged": False, "mergeable": True}},
    {"status_head": None},
    {"status_head": MERGED["head"]},
    {"status_state": "pending"},
    {"entry": "skipped"},
])
def test_watch_counts_gate_skips_without_verified_merge_evidence(watch_gate_merge, overrides):
    result = watch_gate_merge(**overrides)
    assert result["status"] == "ci_failed"
    assert {21, 22, 23, 24} <= {item["id"] for item in result["failures"]}


@pytest.mark.parametrize("allow_skipped", [False, True])
def test_watch_preserves_real_failures_and_allow_skipped_during_gate_merge(watch_gate_merge, allow_skipped):
    jobs = (
        dict(id=25, name="other", status="completed", conclusion="skipped"),
        dict(id=26, name="other neutral", status="completed", conclusion="neutral"),
        dict(id=27, name="build", status="completed", conclusion="failure", steps=[
            dict(number=1, name="test", status="completed", conclusion="failure"),
        ]),
    )
    result = watch_gate_merge(extra_jobs=jobs, allow_skipped=allow_skipped)
    assert result["status"] == "ci_failed"
    assert [(item["kind"], item["id"]) for item in result["failures"]] == (
        [] if allow_skipped else [("job", 25), ("job", 26)]
    ) + [("job", 27), ("step", 1)]


@pytest.mark.parametrize("run_id, attempt, conclusion", [(10, 1, None), (9, 2, None), (9, 2, "success")])
def test_watch_restarts_after_new_run_or_attempt(merged_watch, run_id, attempt, conclusion):
    passing = [{"id": 9, "attempt": 1, "conclusion": "success"}]
    changed = [{"id": run_id, "attempt": attempt, "conclusion": conclusion}]
    if run_id == 10:
        changed = passing + changed
    finished = [dict(item, conclusion="success") for item in changed]
    status, sleeps, verified, _ = merged_watch(passing, changed, finished, finished)
    assert status == "merged"
    assert sleeps == [15]
    assert verified == [MERGED["merge_commit"]] * 2


@pytest.mark.parametrize("code", ["forge_failed", "forge_invalid_response"])
def test_watch_retries_uncertain_recheck_even_without_visible_ci(merged_watch, code):
    status, sleeps, verified, polls = merged_watch([], MDFError("查询不完整", code=code), [], [])
    assert status == "merged"
    assert sleeps == [15]
    assert verified == [MERGED["merge_commit"]] * 2
    assert polls[1]["code"] == code


@pytest.mark.parametrize("initially_open", [False, True])
def test_watch_waits_when_a_previously_associated_run_disappears(merged_watch, initially_open):
    checks = [{"kind": "workflow", "id": 9, "conclusion": "success"}]
    first = [{**checks[0], "conclusion": None}] if initially_open else checks
    status, sleeps, _, polls = merged_watch(first, [], [], checks, checks, initially_open=initially_open)
    assert status == "merged"
    assert sleeps == ([15, 30, 60] if initially_open else [15, 30])
    assert sum(poll.get("code") == "forge_invalid_response" for poll in polls) == 2


def test_watch_rejects_replacement_head(monkeypatch, tmp_path):
    pull = {"id": 1, "state": "open", "source": "adhoc/docs", "target": "master", "head": "a" * 40}
    monkeypatch.setattr(pull_watch, "lookup_pull", lambda *args, **kwargs: (pull, pull["target"]))
    snapshots = iter((pull, {**pull, "state": "merged", "head": "b" * 40}))
    monkeypatch.setattr(pull_watch, "pull_status", lambda *_: {
        "pull_request": next(snapshots), "checks": [], "change_requests": [], "conflicts": False,
    })
    monkeypatch.setattr(pull_watch, "sleep", lambda _: None)
    with pytest.raises(MDFError) as exc:
        pull_watch.watch(tmp_path, pull["source"], None, [], False, expected_head=pull["head"])
    assert exc.value.code == "pull_state_changed"


@pytest.mark.parametrize("explicit_origin", [True, False])
def test_github_snapshot_directly_queries_origin_or_previously_seen_run(monkeypatch, explicit_origin):
    class Forge:
        endpoint = "repos/team/project/pulls"

        def api(self, endpoint):
            assert endpoint == "repos/team/project/actions/runs/9"
            return dict(id=9, status="completed", conclusion="failure", run_attempt=2, check_suite_id=4,
                        head_sha="base", html_url="https://forge.invalid/runs/9")

    def pages(forge, endpoint, key=None, **query):
        if endpoint.endswith("/attempts/2/jobs"):
            return [dict(id=3, name="test", status="completed", conclusion="failure", steps=[
                dict(name="test", number=1, status="completed", conclusion="failure")])]
        if endpoint.endswith("/attempts/1/jobs"):
            return [dict(id=1, name="test", status="completed", conclusion="failure"),
                    dict(id=2, name="lint", status="completed", conclusion="skipped")]
        assert "/jobs" not in endpoint
        return []

    monkeypatch.setattr(pull_status, "pages", pages)
    raw = dict(number=1, head=dict(sha="tip", ref="adhoc/docs"), mergeable=True, created_at="2026-11-14T00:00:00Z")
    origins, known = ([9], []) if explicit_origin else ([], [("workflow", None, 9)])
    result = pull_status.github_status(Forge(), "repos/team/project/pulls/1", raw, origins, known)
    assert [check["kind"] for check in result["checks"]] == ["workflow", "job", "step", "job"]
    assert [check["attempt"] for check in result["checks"]] == [2, 2, 2, 1]
    assert result["checks"][-1]["conclusion"] == "skipped"
    assert result["checks"][0]["head"] == "base"
    assert result["checks"][2]["job_id"] == 3


@pytest.mark.parametrize("use_known_pipeline", [False, True])
def test_gitlab_snapshot_waits_for_child_pipeline(monkeypatch, use_known_pipeline):
    class Forge:
        endpoint = "projects/team%2Fproject/merge_requests"

        def api(self, endpoint):
            if endpoint == "projects/2/pipelines/9":
                return dict(id=9, status="success", sha="tip")
            assert endpoint == "projects/3/pipelines/10"
            return dict(id=10, status="waiting_for_callback", sha="child")

    def pages(forge, endpoint, key=None, **query):
        if not use_known_pipeline and endpoint == "projects/2/pipelines/9/bridges":
            return [dict(id=5, status="success", downstream_pipeline=dict(project_id=3, id=10))]
        return []

    monkeypatch.setattr(pull_status, "pages", pages)
    raw = dict(target_project_id=2, state="opened", sha="tip", head_pipeline=dict(id=9),
               detailed_merge_status="ci_still_running")
    known = [("pipeline", 3, 10)] if use_known_pipeline else []
    checks = pull_status.gitlab_status(Forge(), "projects/team%2Fproject/merge_requests/1", raw, [], known)["checks"]
    assert [check["project_id"] for check in checks] == ([2, 3] if use_known_pipeline else [2, 2, 3])
    assert checks[-1]["conclusion"] is None


def test_github_snapshot_tracks_merge_commit_status_and_old_change_request(monkeypatch):
    class Forge:
        endpoint = "repos/team/project/pulls"

    def pages(forge, endpoint, key=None, **query):
        if endpoint.endswith("/reviews"):
            return [dict(id=6, state="CHANGES_REQUESTED", user=dict(login="reviewer"), commit_id="old-tip")]
        if endpoint.endswith("/commits/merged/status"):
            return [dict(id=1, context="external", state="pending")]
        return []

    monkeypatch.setattr(pull_status, "pages", pages)
    raw = dict(number=1, head=dict(sha="tip", ref="adhoc/docs"), created_at="2026-11-14T00:00:00Z",
               merged_at="2026-11-14T01:00:00Z", merge_commit_sha="merged")
    snapshot = pull_status.github_status(Forge(), "repos/team/project/pulls/1", raw, [])
    assert snapshot["change_requests"] == ["6"]
    assert snapshot["checks"][0]["head"] == "merged"
    assert snapshot["checks"][0]["conclusion"] is None


@pytest.fixture
def github_gate_snapshot(monkeypatch):
    pulls_endpoint = "repos/team/project/pulls"
    runs_endpoint = "repos/team/project/actions/runs"
    merged_at = "2026-11-14T00:03:00Z"

    def make_forge(event, conclusion, listed, *, actions_check_first=True, merged=True):
        raw = dict(number=1, head=dict(sha=MERGED["head"], ref=MERGED["source"]), created_at="2026-11-14T00:00:00Z",
                   merged=merged, mergeable=True, merged_at=merged_at if merged else None, merge_commit_sha=MERGED["merge_commit"],
                   merged_by=dict(login="github-actions[bot]") if merged else None)

        def run(run_id, event, *, created_at=merged_at, conclusion="success", pull_requests=()):
            return dict(id=run_id, event=event, head_sha=MERGED["merge_commit"], check_suite_id=run_id, run_attempt=1,
                        status="completed" if conclusion else "in_progress", conclusion=conclusion, created_at=created_at,
                        updated_at="2026-11-14T00:06:00Z", pull_requests=pull_requests)

        runs = {
            10: dict(run(10, "workflow_dispatch", created_at="2026-11-14T00:01:00Z"), head_sha="base"),
            11: run(11, "push"),
            12: run(12, event, created_at="2026-11-14T00:04:00Z", conclusion=conclusion),
            13: run(13, "workflow_dispatch", pull_requests=[dict(number=1, head=dict(sha=MERGED["head"]))]),
            14: run(14, "repository_dispatch"),
        }
        queried_jobs = []

        class Forge:
            github = True
            endpoint = pulls_endpoint

            def api(self, path):
                if path == f"{pulls_endpoint}/1":
                    return raw
                prefix, run_id = path.rsplit("/", 1)
                assert prefix == runs_endpoint
                return runs[int(run_id)]

            def normalize(self, response):
                assert response == raw
                return MERGED if merged else {**MERGED, "state": "open", "merge_commit": None}

        def pages(forge, path, key=None, **query):
            if path == runs_endpoint and query.get("head_sha") == MERGED["merge_commit"]:
                return [runs[11], runs[13], runs[14], *([runs[12]] if listed else [])]
            if path.endswith(f'/commits/{MERGED["merge_commit"]}/check-runs'):
                check_ids = [20, 21] if actions_check_first else [21, 20]
                return [dict(id=check_id, status=runs[run_id]["status"], conclusion=runs[run_id]["conclusion"],
                             app=None if check_id == 21 else dict(slug="github-actions"), check_suite=dict(id=run_id),
                             details_url=f"https://forge.invalid/team/project/actions/runs/{run_id}/job/{check_id}")
                        for check_id, run_id in [(check_ids[0], 12), (check_ids[1], 12), (22, 14)]]
            if key == "jobs":
                run_id = int(path.split("/")[-4])
                queried_jobs.append(run_id)
                return [dict(id=100 + run_id, name="test", status=runs[run_id]["status"], conclusion=runs[run_id]["conclusion"])]
            return []

        monkeypatch.setattr(pull_status, "pages", pages)
        return Forge(), queried_jobs

    return make_forge


@pytest.mark.parametrize("event, listed, actions_check_first", [
    ("workflow_dispatch", True, True), ("workflow_dispatch", False, True),
    ("workflow_dispatch", False, False), ("schedule", True, True),
])
def test_github_snapshot_excludes_unrelated_merge_commit_runs(github_gate_snapshot, event, listed, actions_check_first):
    forge, queried_jobs = github_gate_snapshot(event, None, listed, actions_check_first=actions_check_first)
    snapshot = pull_status.pull_status(forge, 1, [10], [("workflow", None, 14)])
    assert [(check["kind"], check["id"]) for check in snapshot["checks"]] == [
        (kind, run_id + offset) for run_id in (10, 11, 13, 14) for kind, offset in (("workflow", 0), ("job", 100))
    ]
    assert queried_jobs == [10, 11, 13, 14]


def test_github_open_pr_keeps_associated_check_runs_on_test_merge_sha(github_gate_snapshot):
    forge, queried_jobs = github_gate_snapshot("workflow_dispatch", "failure", False, actions_check_first=False, merged=False)
    snapshot = pull_status.pull_status(forge, 1, [])
    assert [(check["kind"], check["id"]) for check in snapshot["checks"]] == [
        ("workflow", 11), ("job", 111), ("workflow", 13), ("job", 113)
    ]
    assert queried_jobs == [11, 13]


@pytest.mark.parametrize("conclusion, listed, actions_check_first", [
    (None, True, True), ("failure", False, True), (None, False, False), ("failure", False, False),
])
def test_watch_merges_without_waiting_for_next_gate_run(
        monkeypatch, tmp_path, github_gate_snapshot, conclusion, listed, actions_check_first):
    forge, queried_jobs = github_gate_snapshot("workflow_dispatch", conclusion, listed, actions_check_first=actions_check_first)
    monkeypatch.setattr(pull_watch, "lookup_pull", lambda *args, **kwargs: (MERGED, MERGED["target"]))
    monkeypatch.setattr(pull_watch, "git", lambda *args: None)
    monkeypatch.setattr(pull_watch, "verified_merge", lambda *args: None)

    def unexpected_sleep(seconds):
        pytest.fail(f"已合并的 PR 不应等待其他 PR 的 CI（sleep {seconds}s）")

    monkeypatch.setattr(pull_watch, "sleep", unexpected_sleep)
    result = pull_watch.watch(tmp_path, MERGED["source"], forge, [10, 14], False)
    assert result["status"] == "merged"
    assert queried_jobs == [10, 11, 13, 14] * 2


@pytest.mark.parametrize("visible_link", [True, False])
def test_github_check_links_to_merge_workflow_on_another_sha(monkeypatch, visible_link):
    class Forge:
        endpoint = "repos/team/project/pulls"

        def api(self, endpoint):
            assert endpoint == "repos/team/project/actions/runs/42"
            return dict(id=42, name="Auto-merge", head_sha="base", run_attempt=1, status="in_progress", check_suite_id=8,
                        event="workflow_dispatch", created_at="2026-11-14T00:01:00Z", updated_at="2026-11-14T00:04:00Z")

    def pages(forge, endpoint, key=None, **query):
        if endpoint.endswith("/commits/merged/check-runs"):
            return [dict(id=7, status="completed", conclusion="success", app=dict(slug="github-actions"),
                         check_suite=dict(id=8), details_url="https://forge.invalid/team/project/actions/runs/42/job/7"
                         if visible_link else None)]
        return []

    monkeypatch.setattr(pull_status, "pages", pages)
    raw = dict(number=1, head=dict(sha="tip", ref="adhoc/docs"), created_at="2026-11-14T00:00:00Z",
               merged=True, merged_at="2026-11-14T00:03:00Z", merge_commit_sha="merged")
    if not visible_link:
        with pytest.raises(MDFError, match="缺少关联 run 证据"):
            pull_status.github_status(Forge(), "repos/team/project/pulls/1", raw, [])
        return
    checks = pull_status.github_status(Forge(), "repos/team/project/pulls/1", raw, [])["checks"]
    assert [(check["id"], check["head"], check["conclusion"]) for check in checks] == [(42, "base", None)]


@pytest.mark.parametrize("has_earlier_ci", [False, True])
def test_github_actions_merge_without_visible_merge_run_has_incomplete_evidence(monkeypatch, has_earlier_ci):
    class Forge:
        endpoint = "repos/team/project/pulls"

    def pages(forge, endpoint, key=None, **query):
        if has_earlier_ci and query.get("head_sha") == "tip":
            return [dict(id=9, run_attempt=1, check_suite_id=8, created_at="2026-11-14T00:01:00Z",
                         updated_at="2026-11-14T00:02:00Z")]
        return []

    monkeypatch.setattr(pull_status, "pages", pages)
    raw = dict(number=1, head=dict(sha="tip", ref="adhoc/docs"), created_at="2026-11-14T00:00:00Z",
               merged_at="2026-11-14T00:03:00Z", merge_commit_sha="merged", merged_by=dict(login="github-actions[bot]"))
    with pytest.raises(MDFError, match="尚无关联 run 证据"):
        pull_status.github_status(Forge(), "repos/team/project/pulls/1", raw, [])


def test_github_skipped_step_waits_for_running_job(monkeypatch):
    class Forge:
        endpoint = "repos/team/project/pulls"

    def pages(forge, endpoint, key=None, **query):
        if query.get("head_sha") == "tip":
            return [dict(id=9, status="in_progress", run_attempt=2, check_suite_id=4)]
        if endpoint.endswith("/attempts/2/jobs"):
            return [dict(id=3, name="test", status="in_progress", steps=[
                dict(name="conditional", number=1, status="completed", conclusion="skipped")])]
        assert "/attempts/" not in endpoint
        return []

    monkeypatch.setattr(pull_status, "pages", pages)
    raw = dict(number=1, head=dict(sha="tip", ref="adhoc/docs"), created_at="2026-11-14T00:00:00Z")
    snapshot = pull_status.github_status(Forge(), "repos/team/project/pulls/1", raw, [])
    assert all(check["conclusion"] is None for check in snapshot["checks"])


def test_handled_review_only_suppresses_the_same_request(monkeypatch, tmp_path):
    pull = {"id": 1, "state": "open", "source": "adhoc/docs", "target": "master", "head": "tip"}
    requests = iter([["6"], ["6", "7"]])
    sleeps = []
    monkeypatch.setattr(pull_watch, "lookup_pull", lambda *args, **kwargs: (pull, pull["target"]))
    monkeypatch.setattr(pull_watch, "sleep", sleeps.append)
    monkeypatch.setattr(pull_watch, "pull_status", lambda *args: {
        "pull_request": pull, "checks": [], "change_requests": next(requests), "conflicts": False,
    })
    result = pull_watch.watch(tmp_path, pull["source"], None, [], False, handled_reviews=["6"])
    assert result["status"] == "changes_requested"
    assert result["change_requests"] == ["6", "7"]
    assert sleeps == [15]


def test_pagination_rejects_incomplete_platform_results():
    class Forge:
        def api(self, endpoint):
            return dict(total_count=101, jobs=[dict(id=1)])

    with pytest.raises(MDFError, match="分页未覆盖全部结果"):
        list(pull_status.pages(Forge(), "jobs", "jobs"))


@pytest.mark.parametrize("github", [True, False])
def test_watch_hands_comments_to_agent_and_wakes_on_edit(monkeypatch, tmp_path, github, capsys):
    pull = {**MERGED, "state": "open", "url": "https://forge.example/p/1"}
    base = "repos/team/project" if github else "projects/7"
    endpoint = base + ("/pulls" if github else "/merge_requests")
    path = base + "/issues/1/comments" if github else endpoint + "/1/notes"
    comment = dict(id=45, body="pending", updated_at="2026-11-28T14:20:00Z",
                   user=dict(login="ci-bot"), author=dict(username="reviewer"), system=False,
                   html_url=pull["url"] + "#issuecomment-45")

    class Forge:
        def api(self, url):
            if url == endpoint + "/1":
                return dict(number=1, head=dict(sha=pull["head"], ref=pull["source"]), created_at=comment["updated_at"],
                            target_project_id=7, sha=pull["head"], state="opened", detailed_merge_status="mergeable")
            if url.partition("?")[0] == path:
                return [comment.copy()]
            if "/actions/runs?" in url:
                return {"workflow_runs": []}
            if "/check-runs?" in url:
                return {"check_runs": []}
            if "/status?" in url:
                return {"statuses": []}
            return []

        def normalize(self, raw):
            return pull

    forge = Forge()
    forge.github, forge.endpoint = github, endpoint
    monkeypatch.setattr(pull_watch, "lookup_pull", lambda *a, **kw: (pull, pull["target"]))

    def watch(*args, head=None):
        return pull_watch.watch(tmp_path, pull["source"], forge, [], False, handled_comments=args, expected_head=head)

    def edit(seconds):
        assert seconds == 15 and comment["body"] == "pending"
        comment.update(body="validation failed", updated_at="2026-11-28T14:26:10Z")

    monkeypatch.setattr(pull_watch, "sleep", edit)
    first = watch()
    assert first["status"] == "comments_updated"
    old, = first["comments"]
    assert old["body"] == "pending" and old["author"] == ("ci-bot" if github else "reviewer")
    assert old["url"].startswith(pull["url"] + "#")
    second = watch(old["version"])
    changed, = second["comments"]
    assert second["status"] == "comments_updated" and changed["body"] == "validation failed"
    assert changed["version"] != old["version"]
    assert capsys.readouterr().err == ""
    with pytest.raises(MDFError) as exc:
        watch(old["version"], head="c" * 40)
    assert exc.value.code == "pull_state_changed"
    assert exc.value.details["comments"] == [changed]
    assert exc.value.details["pull_request"]["head"] == pull["head"]


@pytest.mark.parametrize("state, expected", [("open", "ci_failed"), ("closed", "closed_without_merge")])
def test_github_comments_accompany_other_status_and_distinguish_edits(monkeypatch, tmp_path, state, expected):
    pull = {**MERGED, "state": state}
    raw = dict(number=1, head=dict(sha=pull["head"], ref=pull["source"]), created_at="2026-11-28T14:00:00Z")
    comment = dict(id=7, user=dict(login="reviewer"), body="please check this", html_url="https://forge.example/comment",
                   updated_at="2026-11-28T14:26:10Z")
    review = dict(id=7, user=comment["user"], body="review summary", html_url="https://forge.example/review",
                  submitted_at=comment["updated_at"], state="COMMENTED")

    class Forge:
        endpoint = "repos/team/project/pulls"
        github = True

        def api(self, path):
            if path == self.endpoint + "/1":
                return raw
            route = path.partition("?")[0]
            if route.endswith("/reviews"):
                return [review]
            if route.endswith("/comments"):
                return [comment]
            if route.endswith("/status"):
                return {"statuses": [dict(id=10, context="verify", state="failure")]}
            if route.endswith("/check-runs"):
                return {"check_runs": []}
            assert route.endswith("/actions/runs")
            return {"workflow_runs": []}

        def normalize(self, response):
            return pull

    monkeypatch.setattr(pull_watch, "lookup_pull", lambda *args, **kwargs: (pull, pull["target"]))
    first = pull_watch.watch(tmp_path, pull["source"], Forge(), [], False)
    assert first["status"] == expected
    versions = {c["version"] for c in first["comments"]}
    assert len(versions) == 3 and {c["kind"] for c in first["comments"]} == {"issue", "inline", "review"}
    review["body"] = "updated review summary"
    second = pull_watch.watch(tmp_path, pull["source"], Forge(), [], False, handled_comments=versions)
    assert second["status"] == expected
    edited, = second["comments"]
    assert edited["kind"] == "review" and edited["body"] == review["body"] and edited["version"] not in versions


def test_comments_are_delivered_when_ci_data_is_incomplete(monkeypatch, tmp_path):
    pull = {**MERGED, "state": "open"}

    class Forge:
        github = True
        endpoint = "repos/team/project/pulls"

        def api(self, path):
            if path.endswith("/pulls/1"):
                return {"number": 1}  # status 查询缺少 head 字段
            if "/issues/1/comments?" in path:
                return [dict(id=3, user=dict(login="human"), body="CI needs attention",
                             html_url="https://forge.example/#comment-3", updated_at="2026-11-28T14:26:10Z")]
            return []

        def normalize(self, raw):
            return pull

    monkeypatch.setattr(pull_watch, "lookup_pull", lambda *args, **kwargs: (pull, pull["target"]))
    result = pull_watch.watch(tmp_path, pull["source"], Forge(), [], False)
    assert result["status"] == "comments_updated" and result["status_error"]["code"] == "forge_invalid_response"
    comment, = result["comments"]
    with pytest.raises(MDFError) as exc:
        pull_status.pull_status(Forge(), 1, [], handled_comments=[comment["version"]])
    assert exc.value.code == "forge_invalid_response"


@pytest.mark.parametrize("kind, fields, timestamp", [
    ("issue", {"body": None, "updated_at": "updated"}, "updated"),
    ("inline", {"created_at": "created"}, "created"),
    ("note", {"author": None, "updated_at": None, "created_at": "created"}, "created"),
    ("note", {"author": {"username": "reviewer"}, "created_at": "created"}, "created"),
    ("note", {}, ""),
])
def test_comment_optional_fields_preserve_edit_detection(kind, fields, timestamp):
    github = kind != "note"
    pull = {**MERGED, "state": "closed", "url": "https://forge.example/p/1"}
    row = {"id": 1, "system": False, "html_url": pull["url"] + "#comment", **fields}
    endpoint = "repos/team/project/pulls" if github else "projects/7/merge_requests"
    path = {"issue": "repos/team/project/issues/1/comments", "inline": endpoint + "/1/comments", "note": endpoint + "/1/notes"}[kind]

    class Forge:
        def api(self, url):
            if url == endpoint + "/1":
                return pull
            return [row.copy()] if url.partition("?")[0] == path else []

        def normalize(self, raw):
            return raw

    forge = Forge()
    forge.github, forge.endpoint = github, endpoint
    comment, = pull_status.pull_status(forge, 1, [])["comments"]
    assert comment["kind"] == kind and comment["body"] == "" and comment["updated_at"] == timestamp
    assert comment["author"] == (fields.get("author") or {}).get("username")
    handled = [comment["version"]]
    assert pull_status.pull_status(forge, 1, [], handled_comments=handled)["comments"] == []
    row["body"] = "补充说明"
    edited, = pull_status.pull_status(forge, 1, [], handled_comments=handled)["comments"]
    assert edited["body"] == row["body"] and edited["version"] != comment["version"]


def test_pending_watch_resumes_original_deadline_and_requires_renew(tmp_path, monkeypatch):
    from mdf_core.lifecycle import pull_watch
    from mdf_core.foundation import waiting

    clock = [1000.0]
    state_path = tmp_path / "checkpoint.json"
    monkeypatch.setattr(waiting.time, "time", lambda: clock[0])
    pull = dict(MERGED, state="open")
    monkeypatch.setattr(pull_watch, "lookup_pull", lambda *a, **kw: (pull, pull["target"]))
    calls = []
    def snapshot(forge, number, origins, known, comments, head, verify):
        calls.append((number, head, set(known)))
        return {"pull_request": pull, "change_requests": [], "conflicts": False,
                "checks": [{"kind": "workflow", "id": 17, "conclusion": None}]}
    monkeypatch.setattr(pull_watch, "pull_status", snapshot)
    def interrupt(delay):
        clock[0] += delay
        raise KeyboardInterrupt
    monkeypatch.setattr(pull_watch, "sleep", interrupt)
    def watch(**kw):
        return pull_watch.watch(tmp_path, pull["source"], None, [], False,
                                timeout=300, checkpoint=state_path, **kw)
    with pytest.raises(KeyboardInterrupt):
        watch()
    clock[0] = 1299
    monkeypatch.setattr(pull_watch, "sleep", lambda delay: clock.__setitem__(0, clock[0] + delay))
    result = watch()
    assert result["status"] == "wait_timeout" and clock[0] == 1300
    assert calls[-1] == (pull["id"], pull["head"], {("workflow", None, 17)})
    count = len(calls)
    assert watch()["status"] == "wait_timeout" and len(calls) == count
    pull["state"] = "closed"
    assert watch(renew=True)["status"] == "closed_without_merge"

def test_watch_stops_after_three_consecutive_query_failures(tmp_path, monkeypatch):
    pull = dict(MERGED, state="open")
    monkeypatch.setattr(pull_watch, "lookup_pull", lambda *a, **kw: (pull, pull["target"]))
    delays = []
    monkeypatch.setattr(pull_watch, "sleep", delays.append)
    def unavailable(*args):
        raise MDFError("查询失败", code="forge_failed")
    monkeypatch.setattr(pull_watch, "pull_status", unavailable)
    result = pull_watch.watch(tmp_path, pull["source"], None, [], False)
    assert result["status"] == "query_failed" and delays == [15, 30]
    assert result["number"] == pull["id"] and result["error"] == "查询失败"


def test_prior_attempt_cannot_complete_resumed_watch(tmp_path, monkeypatch):
    pull = dict(MERGED)
    checkpoint = tmp_path / "watch.json"
    monkeypatch.setattr(pull_watch, "lookup_pull", lambda *a, **kw: (pull, pull["target"]))
    attempt = [2]
    def snapshot(*args):
        return {"pull_request": pull, "checks": [{"kind": "workflow", "id": 8, "attempt": attempt[0],
                "conclusion": "success" if attempt[0] == 1 else None}]}
    monkeypatch.setattr(pull_watch, "pull_status", snapshot)
    def interrupt(_):
        raise KeyboardInterrupt
    monkeypatch.setattr(pull_watch, "sleep", interrupt)
    with pytest.raises(KeyboardInterrupt):
        pull_watch.watch(tmp_path, pull["source"], None, [], False, checkpoint=checkpoint)
    attempt[0] = 1
    monkeypatch.setattr(pull_watch, "sleep", lambda delay: None)
    assert pull_watch.watch(tmp_path, pull["source"], None, [], False, checkpoint=checkpoint)["status"] == "query_failed"


def test_remaining_budget_reaches_git_and_platform_subprocesses(monkeypatch, tmp_path):
    from mdf_core.foundation import waiting
    from mdf_core.integrations.forge import Forge
    from mdf_core.workspace.merge_policy import git
    import subprocess
    def stalled(command, **kwargs):
        assert 0 < kwargs["timeout"] <= 2
        raise subprocess.TimeoutExpired(command, kwargs["timeout"])
    monkeypatch.setattr(subprocess, "run", stalled)
    forge = Forge(tmp_path, {"provider": "gitlab", "project": "test/project", "host": "git.example"})
    with waiting.until(waiting.time.time() + 2):
        with pytest.raises(waiting.WaitExpired):
            forge.get(1)
        with pytest.raises(waiting.WaitExpired):
            git(tmp_path, "fetch", "origin")


def test_comment_handoff_preserves_unused_budget_and_observed_run(tmp_path, monkeypatch):
    from mdf_core.foundation import waiting

    clock = [1000.0]
    monkeypatch.setattr(waiting.time, "time", lambda: clock[0])
    pull = dict(MERGED, state="open")
    monkeypatch.setattr(pull_watch, "lookup_pull", lambda *a, **kw: (pull, pull["target"]))
    calls = []
    run = {"kind": "workflow", "id": 19, "attempt": 2, "conclusion": None}
    def snapshot(forge, number, origins, known, comments, head, verify):
        calls.append((number, head, set(known), set(comments)))
        clock[0] += 2
        pending = [] if comments else [{"version": "v1"}]
        return {"pull_request": pull, "checks": [run], "comments": pending, "conflicts": False, "change_requests": []}
    monkeypatch.setattr(pull_watch, "pull_status", snapshot)
    delays = []
    def advance(delay):
        delays.append(delay)
        clock[0] += delay
    monkeypatch.setattr(pull_watch, "sleep", advance)
    def watch(**options):
        return pull_watch.watch(tmp_path, pull["source"], None, [], False, timeout=10,
                                checkpoint=tmp_path / "watch.json", **options)
    assert watch()["status"] == "comments_updated"
    clock[0] = 1200
    with pytest.raises(MDFError, match="仅可对已超时"):
        watch(renew=True)
    result = watch(handled_comments=["v1"])
    assert result["status"] == "wait_timeout" and result["deadline"] == 1208
    assert calls[-1] == (pull["id"], pull["head"], {("workflow", None, 19)}, {"v1"})
    assert result["associated_runs"][0]["attempt"] == 2
    assert delays == [6]


def test_confirmed_merge_at_deadline_is_reported(tmp_path, monkeypatch):
    from mdf_core.foundation import waiting

    clock = [1000]
    monkeypatch.setattr(waiting.time, "time", lambda: clock[0])
    monkeypatch.setattr(pull_watch, "lookup_pull", lambda *a, **kw: (MERGED, MERGED["target"]))
    def snapshot(*args):
        clock[0] += 1
        return {"pull_request": MERGED, "checks": []}
    monkeypatch.setattr(pull_watch, "pull_status", snapshot)
    monkeypatch.setattr(pull_watch, "git", lambda *args: None)
    monkeypatch.setattr(pull_watch, "verified_merge", lambda *args: None)
    assert pull_watch.watch(tmp_path, MERGED["source"], None, [], False, timeout=2)["status"] == "merged"
