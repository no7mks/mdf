"""项目侧 CI 示例：独立 CLI reviewers、owner 裁定与完整报告落盘。"""
import argparse
import json
import os
import subprocess
import sys
from pathlib import Path

MDF = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(MDF / 'scripts'))

from mdf_core.foundation.errors import MDFError  # noqa: E402
from mdf_core.lifecycle.delivery_state import read_json  # noqa: E402
from mdf_core.reviewing.context import context
from mdf_core.reviewing.report import IDENTITY, validate, history, empty_boundary, schema, receipts, validate_slot
from mdf_core.reviewing.packet_files import validate_page
from mdf_core.reviewing.schema import check
from mdf_core.reviewing.boundaries import obligations, pages
from mdf_core.reviewing.capacity import enforce, serialized, MAX_OWNER_BYTES, MAX_BOUNDARY_BYTES, MAX_PACKET_BYTES
from mdf_core.reviewing.local_context import shard_packet
from mdf_core.reviewing.scope import GIT_OPTIONS, DIFF, blocks
from mdf_core.workspace.merge_policy import git, sha  # noqa: E402
from mdf_core.workspace.workflow_switch import SWITCH_BRANCH, valid_switch_source  # noqa: E402
from mdf_core.workspace.contract_switch import CONTRACT_BRANCH, valid_contract_source  # noqa: E402


from mdf_core.reviewing.reviewer_cli import BACKENDS, invoke, require_backend


def snapshot(repo):
    return [sha(repo, 'HEAD'), git(repo, *GIT_OPTIONS, 'status', '--porcelain', '-z', '--untracked-files=all').stdout,
            git(repo, *GIT_OPTIONS, *DIFF, 'HEAD', '--binary').stdout,
            git(repo, *GIT_OPTIONS, *DIFF, '--cached', '--binary').stdout]


def owner_input(ctx, found, reopened, reviewers, boundary):
    import re
    plan = ctx['review_plan']
    summary = {key: plan[key] for key in ('mode', 'effective_strategy', 'plan_sha256', 'size', 'round_number')}
    summary['slots'] = [{k: slot[k] for k in ('slot_id', 'shard_id', 'paths', 'shard_digest')} for slot in plan['slots']]
    targets = {f['path'] for f in found.values()}
    patches = {p: patch for p, patch in blocks(ctx['diff']) if p in targets}
    excerpts = {}
    for key, item in found.items():
        path = item['path']
        patch = patches.get(path) or ctx.get('contract_diffs', {}).get(path, '')
        for hunk in re.split(r'(?m)(?=^@@ -)', patch):
            header = re.match(r'@@ -[0-9,]+ \+([0-9]+)', hunk)
            if not header:
                continue
            number = int(header[1])
            lines = hunk.rstrip('\n').split('\n')
            for offset, line in enumerate(lines):
                if not line.startswith((' ', '+')):
                    continue
                if number == item['line']:
                    excerpts[key] = lines[max(0, offset-4):offset+6]
                    break
                number += 1
            if key in excerpts:
                break
    incomplete = ctx['incomplete'] + [x for row in [*reviewers, boundary] for x in row['incomplete']]
    return dict(context={k: ctx[k] for k in IDENTITY}, review_plan=summary, incomplete=incomplete,
                findings=list(found.values()), reopened=sorted(reopened), excerpts=excerpts)


