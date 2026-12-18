"""并行 PR 的 IG 证据、CI 归属与分支边界。"""
import json

import pytest

from mdf_core.foundation.errors import MDFError
from mdf_core.lifecycle import parallel_pull
from support_gate import Gate


@pytest.fixture
def evidence(tmp_path, monkeypatch):
    audit = dict(pull_id=1, source="adhoc/demo", target="develop", T="a"*40, S="b"*40, M="c"*40, tree_m="e"*40)
    gate = Gate(tmp_path, audit["source"], audit["T"], audit["S"], audit["M"], audit["tree_m"])
    monkeypatch.setattr(parallel_pull, "check_anchor", lambda *_: None)
    monkeypatch.setattr(parallel_pull, "ordinary_adhoc", lambda *_: True)

    def verify(*origins):
        parallel = parallel_pull.ParallelPull(gate, origins=origins)
        parallel.verify(tmp_path, gate.get(1), audit)
        return parallel.snapshot["checks"]

    return gate, verify


@pytest.mark.parametrize("field, value", [
    ("creator", dict(login="other", type="Bot")), ("creator", dict(login="integration-gate[bot]", type="User")),
    ("state", "pending"), ("state", "failure"), ("state", "error"),
    ("target_url", "https://github.com/team/project/pull/2#issuecomment-100"),
    ("target_url", "https://github.com/team/else/pull/1#issuecomment-100"),
    ("target_url", "https://other/team/project/pull/1#issuecomment-100"),
    ("target_url", "https://github.com/team/project/pull/1#issuecomment-100?x"),
])
def test_latest_status_across_pages(evidence, field, value):
    gate, verify = evidence
    row = gate.statuses[0]
    gate.statuses = [dict(row, id=i) for i in range(1, 101)] + [dict(row, id=101, **{field: value})]
    with pytest.raises(MDFError) as caught:
        verify()
    assert any("/statuses?" in path and "page=2" in path for path in gate.calls)
    assert caught.value.code == {"creator": "untrusted_status_creator", "target_url": "invalid_comment_url"}.get(
        field, "ci_pending" if value == "pending" else "ci_failed")


@pytest.mark.parametrize("field, value", [
    ("id", 2), ("user", {}), ("performed_via_github_app", {}), ("issue_url", "https://api.github.com/repos/team/project/issues/2"),
    ("html_url", "https://github.com/team/project/pull/1#issuecomment-101"),
    ("updated_at", "2026-11-14T00:00:01Z"), ("created_at", "2026-11-14T00:00:01Z"), ("node_id", None),
])
def test_wrong_comment(evidence, field, value):
    gate, verify = evidence
    gate.comment[field] = value
    with pytest.raises(MDFError):
        verify()


@pytest.mark.parametrize("change", ["editor", "lastEditedAt", "body", "id", "databaseId", "url", "errors", "missing", "failure"])
def test_graphql_integrity(evidence, change):
    gate, verify = evidence
    api = gate.api

    def changed(path, *args):
        response = api(path, *args)
        if path == "graphql":
            if change == "failure":
                raise MDFError("权限不足", code="forge_failed")
            if change == "errors":
                response["errors"] = [{"message": "partial"}]
            elif change == "missing":
                del response["data"]["node"]["editor"]
            else:
                response["data"]["node"][change] = "changed"
        return response

    gate.api = changed
    with pytest.raises(MDFError) as caught:
        verify()
    assert caught.value.code == ("comment_edited" if change in ("editor", "lastEditedAt") else "comment_integrity_unverified")


@pytest.mark.parametrize("old,new", [
    ("a"*40 + "`\n\n|", "d"*40 + "`\n\n|"), ("b"*40, "f"*40), ("e"*40, "f"*40),
    ("**PR:** #1", "**PR:** #10"), ("ID 99", "ID 98"), ("team/project", "team/else"),
    ("**PR:** #1", "**PR:** #1\n**PR:** #1"), ("success", "failure"), ("**Run:**", "**Other:**"),
    ("ig-candidate-tree:v1", "ig-candidate-tree:v2"), ("## Integration", "<!-- ig-candidate-tree:v1:" + "d"*40 + " -->\n## Integration"),
])
def test_comment_binding(evidence, old, new):
    gate, verify = evidence
    assert old in gate.comment["body"]
    gate.comment["body"] = gate.comment["body"].replace(old, new)
    with pytest.raises(MDFError):
        verify()


