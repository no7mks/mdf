"""项目侧 CI 示例：独立 CLI reviewers、owner 裁定与完整报告落盘。"""
import argparse
import json
import os
import subprocess
import sys
from pathlib import Path
from tempfile import TemporaryDirectory

MDF = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(MDF / 'scripts'))

from mdf_core.foundation.errors import MDFError  # noqa: E402
from mdf_core.reviewing.reviewer_cli import Backend, invoke, read_json, require_codex  # noqa: E402
from mdf_core.reviewing.context import context
from mdf_core.reviewing.report import IDENTITY, validate, history, empty_boundary, schema, receipts, validate_slot
from mdf_core.reviewing.packet_files import validate_page
from mdf_core.reviewing.schema import check
from mdf_core.reviewing.boundaries import obligations, pages
from mdf_core.reviewing.capacity import enforce, serialized, MAX_OWNER_BYTES, MAX_BOUNDARY_BYTES, MAX_PACKET_BYTES
from mdf_core.reviewing.local_context import shard_packet, write
from mdf_core.reviewing.scope import GIT_OPTIONS, DIFF
from mdf_core.workspace.merge_policy import git, sha  # noqa: E402
from mdf_core.workspace.workflow_switch import SWITCH_BRANCH, valid_switch_source  # noqa: E402
from mdf_core.workspace.contract_switch import CONTRACT_BRANCH, valid_contract_source  # noqa: E402


from mdf_core.reviewing import dispatch, packet_files


def snapshot(repo):
    return [sha(repo, 'HEAD'), git(repo, *GIT_OPTIONS, 'status', '--porcelain', '-z', '--untracked-files=all').stdout,
            git(repo, *GIT_OPTIONS, *DIFF, 'HEAD', '--binary').stdout,
            git(repo, *GIT_OPTIONS, *DIFF, '--cached', '--binary').stdout]


def owner_input(ctx, found, reopened, reviewers, boundary):
    plan = ctx['review_plan']
    summary = {key: plan[key] for key in ('mode', 'effective_strategy', 'plan_sha256', 'size', 'round_number')}
    summary['slots'] = [{k: slot[k] for k in ('slot_id', 'shard_id', 'paths', 'shard_digest')} for slot in plan['slots']]
    incomplete = ctx['incomplete'] + [x for row in [*reviewers, boundary] for x in row['incomplete']]
    incomplete.extend(item['reason'] for row in reviewers for item in row['unreviewed'])
    return dict(context={k: ctx[k] for k in IDENTITY}, review_plan=summary, incomplete=incomplete,
                findings=list(found.values()), reopened=sorted(reopened))


