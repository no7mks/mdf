"""离线 IG App 评论、dispatch 与合并后 GitHub API。"""
from urllib.parse import parse_qs, urlsplit

from mdf_core.integrations.forge import Forge


class Gate(Forge):
    def __init__(self, repo, source, base, head, merge, tree):
        super().__init__(repo, {"host": "github.com", "project": "team/project", "provider": "github"})
        self.calls = []
        self.repository = dict(id=99, full_name="team/project")
        self.bot = dict(login="integration-gate[bot]", type="Bot")
        self.time = "2026-11-14T00:00:00Z"
        self.raw = dict(number=1, merged=True, state="closed", html_url="https://github.com/team/project/pull/1",
                        merged_at=self.time, created_at=self.time, merged_by=self.bot, merge_commit_sha=merge,
                        head=dict(ref=source, sha=head, repo=self.repository), base=dict(ref="develop", sha="d" * 40, repo=self.repository))
        url = self.raw["html_url"] + "#issuecomment-100"
        self.statuses = [dict(id=7, context="integration-gate/verified-merge", state="success",
                              creator=self.bot, created_at=self.time, target_url=url)]
        self.comment = dict(id=100, node_id="IC_100", user=self.bot, performed_via_github_app=dict(slug="integration-gate"),
                            html_url=url, issue_url="https://api.github.com/repos/team/project/issues/1",
                            created_at=self.time, updated_at=self.time, body=f"""<!-- ig-result:v1:{'a' * 64} -->
<!-- ig-candidate-tree:v1:{tree} -->
## Integration Gate command results

**Conclusion:** `success`

**Repository:** `team/project` (ID 99)
**Run:** `10` · **Attempt:** `1`
**PR:** #1
**H:** `{head}` · **B:** `{base}`

| Required job | Status | Reason | Native log |
| --- | --- | --- | --- |
| `lint` | `success` | `passed` | Unavailable |
""")
        self.graph = {}
        self.run = dict(id=10, repository=self.repository, event="workflow_dispatch", head_sha=base, head_branch="develop",
                        actor=self.bot, path=".github/workflows/integration-gate-checks.yml", status="completed", conclusion="success",
                        run_attempt=1, check_suite_id=10, created_at=self.time, pull_requests=[])
        self.entry = dict(self.run, id=11, check_suite_id=11, event="pull_request_target", head_sha=head, pull_requests=[self.raw])
        self.push = dict(self.run, id=12, check_suite_id=12, head_sha=merge, event="push")
        self.other = dict(self.run, id=13, check_suite_id=13, head_sha=merge, conclusion="failure")
        self.runs = [self.entry, self.push, self.other]
        success = dict(id=1, name="ig-entry", status="completed", conclusion="success", steps=[])
        skip = dict(success, id=2, name="Integration Gate", conclusion="skipped")
        self.jobs = {
            10: [dict(success, name="Integration Gate / lint", steps=[
                dict(number=1, name="optional", status="completed", conclusion="skipped")]), dict(success, id=3, name="fact-audit")],
            11: [success, skip], 12: [success.copy(), skip.copy()], 13: [dict(success, conclusion="failure")],
        }
        self.checks = [dict(id=80, app=dict(slug="github-actions"), check_suite=dict(id=13), status="completed", conclusion="failure")]

    def api(self, endpoint, method="GET", body=None):
        self.calls.append(endpoint)
        if endpoint == "graphql":
            assert method == "POST" and body["variables"] == {"id": "IC_100"}
            node = dict(id="IC_100", databaseId=100, url=self.comment["html_url"], body=self.comment["body"],
                        lastEditedAt=None, editor=None)
            return {"data": {"node": {**node, **self.graph}}}
        assert method == "GET"
        url = urlsplit(endpoint)
        path = url.path.removeprefix("repos/team/project/")
        query = parse_qs(url.query)
        if path == "pulls/1":
            return self.raw
        if path == "issues/comments/100":
            return self.comment
        if path == "issues/1/comments":
            return [self.comment]
        if path.endswith(("/comments", "/reviews")):
            return []
        if path.endswith("/statuses"):
            assert path == f"commits/{self.raw['merge_commit_sha']}/statuses"
            start = (int(query["page"][0]) - 1) * 100
            return self.statuses[start:start+100]
        if path.endswith("/status"):
            assert path == f"commits/{self.raw['head']['sha']}/status"
            return {"statuses": []}
        if path.endswith("/check-runs"):
            return {"check_runs": self.checks if self.raw["merge_commit_sha"] in path else []}
        if path == "actions/runs":
            return {"workflow_runs": [run for run in self.runs if query.get("head_sha") == [run["head_sha"]]]}
        if path.endswith("/jobs"):
            return {"jobs": self.jobs[int(path.split("/")[2])]}
        if path.startswith("actions/runs/"):
            return next(item for item in [self.run, *self.runs] if item["id"] == int(path.split("/")[-1]))
        raise AssertionError(endpoint)