def run(args):
    if hasattr(args, 'backend'):
        require_backend(args.backend)
    repo, output = Path(args.repo).resolve(), Path(args.output_dir).resolve()
    if output == repo or repo in output.parents:
        raise MDFError('output-dir 必须位于 checkout 外，避免污染审查对象', code='invalid_arguments')
    output.mkdir(parents=True, exist_ok=True)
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
    (output / 'context.json').write_text(json.dumps(ctx, ensure_ascii=False, indent=2) + '\n')
    def call(part, body, prompt, name, limit):
        enforce(body, limit)
        path = output / (part + '.schema.json')
        path.write_text(json.dumps(schema(part=part), ensure_ascii=False))
        result = invoke(repo, args.backend, prompt, body, path, output / name)
        if snapshot(repo) != original:
            raise MDFError('审查越过只读边界；保留现场和报告', code='reviewer_modified_checkout')
        check(result, schema(part=part))
        return result

    reviewers = []
    plan = ctx['review_plan']
    for slot in plan['slots']:
        key = slot['slot_id']
        packet = shard_packet(repo, ctx, slot)
        prompt = ('按 stdin 的 MDF 协议独立只读审查，仅采用 packet.rules，不运行 tests 或 MDF CLI，不读其他报告。'
                  '逐路径用固定 left、head 自取文件和 diff，缺对象须报错，不得回退 HEAD。复核 assigned_previous_findings，重新打开须保留原 ID、完整证据和级别。'
                  '追查消费者、下游、错误传播和共享状态，必要时读未改代码。exported_changes 记录对外变化。'
                  '未核实全部消费者和影响须报 boundary_hints，注明位置和原因。确认缺陷直接报 findings，不得降为 hint 或只写 export，另有疑点同时报 hint。'
                  f'只返回 reviewer JSON。id 与 slot_id 均为 {key}，新 finding 从 r{plan["round_number"]}-{key}-f1 开始。')
        row = call('reviewer', packet, prompt, 'reviewer-' + key[1:], MAX_PACKET_BYTES)
        validate_slot(ctx, slot, row)
        reviewers.append(row)
    boundary = empty_boundary(ctx)
    if not any(r['incomplete'] for r in reviewers):
        batches = pages(ctx, reviewers)
        number = 1
        for i, page in enumerate(batches):
            prompt = ('独立只读边界审查，不运行 tests，不看本轮其他报告。按边核查接口契约、数据流转、错误传播和共享状态。'
                      '只读 git diff <left> <head> -- <path>、git show <ref>:<path> 或 grep 查证边、handoff 和旧项引用的路径。'
                      '仅为 expected_boundary_ids 逐项返回带 path:line 或 ref 证据的 checks。复核旧项并定位，复开保留原 ID、级别与完整 finding。'
                      f'新 finding 从 r{plan["round_number"]}-boundary-f{number} 开始。')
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
                                            evidence=[f"{f['path']}:{f['line']}"], needs_reproduction=True) for k, f in found.items()])
    else:
        prompt = ('你是 CI Owner，仅按静态证据逐项裁定。不修改 checkout、不运行 tests，不批准或合并 PR。'
                  '需复现、未完成或证据不足时 needs-review。仅输出 decision、incomplete 与 adjudications。')
        decision = call('owner_adjudication', owner, prompt, 'owner', MAX_OWNER_BYTES)
    report = {key: ctx[key] for key in IDENTITY}
    report.update(schema_version=3, reviewers=reviewers, boundary_review=boundary, history=history(ctx), **decision)
    (output / 'report.json').write_text(json.dumps(report, ensure_ascii=False) + '\n')
    checked = validate(ctx, report)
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
    parser.add_argument('--backend', choices=BACKENDS, required=True)
    parser.add_argument('--review-base', default=os.environ.get('MDF_REVIEW_BASE') or None)
    parser.add_argument('--previous-report', default=os.environ.get('MDF_PREVIOUS_REPORT') or None)
    args = parser.parse_args()
    try:
        return run(args)
    except (MDFError, OSError, KeyError, TypeError) as exc:
        output = Path(args.output_dir).resolve()
        repo = Path(args.repo).resolve()
        if output != repo and repo not in output.parents:
            output.mkdir(parents=True, exist_ok=True)
            (output / 'error.json').write_text(json.dumps({'decision': 'error', 'reason': str(exc)}, ensure_ascii=False) + '\n')
        print(str(exc), file=sys.stderr)
        return 1


if __name__ == '__main__':
    raise SystemExit(main())