@pytest.mark.parametrize("field,value", [
    ("repository", dict(id=12, full_name="team/project")), ("head_sha", "d"*40), ("event", "push"),
    ("actor", dict(login="human")), ("path", "other"), ("head_branch", "other"),
])
def test_wrong_dispatch(evidence, field, value):
    gate, verify = evidence
    gate.run[field] = value
    with pytest.raises(MDFError) as caught:
        verify()
    assert caught.value.code == "dispatch_identity_mismatch"


@pytest.mark.parametrize("status,conclusion,code", [
    ("in_progress", None, "ci_pending"), ("completed", "failure", "ci_failed"), ("completed", "success", "dispatch_attempt_stale"),
])
def test_stale_attempt(evidence, status, conclusion, code):
    gate, verify = evidence
    gate.run.update(run_attempt=2, status=status, conclusion=conclusion)
    with pytest.raises(MDFError) as caught:
        verify()
    assert caught.value.code == code


@pytest.mark.parametrize("case,code", [
    ("missing", "invalid_command_jobs"), ("duplicate", "invalid_command_jobs"), ("job", "ci_failed"), ("step", "ci_failed"),
    ("pending", "ci_pending"), ("audit", "ci_failed"), ("extra_skip", "ci_failed"), ("push", "ci_failed"),
    ("check", "ci_failed"), ("status", "ci_failed"), ("origin", "ci_failed"),
])
def test_all_effective_checks(evidence, case, code):
    gate, verify = evidence
    jobs = gate.jobs[10]
    if case == "missing":
        del jobs[0]
    elif case == "duplicate":
        jobs.append(jobs[0])
    elif case == "job":
        jobs[0]["conclusion"] = "skipped"
    elif case == "step":
        jobs[0]["steps"][0]["conclusion"] = "timed_out"
    elif case == "pending":
        jobs[0].update(status="in_progress", conclusion=None)
    elif case == "audit":
        jobs[1]["conclusion"] = "cancelled"
    elif case == "extra_skip":
        gate.jobs[12][1]["name"] = "other"
    elif case == "push":
        gate.push["conclusion"] = "failure"
    elif case == "check":
        gate.checks[0]["app"] = dict(slug="other")
    elif case == "status":
        gate.statuses.append(dict(gate.statuses[0], id=8, context="other", state="failure"))
    with pytest.raises(MDFError) as caught:
        verify(*([13] if case == "origin" else []))
    assert caught.value.code == code


@pytest.mark.parametrize("fields", [
    {"actor": {}}, {"event": "push"}, {"path": "other"}, {"head_branch": "other"},
    {"created_at": "2026-11-13T23:59:59Z"}, {"pull_requests": [dict(number=1, head=dict(sha="b"*40))]},
])
def test_ambiguous_dispatch_is_kept(evidence, fields):
    gate, verify = evidence
    gate.other.update(fields)
    with pytest.raises(MDFError) as caught:
        verify()
    assert caught.value.code == "ci_failed"


@pytest.mark.parametrize("conclusion", ["failure", "cancelled", None])
def test_other_dispatch_and_suite_ignored(evidence, conclusion):
    gate, verify = evidence
    gate.other.update(conclusion=conclusion, status="completed" if conclusion else "in_progress")
    assert {row["id"] for row in verify() if row["kind"] == "workflow"} == {10, 11, 12}


@pytest.mark.parametrize("source", [
    "master", "main", "planning", "develop", "prod", "live", "staging", "codex/sync/x", "codex/backmerge/x",
    "fast/x", "fast/not/valid", "feature/x", "bugfix/x", "release/1.2.3", "hotfix/1.2.3", "pm/x", "support/x", "scratch",
])
def test_scope_excludes_trunks_and_non_adhoc(tmp_path, monkeypatch, source):
    monkeypatch.setattr(parallel_pull, "permanent_trunks", lambda repo, ref=None: ("prod" if ref else "live",))
    monkeypatch.setattr(parallel_pull, "eligible_source", lambda *_: source == "scratch")
    if source == "fast/x":
        from mdf_test_support import git
        git(tmp_path, "init")
        git(tmp_path, "commit", "--allow-empty", "-m", "test: 建立基线")
    assert not parallel_pull.ordinary_adhoc(tmp_path, source, "staging", "base", "HEAD")