def run(args):
    repo, output = Path(args.repo).resolve(), Path(args.output_dir).resolve()
    if output == repo or repo in output.parents:
        raise MDFError('output-dir 必须位于 checkout 外，避免污染审查对象', code='invalid_arguments')
    output.mkdir(parents=True, exist_ok=True)
    require_codex(args.backend)
    if args.source == SWITCH_BRANCH:
        base, head = sha(repo, args.policy_ref), sha(repo, args.head)
        target = args.target
        original = snapshot(repo)
        if (not target or original[0] != head or original[1] or original[2]
                or not valid_switch_source(repo, base, head, target)):
            raise MDFError('切换 PR/MR 须从目标 tip 出发，且只含 workflow 配置与托管规则更新',
                           code='invalid_workflow_switch')
        proof = {'source': args.source, 'target': target, 'base': base, 'head': head, 'decision': 'pass'}
        (output / 'workflow-switch.json').write_text(json.dumps(proof, ensure_ascii=False, indent=2) + '\n')
        return 0
    if args.source == CONTRACT_BRANCH:
        base, head = sha(repo, args.policy_ref), sha(repo, args.head)
        target = args.target
        original = snapshot(repo)
        if (not target or original[0] != head or original[1] or original[2]
                or not valid_contract_source(repo, base, head, target)):
            raise MDFError('契约切换 PR/MR 须从目标 tip 出发，且只改 schema_version 一行',
                           code='invalid_contract_switch')
        proof = {'source': args.source, 'target': target, 'base': base, 'head': head, 'decision': 'pass'}
        (output / 'contract-switch.json').write_text(json.dumps(proof, ensure_ascii=False, indent=2) + '\n')
        return 0
    from mdf_core.workspace.changelog_sync import sync_version
    from mdf_core.inspection.fast_lane import is_entry_upgrade
    entry = is_entry_upgrade(args.source)
    if entry or sync_version(args.source or ''):
        from mdf_core.workspace.pm import require_pm_diff
        from mdf_core.workspace.workflow_policy import is_github_flow, trunk_branch
        if not args.head or not args.policy_ref:
            raise MDFError('同步记录 CI 需要固定 head 和 policy-ref', code='invalid_arguments')
        base, head = sha(repo, args.policy_ref), sha(repo, args.head)
        original = snapshot(repo)
        if (not is_github_flow(repo, base)
                or args.target != trunk_branch(repo, base) or original[0] != head or any(original[1:])):
            raise MDFError('同步记录 CI 需要固定干净 checkout 与正确的 trunk policy', code='invalid_review_context')
        require_pm_diff(repo, base, head, args.source)
        if snapshot(repo) != original:
            raise MDFError('同步记录审查期间 checkout 已变化', code='reviewer_modified_checkout')
        proof = {'source': args.source, 'target': args.target, 'base': base, 'head': head, 'decision': 'pass'}
        proof_file = 'entry-upgrade.json' if entry else 'changelog-sync.json'
        (output / proof_file).write_text(json.dumps(proof, ensure_ascii=False, indent=2) + '\n')
        return 0
    from mdf_core.inspection.fast_lane import classify, ordinary_source, valid_code_target
    if args.source and ordinary_source(args.source) and args.head and args.policy_ref:
        result = classify(repo, args.policy_ref, args.head, source=args.source)
        if result["tier"] == "code":
            from mdf_core.reviewing.light_context import light_context, review
            if (not valid_code_target(repo, result["policy_ref"], result["head"], args.target)
                    or snapshot(repo) != [result["head"], "", "", ""]):
                raise MDFError("轻审须绑定干净候选 checkout 与目标分支", code="invalid_review_context")
            from mdf_core.lifecycle.fast_lane_flow import closeout_check
            closeout_check(repo, result)
            report = review(repo, light_context(repo, result), args.backend, output, invoke)
            return 0 if report["decision"] == "pass" else 1
    prior_path = getattr(args, 'previous_report', None)
    previous = read_json(Path(prior_path)) if prior_path else None
    ctx = context(repo, args.source, args.head, args.policy_ref, getattr(args, 'review_base', None), previous)
    if sha(repo, 'HEAD') != ctx['review_head']:
        raise MDFError('CI checkout 必须固定在 review_head', code='review_head_changed')
    original = snapshot(repo)
    if original[1] or original[2]:
        raise MDFError('CI checkout 必须干净，不能审查未包含于 review_head 的改动', code='dirty_review_checkout')
    original_context = ctx
    ctx = dict(ctx)
    def call(part, body, prompt, name, limit):
        dispatch.budget(body, limit, 0)
        if snapshot(repo) != original:
            raise MDFError("派发前快照漂移", code="reviewer_modified_checkout")
        packet_files.index_files(index_dir, ctx)
        path = output / (part + '.schema.json')
        path.write_text(json.dumps(schema(part=part), ensure_ascii=False))
        result = invoke(repo, args.backend, prompt, body, path, output / name)
        if snapshot(repo) != original:
            raise MDFError('审查越过只读边界；保留现场和报告', code='reviewer_modified_checkout')
        packet_files.index_files(index_dir, ctx)
        check(result, schema(part=part))
        return result

    reviewers = []
    plan = ctx['review_plan']
    index_dir = output / 'indexes'
    prepared = [(slot, shard_packet(repo, ctx, slot)) for slot in plan['slots']]
    prompts = []
    for slot, packet in prepared:
        prompt = dispatch.reviewer(slot['slot_id'], plan['round_number'], index_dir=index_dir if 'item_pages' in packet else None)
        dispatch.budget(packet, MAX_PACKET_BYTES, 0)
        prompts.append(prompt)
    if index_dir.exists() or index_dir.is_symlink():
        packet_files.index_files(index_dir, ctx)
    elif packet_files.indexes(ctx):
        with TemporaryDirectory(dir=output) as directory:
            pending = Path(directory)
            packet_files.index_files(pending, ctx, create=True)
            pending.replace(index_dir)
    write(output / 'context.json', original_context)
    for (slot, packet), prompt in zip(prepared, prompts):
        key = slot['slot_id']
        row = call('reviewer', packet, prompt, 'reviewer-' + key[1:], MAX_PACKET_BYTES)
        validate_slot(ctx, slot, row)
        reviewers.append(row)
    boundary = empty_boundary(ctx)
    if not any(r['incomplete'] or r['unreviewed'] for r in reviewers):
        batches = pages(ctx, reviewers)
        number = 1
        for i, page in enumerate(batches):
            prompt = dispatch.boundary(page, number, index_dir=index_dir)
            row = call('boundary_review', page, prompt, f'boundary-{i+1}', MAX_BOUNDARY_BYTES)
            number = validate_page(ctx, row, page, number)
            boundary['executed'] = True
            boundary['independence_degraded'] |= row['independence_degraded']
            for key in ('checks', 'findings', 'previous_findings', 'incomplete'):
                boundary[key].extend(row[key])
    elif obligations(plan, reviewers) or plan['assigned_previous_findings']['boundary']:
        raise MDFError('2A 尚未完成，不能启动边界审查', code='incomplete_review')
    found, reopened = receipts(ctx, reviewers, boundary)
    owner = owner_input(ctx, found, reopened, reviewers, boundary)
    if serialized(owner) > MAX_OWNER_BYTES:
        decision = dict(decision='needs-review', incomplete=['Owner 载荷超限，需人工裁定'],
                        adjudications=[dict(id=k, decision='needs-review', reason='超出裁定预算',
                                            evidence=[f["path"] + " " + f["object_id"]], needs_reproduction=True) for k, f in found.items()])
    else:
        prompt = dispatch.OWNER
        decision = call('owner_adjudication', owner, prompt, 'owner', MAX_OWNER_BYTES)
    report = {key: ctx[key] for key in IDENTITY}
    report.update(schema_version=3, reviewers=reviewers, boundary_review=boundary, history=history(ctx), **decision)
    (output / 'report.json').write_text(json.dumps(report, ensure_ascii=False) + '\n')
    checked = validate({k: v for k, v in ctx.items() if k != "item_indexes"}, report)
    (output / 'checked.json').write_text(json.dumps(checked, ensure_ascii=False, indent=2) + '\n')
    # 非 pass 仍保留报告，退出非零由项目 CI 决定后续动作。
    return 0 if checked['decision'] == 'pass' else 1


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ('repo', 'output-dir'):
        parser.add_argument('--' + name, required=True)
    for name in ('head', 'policy-ref'):
        parser.add_argument('--' + name)
    parser.add_argument('--source')
    parser.add_argument('--target')
    parser.add_argument('--backend', action=Backend, required=True)
    parser.add_argument('--review-base', default=os.environ.get('MDF_REVIEW_BASE') or None)
    parser.add_argument('--previous-report', default=os.environ.get('MDF_PREVIOUS_REPORT') or None)
    args = parser.parse_args()
    try:
        return run(args)
    except (MDFError, OSError, KeyError, TypeError) as exc:
        print(str(exc), file=sys.stderr)
        try:
            output = Path(args.output_dir).resolve()
            repo = Path(args.repo).resolve()
            if output.is_dir() and not output.is_relative_to(repo):
                error = dict(decision='error', reason=str(exc))
                if isinstance(exc, MDFError):
                    error['code'] = exc.code
                write(output / 'error.json', error)
        except (OSError, MDFError) as failure:
            print(str(failure), file=sys.stderr)
        return 1


if __name__ == '__main__':
    raise SystemExit(main())
