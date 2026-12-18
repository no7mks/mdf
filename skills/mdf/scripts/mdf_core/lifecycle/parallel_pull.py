"""未合回 target 的普通 adhoc PR，只读核对本地锚点、IG 候选与关联 CI。"""
from dataclasses import dataclass
import re

from mdf_core.foundation.errors import MDFError
from mdf_core.inspection.fast_lane import eligible_source, ordinary_source
from mdf_core.integrations import integration_gate as gate
from mdf_core.integrations.forge import Forge
from mdf_core.integrations.pull_status import check_failures, github_status, pages
from mdf_core.lifecycle.adhoc_context import require_source
from mdf_core.lifecycle.delivery_state import read_json
from mdf_core.workspace.gitutil import branch_details, git_is_clean, sibling_worktree, worktree_map
from mdf_core.workspace.merge_policy import ancestor, git, local_head, sha
from mdf_core.workspace.workflow_policy import permanent_trunks


def ordinary_adhoc(repo, source, target, base, head):
    trunks = permanent_trunks(repo, base)
    if source in {"master", "main", "develop", "planning", target, *trunks, *permanent_trunks(repo)} or source.startswith("codex/"):
        return False
    if branch_details(source, trunk=trunks[0], repo=repo, ref=head)["kind"] != "adhoc":
        return False
    try:
        require_source(repo, source)
    except MDFError as exc:
        if exc.code != "stage_branch":
            raise
        return False
    ordinary = ordinary_source(source)
    if source.startswith("fast/") and not ordinary:
        return False
    return not (ordinary and eligible_source(repo, source, head, base))


def check_anchor(repo, source, head, explicit_head=None):
    from mdf_core.lifecycle.consolidation import record_path
    from mdf_core.lifecycle.pull_finish import retained_owner, remote_source_head
    from mdf_core.lifecycle.target_integration import state_path

    local = local_head(repo, source)
    work = sibling_worktree(repo, source)
    owner = worktree_map(repo).get(source)
    detached = retained_owner(repo, source, head, work=work)
    if (local not in (None, head) or explicit_head not in (None, head)
            or (work.exists() and owner != work and not detached)
            or any(sha(path, "HEAD") != head or not git_is_clean(path) for path in (owner, detached) if path)):
        raise MDFError("本地 source 或 worktree 与已合并 head 不一致或不干净", code="pull_state_changed")
    if not local and not detached and not explicit_head:
        missing = remote_source_head(repo, source) is None
        reason = "远端与本地分支均已不存在" if missing else "保留远端分支"
        raise MDFError(f"缺少本地 source 锚点，{reason}，未执行清理", code="missing_source_anchor")
    consolidated = record_path(repo, source)
    if consolidated.exists():
        receipt = read_json(consolidated)
        old = receipt.get("head")
        if (receipt.get("pending") or not isinstance(old, str) or not re.fullmatch("[0-9a-f]{40}", old)
                or not ancestor(repo, old, head) or sha(repo, old) != old
                or git(repo, "diff", "--quiet", old, head, check=False).returncode):
            raise MDFError("consolidate 回执未完成或与 source 不一致", code="pull_state_changed")
    integration = state_path(repo, source)
    if integration.exists():
        receipt = read_json(integration)
        # consolidate 仅写 base。开始合流后先记录 target，完成时才写 accepted_head。
        started = {"target", "target_head", "merge_input", "review_snapshot", "review_bound"} & receipt.keys()
        if receipt.get("pending") or (started and "accepted_head" not in receipt) or receipt.get("accepted_head", head) != head:
            raise MDFError("增量验收回执与 source 不一致", code="pull_state_changed")


def diagnosis(exc, audit):
    return MDFError(str(exc), code=exc.code, details={
        **audit, "reason": exc.code, "cause": exc.details,
        "guidance": "保留现场；人工核验合并、CI 与分支归属后再手工清理。禁止向已合入 source 追加提交或改写 M。",
    })


@dataclass
class ParallelPull:
    forge: Forge
    raw: dict | None = None
    explicit_head: str | None = None
    origins: tuple = ()
    known: tuple = ()
    snapshot: dict | None = None

    def verify(self, repo, pull, audit):
        source, target, head = audit["source"], audit["target"], audit["S"]
        if not ordinary_adhoc(repo, source, target, audit["T"], head) or not self.forge.github:
            raise MDFError("实际 PR merge 的 target 未先合回工作分支并验收", code="target_not_integrated")
        check_anchor(repo, source, head, self.explicit_head)
        endpoint = f"{self.forge.endpoint}/{pull['id']}"
        raw = self.raw if self.raw is not None else self.forge.api(endpoint)
        if self.forge.normalize(raw) != pull:
            raise MDFError("PR 身份已变化", code="pull_state_changed")
        project = self.forge.endpoint.removesuffix("/pulls")
        statuses = pages(self.forge, f"{project}/commits/{audit['M']}/statuses")
        candidate = gate.candidate(self.forge, raw, audit, statuses)
        status = github_status(self.forge, endpoint, raw, self.origins, self.known, [], candidate=candidate)
        failures = check_failures(status["checks"])
        if failures:
            raise MDFError("候选或关联 CI 未通过", code="ci_failed", details=failures)
        # watcher 需把 pending run 与 attempt 留在原有等待记录中，防下一次快照漏查或回退。
        if self.raw is None and any(item["conclusion"] is None for item in status["checks"]):
            raise MDFError("等待关联 CI 完成", code="ci_pending")
        check_anchor(repo, source, head, self.explicit_head)
        self.snapshot = {**status, "result_comment": candidate["comment"], "candidate": audit}