def test_third_party_status_contexts_remain_distinct(evidence):
    gate, verify = evidence
    gate.statuses.extend([dict(gate.statuses[0], id=8, context="CI", state="failure"),
                          dict(gate.statuses[0], id=9, context="ci", state="success")])
    with pytest.raises(MDFError) as caught:
        verify()
    assert caught.value.code == "ci_failed"


def test_case_variant_cannot_restore_older_ig_success(evidence):
    gate, verify = evidence
    gate.statuses.append(dict(gate.statuses[0], id=8, context="Integration-Gate/Verified-Merge", state="failure"))
    with pytest.raises(MDFError) as caught:
        verify()
    assert caught.value.code == "untrusted_status_creator"


@pytest.mark.parametrize("source", ["qa/feature/demo", "dev/2/bugfix/demo"])
def test_role_is_out_of_scope(tmp_path, monkeypatch, source):
    monkeypatch.setattr(parallel_pull, "permanent_trunks", lambda *_: ("master",))
    assert not parallel_pull.ordinary_adhoc(tmp_path, source, "develop", "base", "head")


@pytest.mark.parametrize("attempt", [
    {"target": "develop"}, {"target_head": "b"*40}, {"review_snapshot": {"head": "a"*40}}, {"review_bound": True},
    {"merge_input": {"before": "a"*40, "other": "b"*40}},
])
def test_unfinished_integration_needs_acceptance(tmp_path, monkeypatch, attempt):
    from mdf_core.lifecycle import pull_finish, consolidation, target_integration
    head = "a"*40
    monkeypatch.setattr(parallel_pull, "local_head", lambda *_: head)
    monkeypatch.setattr(parallel_pull, "sibling_worktree", lambda *_: tmp_path / "missing")
    monkeypatch.setattr(parallel_pull, "worktree_map", lambda *_: {})
    monkeypatch.setattr(pull_finish, "retained_owner", lambda *_, **kw: None)
    monkeypatch.setattr(consolidation, "record_path", lambda *_: tmp_path / "missing")
    receipt = tmp_path / "attempt.json"
    monkeypatch.setattr(target_integration, "state_path", lambda *_: receipt)
    receipt.write_text(json.dumps({"base": head}))
    parallel_pull.check_anchor(tmp_path, "adhoc/demo", head)
    receipt.write_text(json.dumps({"base": head, **attempt}))
    with pytest.raises(MDFError) as caught:
        parallel_pull.check_anchor(tmp_path, "adhoc/demo", head)
    assert caught.value.code == "pull_state_changed"
    receipt.write_text(json.dumps({"base": head, **attempt, "accepted_head": head}))
    parallel_pull.check_anchor(tmp_path, "adhoc/demo", head)


def test_wrong_expected_head_does_not_start_verification(evidence):
    from mdf_core.integrations.pull_status import pull_status
    gate, _ = evidence
    result = pull_status(gate, 1, [], expected_head="0"*40, verify=lambda *_: pytest.fail("先核对 head"))
    assert result["comments"] and "checks" not in result


@pytest.mark.parametrize("code", ["forge_failed", "forge_invalid_response", "command_failed"])
def test_audited_failures_keep_retry_budget(tmp_path, monkeypatch, code):
    from mdf_core.lifecycle import pull_watch
    gate = Gate(tmp_path, "adhoc/demo", "a"*40, "b"*40, "c"*40, "d"*40)
    monkeypatch.setattr(pull_watch, "lookup_pull", lambda *a, **kw: (gate.get(1), "develop"))
    delays = []
    monkeypatch.setattr(pull_watch, "sleep", delays.append)

    def unavailable(*args):
        raise MDFError("查询失败", code=code, details={"tree_m": "d"*40})

    monkeypatch.setattr(pull_watch, "pull_status", unavailable)
    result = pull_watch.watch(tmp_path, "adhoc/demo", gate, [], False)
    assert result["status"] == "query_failed" and delays == [15, 30]
    assert result["last"]["details"]["tree_m"] == "d"*40
