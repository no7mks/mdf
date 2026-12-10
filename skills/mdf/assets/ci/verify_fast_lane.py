"""独立测试 job 在固定候选执行 Tier 1 module 验证。"""
import argparse
import sys
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[2] / "scripts"))

from mdf_core.foundation.errors import MDFError
from mdf_core.inspection.fast_lane import classify
from mdf_core.lifecycle.fast_lane_flow import receipt_slug, verification
from mdf_core.workspace.gitutil import ensure_clean, repo_path
from mdf_core.workspace.merge_policy import sha
from mdf_core.workspace.workflow_policy import integration_branch


def run(repo, source, target, head, policy):
    ensure_clean(repo)
    if not source or sha(repo, "HEAD") != sha(repo, head):
        raise MDFError("测试 checkout 必须固定在候选 head", code="invalid_review_context")
    result = classify(repo, policy, head, source=source)
    if result["tier"] == "code":
        if target != integration_branch(repo, result["policy_ref"]):
            raise MDFError("候选的目标与集成策略不符", code="invalid_review_context")
        verification(repo, result, receipt_slug(source), source=source)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    for key in ("repo", "source", "target", "head", "policy-ref"):
        parser.add_argument("--" + key, required=True)
    args = parser.parse_args()
    try:
        run(repo_path(args.repo), args.source, args.target, args.head, args.policy_ref)
    except MDFError as exc:
        sys.exit(str(exc))
