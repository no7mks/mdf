"""本地审查的可重算快照、隔离载荷与收口覆盖门。"""
import json
from contextlib import nullcontext
from pathlib import Path
from tempfile import NamedTemporaryFile

from mdf_core.foundation.errors import MDFError, emit
from mdf_core.hub.envelope import HUB_WRAPPER_BYTES, snapshot, review_overhead
from mdf_core.lifecycle.delivery_state import digest, read_json
from mdf_core.workspace.gitutil import git_is_clean, repo_path, require_git_root, review_object_reads
from mdf_core.workspace.merge_policy import ancestor
from .boundaries import pages
from . import attempt, history, packet_files, superseded, verdicts
from .capacity import MAX_PACKET_BYTES, enforce, serialized
from .context import context
from .evidence import EvidenceSession, current_session, json_equal, read_recorded_json, require_same_evidence, verify_originals
from .prepare import delivery_of, local, options, rule_changes
from .report import receipts, references_path, require, validate_slot
from .scope import changed_paths, selected_diff
from .worktree import git, sha


def destination(repo, raw, readonly=False):
    path = Path(raw).expanduser().resolve()
    if readonly:
        from mdf_core.workspace.gitutil import git_common_dir
        main = git_common_dir(repo).parent
        if (main / '.git').is_dir() and path.is_relative_to(main):
            raise MDFError('只读输出必须在主 checkout 外', code='invalid_arguments')
    if path.is_relative_to(repo):
        if (readonly or repo / '.mdf/tmp' not in path.parents or
                git(repo, 'check-ignore', '-q', '--', str(path), check=False).returncode):
            raise MDFError('输出必须在 checkout 外或已忽略的 .mdf/tmp/ 下', code='invalid_arguments')
    return path


def write(path, value):
    require(not path.is_symlink(), '输出文件不得为 symlink')
    with NamedTemporaryFile('w', dir=path.parent, encoding='utf-8', delete=False) as stream:
        json.dump(value, stream, ensure_ascii=False)
    Path(stream.name).replace(path)


def seal(body, limit=MAX_PACKET_BYTES):
    body['packet_sha256'] = digest(body)
    enforce(body, limit)
    return body


def shard_packet(repo, ctx, slot, *, checked=None):
    from measure_code import measure
    plan = ctx['review_plan']
    paths = slot['paths']
    text = sorted(set(paths) - {row['path'] for row in slot['binary']})
    ref = None if plan['dirty'] else plan['head']
    key = slot['slot_id']
    measurement = measure(repo, text, ref=ref, policy_ref=ctx['policy_ref'] if ref else None, review=True)
    from .prompts import remaining_rules
    rules = ctx['rules']
    if ctx.get('hub_overhead'):
        rules = dict(rules, mdf=remaining_rules(rules['mdf']))
    body = dict(rules=rules, rules_content_sha256=digest(ctx['rules']), rules_sha256=ctx['rules_sha256'],
                context_sha256=ctx.get('context_sha256'), plan_sha256=plan['plan_sha256'],
                left=plan['left'], head=plan['head'], policy_ref=ctx['policy_ref'], round_number=plan['round_number'],
                snapshot_digest=ctx.get('snapshot_digest'), slot=slot, paths=paths, measurement=measurement,
                parent_adjudications=plan['parent_adjudications'][key],
                assigned_previous_findings=plan['assigned_previous_findings'][key])
    for field in ('rule_diffs', 'policy_diffs'):
        if field in plan:
            body[field] = plan[field]
    patches = [item for path, item in ctx.get('testing_repairs', {}).items() if path in paths]
    source = plan['integration'] if ctx.get('review_snapshot') else plan
    for item in source.get('testing_changes', []):
        if item['path'] in paths:
            patches.append(dict(item, diff=selected_diff(repo, item['left'], item['head'], [item['path']])))
    if patches:
        body['testing_diffs'] = patches
    if plan['dirty']:
        body.update(run_dir=ctx['run_dir'], layers={p: ctx['layers'][p] for p in paths})
    if 'target_ref_oids' in ctx:
        body['target_refs_sha256'] = digest(ctx['target_ref_oids'])
    if plan['integration']:
        body['commit_evidence'] = {k: v for k, v in plan['integration'].items() if k in ('own_commits', 'incoming_commits', 'merges', 'reasons')}
        if plan.get('rule_paths'):
            body['commit_evidence']['rule_paths'] = plan['rule_paths']
    reserve = ctx.get('hub_overhead', {}).get(key, HUB_WRAPPER_BYTES if ctx.get('snapshot_digest') else 0)
    if not ctx.get('snapshot_digest'):
        from .prompts import reviewer_prompt
        reserve = len(reviewer_prompt(plan['round_number'], key).encode())
    limit = MAX_PACKET_BYTES - reserve
    if checked is not None and not plan['integration']:
        # rules_content_sha256 绑定原文，另记是否按 Hub 协议裁剪。只复用签名，不共享可变载荷。
        inputs = digest([limit, bool(ctx.get('hub_overhead')), {k: v for k, v in body.items() if k != 'rules'}])
        prior = checked.get(('shard', key))
        if prior and prior[0] == inputs:
            return dict(body, packet_sha256=prior[1])
        packet = seal(body, limit)
        checked['shard', key] = inputs, packet['packet_sha256']
        return packet
    if plan['integration'] and serialized(dict(body, packet_sha256='0' * 64)) > limit:
        packet_files.compact_evidence(body, ctx)
    return seal(body, limit)


def fixed_context(repo, path):
    value = read_json(Path(path))
    if value.get('mode') == 'against':
        current = context(repo, against=value['against'])
        require(current == value, '独立 context 漂移')
        value.update(review_base=value['against'], review_head=value['head'], policy_ref=value['head'])
    else:
        previous = value['previous_report']
        left = previous['review_head'] if previous else value['review_base']
        current = context(repo, value['source'], value['review_head'], value['policy_ref'], left, previous)
        require(current == value, '交付 context 漂移')
    require(git_is_clean(repo) and sha(repo, 'HEAD') == value['review_head'], '只读快照漂移')
    return value


@review_object_reads()
def prepare_run(repo, root, request, context_file=None, *, saved=None, historical=False, original=None, prior_repair=None, prefix=None, parent_summary_out=None):
    from . import replay

    session = current_session(repo)
    direct_parent = prior_repair
    if direct_parent is None and not context_file and root.name == 'repair' and (historical or saved is not None):
        parent_outcome = replay.replay_repair_ancestry(
            repo,
            root.parent,
            session=session,
            historical=True,
            aggregate=False,
            write_summary=False,
            original=original.parent if original is not None else None,
            pure_memo=prefix,
        )
        direct_parent = (parent_outcome.record, parent_outcome.report)
    return replay.prepare_layer(
        repo,
        root,
        request,
        context_file,
        session=session,
        saved=saved,
        historical=historical,
        original=original,
        direct_parent=direct_parent,
        pure_memo=prefix,
        parent_summary_out=parent_summary_out,
    )


def saved_layer(root):
    saved = read_recorded_json(root / 'plan.json', current_session(), consumer='plan_file')
    require(not saved['context_file'] and not saved['dirty'], '只读或 dirty 起审不可记录')
    return saved


def receipt(root, key, packet):
    session = current_session()
    actual = read_recorded_json(root / f'shard-{key}.json', session, consumer='shard_files')
    require(json_equal(actual, packet), '分片输入被修改')
    return checked_receipt(read_recorded_json(root / 'reports' / f'{key}.json', session, consumer='receipt_files'), packet)


def checked_receipt(row, packet, path="$"):
    from .report import take_receipt
    return take_receipt(row, packet, path)


def boundary_input(repo, root, ctx, *, checked=None):
    reviewers = []
    for slot in ctx['review_plan']['slots']:
        key = slot['slot_id']
        row = receipt(root, key, ctx['packets'][key])
        validate_slot(ctx, slot, row, checked=checked)
        reviewers.append(row)
    stamps = [(root / 'reports' / (row['slot_id'] + '.json')).stat().st_mtime_ns for row in reviewers]
    batches = pages(ctx, reviewers, digest(stamps), checked=checked)
    return reviewers, (packet_files.page_index(ctx, batches), batches) if batches else None


@review_object_reads()
def verify_run(repo, root, *, historical=False, aggregate=False, original=None, writing=False, prefix=None,
               direct_parent=None, write_summary=True, return_outcome=False):
    from . import replay

    saved = saved_layer(root)
    ctx, record = prepare_run(repo, root, saved['request'], saved=saved, historical=historical,
                              original=original, prior_repair=direct_parent, prefix=prefix)
    checked = prefix.get(root) if prefix is not None else None
    rec, rep, pending = replay.verify_prepared_layer(
        repo, root, ctx, record, session=current_session(repo), historical=historical,
        aggregate=aggregate, write_summary=write_summary, writing=writing, checked=checked,
    )
    if return_outcome:
        return replay.LayerOutcome(root=root, ctx=ctx, record=rec, report=rep, pending_summary=pending)
    return rec, rep


def verify_prepared(repo, root, ctx, record, *, historical, aggregate=False, writing=False, checked=None):
    from . import replay

    rec, rep, _ = replay.verify_prepared_layer(
        repo,
        root,
        ctx,
        record,
        session=current_session(repo),
        historical=historical,
        aggregate=aggregate,
        write_summary=True,
        writing=writing,
        checked=checked,
    )
    return rec, rep


def repair_parent_deferred(repo, folder, data, *, first=True):
    """仅新窗首次验父可补多页汇总，返回 pending_summary 延后到 Pass B 确认后再落盘。"""
    from . import replay
    from .rechecks import protect_write
    protect_write(folder / 'repair')
    root = folder
    while root.name == 'repair':
        root = root.parent
    pointer = history.instance_pointer(repo, data) if data else None
    require(str(root) != (pointer or {}).get('root') and not (folder / 'next/plan.json').exists(),
            '已验或已有后继的父轮只读，请从末次已验目录续办')
    first = first and not (folder / 'repair/plan.json').exists()
    initial = read_recorded_json(root / 'plan.json', current_session(repo), consumer='repair')
    if initial.get('review_snapshot'):
        _, state = attempt.check_binding(repo, root, initial)
        first = first and history.unverified_layer(root, folder, state)
    outcome = replay.replay_repair_ancestry(
        repo, folder, session=current_session(repo), historical=True, aggregate=first, write_summary=False,
    )
    return outcome.record, outcome.report, outcome.pending_summary


def repair_parent(repo, folder, data, *, first=True):
    """仅新窗首次验父可补多页汇总。已验及已被子轮使用的输入只读。"""
    rec, rep, pending = repair_parent_deferred(repo, folder, data, first=first)
    if pending is None:
        return rec, rep
    from .record_publish import _write_summary_exclusive
    _write_summary_exclusive(*pending)
    session = current_session(repo)
    if session is not None:
        session.invalidate_live()
    # 补审登记只能绑定实际写入后的完整回执和裁定。复核时禁止再次补写。
    with EvidenceSession(repo, phase='post_summary', two_pass=False):
        parent, report, _ = repair_parent_deferred(repo, folder, data, first=False)
    require(json_equal(parent, rec) and json_equal(report, rep), '补写汇总后父轮原件变化')
    return parent, report


def closing_paths(repo, ref=None):
    from mdf_core.lifecycle.delivery_state import locate
    session = current_session(repo)
    located, data = session.live_locate(lambda: locate(repo), consumer='closing_paths') if session is not None else locate(repo)
    folder = located.relative_to(repo)
    if ref and folder.parts[1] != 'unreleased':
        # 归档后回放归档前的窗口，沿用当时的材料目录。
        folder = Path(attempt.delivery_at(repo, ref, data)[0])
    return {(folder / name).as_posix() for name in ('code-review.md', 'objectives.md')}


def closing_only(repo, left, head):
    from .materials import commits_between
    from mdf_core.lifecycle.incremental_plan import rule_paths
    allowed = closing_paths(repo, head)
    return (ancestor(repo, left, head) and changed_paths(repo, left, head) <= allowed
            and all(changed_paths(repo, base, tip) <= allowed - rule_paths(repo, base) - rule_paths(repo, tip)
                    for tip, base in commits_between(repo, left, head)))


def repair_paths(plan, report, touched, moves):
    boundary = report['boundary_review']
    findings = [f for row in [*report['reviewers'], boundary] for f in row['findings']]
    related = {f['path'] for f in findings}
    related.update(new for old, new in plan.get('permission_moves', plan['exact_moves']).items() if old in related)
    evidence = [f['evidence'] for f in findings]
    failed = {c['boundary_id']: c['evidence'] for c in boundary['checks'] if c['result'] == 'finding'}
    evidence.extend(failed.values())
    for edge in plan['boundaries']:
        if edge['boundary_id'] in failed:
            related.update(edge[k] for k in ('contract', 'source_path', 'target_path') if edge.get(k))
    # 仅从 Git 给出的仓内变化路径中匹配完整引用，不能凭目录、模块或路径后缀放行。
    prose = 'classification' not in plan and not plan.get('indexes')
    related.update(p for p in touched if any(references_path(text, p, prose=prose) for text in evidence))
    related.update(new for old, new in moves.items() if old in related)
    return related


def related_paths(repo, record, report, touched, moves):
    related = repair_paths(record['plan'], report, touched, moves)
    anchor = record.get('parent')
    if anchor and 'replaced' in anchor:
        old, prior = superseded.recover(repo, Path(anchor['root']), Path(anchor['last']), anchor['replaced'])
        failures = dict(reviewers=[], boundary_review=dict(findings=[], checks=prior['boundary_review']['checks']))
        related.update(repair_paths(old['plan'], failures, touched, moves))
    return related


def validate_repair(repo, record, report, repair, *, prefix=False):
    from mdf_core.inspection.code_size import is_test_source
    from mdf_core.lifecycle.delivery_state import locate
    from .fact_rules import rule_paths_at
    from .git_evidence import changes
    from .materials import commits_between
    from .rechecks import is_recheck, window_rows
    left, tip = record['head'], repair['head']
    moves = repair['plan'].get('permission_moves', repair['plan']['exact_moves'])
    extra = set(repair['plan'].get('recovery', {}).get('paths', []))
    require(left == repair['left'] and left != tip and ancestor(repo, left, tip), '修复窗端点不符')
    require(not rule_changes(repo, left, tip, False), '修复窗规则变化')
    touched = changed_paths(repo, left, tip)
    closing = closing_paths(repo, tip)

    def check(items, steps=()):
        related = related_paths(repo, record, report, items, moves) | extra
        unrelated = items - related - closing - {p for p in items if is_test_source(Path(p))}
        for commit, names in steps:
            bad = unrelated.intersection(names)
            require(not bad, f'修复窗夹带未审改动 {left}..{tip} {commit} {sorted(bad)}，请回原入口')
        # 在途前缀可先提交相关测试或收口材料，完整窗口仍须命中相关路径。
        require(prefix or items & related,
                f'修复窗缺少对应 finding {left}..{tip} {sorted(items)}，请核对原范围和本窗补审绑定')
        require(not unrelated, f'修复窗存在无关改动 {sorted(unrelated)}')

    if extra or prefix or is_recheck(record) or record.get('review_snapshot') or record.get('integration_repair'):
        commits = commits_between(repo, left, tip)
        changed = changes(repo, {c for c, _ in commits})
        steps = [(c, set(changed[c])) for c, _ in commits]
        for commit, base in commits:
            rules = rule_paths_at(repo, base, required=True) | rule_paths_at(repo, commit, required=True)
            bad = rules.intersection(changed[commit])
            require(not bad, f'修复窗途中规则变化 {commit} {sorted(bad)}，回完整审查')
        all_paths = set().union(*(names for _, names in steps))
        if is_recheck(record):
            session = current_session(repo)
            located_data = session.live_locate(lambda: locate(repo), consumer='validate_repair')[1] if session is not None else locate(repo)[1]
            window_rows(repo, left, tip, located_data, extra)
            require(not any(path.endswith('verification-report.md') for path in all_paths), '修复窗夹带未审改动')
        check(all_paths, steps)
    check(touched)


class ClearChangedError(MDFError):
    """取证期间共享 clear_commit 并发变化；内部调用仍按 invalid_review_report 拒绝，CLI 边界映射为 clear_changed。"""

    def __init__(self, message='clear_commit 在取证期间已变化'):
        super().__init__(message, code='invalid_review_report')


def verify_record_chain(repo, left, head, expected_pointer, run_dir, *, expected_clear=None,
                        check_clear=False, aggregate_leaf=True, before_pass_b=None, layer_hook=None, entry_scope=None):
    """Record 专属两轮只读取证适配器：委托共享 verify_chain_two_pass，并保持 expected_clear 跨轮一致。"""
    from mdf_core.workspace import clear_commits
    from . import replay

    def check_between_passes():
        if entry_scope is not None:
            entry_scope.close()
        if check_clear and clear_commits._load_unlocked(repo, 'code_review') != expected_clear:
            raise ClearChangedError()
        if before_pass_b is not None:
            before_pass_b()
            if check_clear and clear_commits._load_unlocked(repo, 'code_review') != expected_clear:
                raise ClearChangedError()

    outcome = replay.verify_chain_two_pass(
        repo, run_dir, left=left, head=head, expected_pointer=expected_pointer,
        expected_clear=expected_clear if check_clear else replay.UNSET,
        aggregate_leaf=aggregate_leaf, before_pass_b=check_between_passes, layer_hook=layer_hook, entry_reads=entry_scope is not None,
    )
    if check_clear and clear_commits._load_unlocked(repo, 'code_review') != expected_clear:
        raise ClearChangedError()
    return outcome


def dispatch_location(repo, raw, root):
    require(not raw.is_symlink() and not raw.parent.is_symlink() and destination(repo, raw) == root,
            f'{raw} 派发位置变化或经过 symlink，保留原目录')
    identity = []
    for folder in (root.parent, root, root / 'reports'):
        require(not folder.is_symlink() and (not folder.exists() or folder.is_dir()), f'{folder} 须为真实目录')
        info = folder.stat() if folder.exists() else None
        identity.append((info.st_dev, info.st_ino) if info else None)
    return identity


def confirm_skip(repo, raw, root, location, request, record, active, *, pass_a_session=None, pure_memo=None):
    from mdf_core.hub.store import hub_root, transaction
    from .rechecks import protect_write
    require(root.name != 'repair' and not request.get('verify_recheck'), '修复窗或 Verify Recheck 必须有实际审查义务')
    require(not record['dirty'] and not record['plan']['slots'] and not record['plan']['boundaries'], '仍有待审义务')
    if active:
        path, state = active
        require(json_equal(record['review_snapshot'], state['review_snapshot']) and state.get('review_bound') is False
                and 'review_binding' not in state and 'superseded' not in state and 'replaced' not in (record['parent'] or {}),
                f'{path} 已有合流义务或绑定异常，保留现场，按原合流入口续办')
    else:
        require(record['parent'] and request['frozen'] is None, '缺少已验父轮或活动合流尝试')

    def vacant():
        require(dispatch_location(repo, raw, root) == location, f'{root} 派发目录已被替换')
        protect_write(root)
        if root.name == 'next' and record['parent']:
            journal = root.parent / '.review-switch.json'
            require(not journal.exists() and not journal.is_symlink(), f'{journal} 请续办原完整轮切换')
        require(not root.exists() or not any(root.iterdir()), f'{root} 非空，保留现场，真实派发请按原请求续办')

    vacant()
    runs = {str(root)}
    if record['parent']:
        runs.update((record['parent']['root'], record['parent']['last']))
    with transaction(hub_root(repo), readonly=True) as state:
        for task in (*state['active'].values(), *state['native'].values()):
            require(str(repo) not in task.get('write_set', []) and task.get('review_dir') not in runs
                    and task.get('plan_sha256') != record['plan_sha256'], f'{root} 仍有在途任务，请按原入口结清')
        # 等待 Hub 锁期间，仓外回执、指针、clear、规则与属性都可能变化。取得锁后在全新空会话执行独立 Pass B。
        with EvidenceSession(repo, phase='B', two_pass=True, staging_parent=root.parent) as session_b:
            session_b.record_git_attributes(consumer='git_facts')
            data = delivery_of(repo)
            live_ident = attempt.identity(repo, data) if data else None
            live_active = attempt.active(repo, data) if data else None
            _, current = prepare_run(repo, root, request, prefix=pure_memo)
            require(json_equal(current, record), '验父后审查输入变化，请按原入口重试')
            require(data and json_equal(live_ident, record['delivery']) and json_equal(live_active, active),
                    '验父后交付或活动合流尝试变化')
            session_b.assert_obligations()
            if pass_a_session is not None:
                require_same_evidence(pass_a_session, session_b, exact=True, message='验父后审查输入变化，请按原入口重试')
            originals = session_b.export_originals(head=record['head'], delivery=record['delivery'])
        # 返回 skip 前实读核对关键原件、外部日志、clear、HEAD、工作区快照与空位。
        verify_originals(repo, originals, require_clean=True, message='验父后审查输入变化，请按原入口重试')
        require(git_is_clean(repo) and sha(repo, 'HEAD') == record['head'] and snapshot(repo) == record['snapshot_digest'],
                '验父后 HEAD 或工作区快照漂移')
        if active:
            require(digest(read_json(path)) == digest(active[1]), f'{path} 合流记录发生变化')
        vacant()


def published_file(path):
    import hashlib
    import stat
    info = path.lstat()
    require(stat.S_ISREG(info.st_mode), f'{path} 不是普通派发文件，保留现场')
    return info.st_dev, info.st_ino, info.st_mode, info.st_mtime_ns, hashlib.sha256(path.read_bytes()).digest()


def withdraw_unbound(root, pending, binding, published, files, existed):
    from os.path import samestat
    from tempfile import mkdtemp
    path, state = pending
    directory, receipts = published
    if read_json(path).get('review_binding') == binding:
        return

    def unchanged(folder):
        require(samestat(folder.lstat(), directory) and read_json(path) == state, f'{root} 目录或绑定发生变化，保留现场')
        require({p.name for p in folder.iterdir()} == {*files, 'reports'}, f'{root} 派发文件集合变化，保留现场')
        reports = folder / 'reports'
        require(samestat(reports.lstat(), receipts) and not any(reports.iterdir()), f'{root}/reports 已变化，保留现场')
        for name, stamp in files.items():
            require(published_file(folder / name) == stamp, f'{root / name} 已变化，保留现场')

    unchanged(root)
    # 先隔离公开位置，再复核 rename 期间的写入。不得把公开过的目录交给递归清理。
    private = Path(mkdtemp(dir=root.parent))
    try:
        root.replace(private)
    except BaseException:
        private.rmdir()
        raise
    try:
        unchanged(private)
        for name, stamp in files.items():
            file = private / name
            require(published_file(file) == stamp, f'{root / name} 撤回期间变化，保留现场')
            file.unlink()
        (private / 'reports').rmdir()
        private.rmdir()
    except BaseException as exc:
        if root.exists() or root.is_symlink():
            raise MDFError(f'{root} 已占用，撤回现场保留在 {private}', code='invalid_review_report') from exc
        private.rename(root)
        raise MDFError(f'{root} 撤回期间变化，已保留现场：{exc}', code='invalid_review_report') from exc
    if existed:
        root.mkdir()


def publish_shards(repo, root, ctx, record, pending, raw, location, *, pass_a_session=None, request=None, pure_memo=None, parent_summary=None):
    from tempfile import TemporaryDirectory
    from mdf_core.lifecycle.delivery_state import write_json
    from . import replay
    from .rechecks import protect_write
    protect_write(root)
    slots = {f"shard-{slot['slot_id']}.json": slot for slot in record['plan']['slots']}
    managed = record['delivery'] and not record['context_file'] and root.name in ('next', 'repair')
    switch = record['plan'].get('abandoned')
    if pending:
        path, state = pending
        require(json_equal(record['review_snapshot'], state['review_snapshot']) and not record['dirty'], '合流派发须固定 clean HEAD')
        if state.get('review_bound'):
            attempt.check_binding(repo, root, record)
            require(not any(p.is_symlink() for p in root.rglob('*')), f'合流输入不得含 symlink {root}')
            require(json_equal(read_json(root / 'plan.json'), record), '仅允许同一输入续办')
            if pass_a_session is not None:
                replay.reverify_redispatch(
                    repo, raw, root, location, request or record['request'], record['context_file'],
                    pass_a_session=pass_a_session, pass_a_record=record, pending=pending, pure_memo=pure_memo,
                )
            else:
                resumed, _ = prepare_run(repo, root, record['request'], saved=record)
                replay.verify_existing_artifacts(repo, root, resumed, record=record)
            return list(slots)
        require(not root.exists() or not any(root.iterdir()), '首次合流派发须使用空目录')
    elif managed:
        if (root / 'plan.json').is_file():
            require(not any(p.is_symlink() for p in root.rglob('*')), f'派发输入不得含 symlink {root}')
            old = read_json(root / 'plan.json')
            if json_equal(old, record):
                if pass_a_session is not None:
                    replay.reverify_redispatch(
                        repo, raw, root, location, request or record['request'], record['context_file'],
                        pass_a_session=pass_a_session, pass_a_record=record, pending=None, pure_memo=pure_memo,
                    )
                else:
                    resumed, _ = prepare_run(repo, root, record['request'], saved=record)
                    replay.verify_existing_artifacts(repo, root, resumed, record=record)
                return list(slots)
            require(switch and old.get('plan_sha256') == switch['plans'][0],
                    f'{root} 输入不同，须按原请求续办，转完整轮先保全旧包')
        elif root.exists():
            require(not any(root.iterdir()), f'{root} 非空，须恢复原派发输入')
        if not switch and root.name == 'next':
            require(not (root.parent / '.review-switch.json').exists(), '请续办原完整轮切换')
    elif (root / 'plan.json').is_file():
        old = read_json(root / 'plan.json')
        require(not old.get('review_snapshot'), '不得覆盖合流记录')
        require(not (root / verdicts.NAME).exists(), '已有裁定记录，不得覆盖派发输入')
        require(root.name not in ('next', 'repair') or not old.get('delivery'), '不得覆盖本地交付记录')
    else:
        require(not any(root.glob('boundary-*.json')) and not (root / 'reports/boundary.json').exists(), '输出目录含未归属的边界文件')
    root.parent.mkdir(parents=True, exist_ok=True)
    if location and location[0] is None:
        location[0] = dispatch_location(repo, raw, root)[0]
    with TemporaryDirectory(dir=root.parent) as folder:
        stage = Path(folder)
        (stage / 'reports').mkdir()
        with EvidenceSession(repo, phase='stage', two_pass=False):
            if record['dirty']:
                packet_files.dirty_layers(repo, root, ctx, stage)
            packets = {name: shard_packet(repo, ctx, slot) for name, slot in slots.items()}
            packet_files.index_files(stage, ctx, create=True)
        for name, packet in {**packets, 'plan.json': record}.items():
            write(stage / name, packet)
            require(json_equal(read_json(stage / name), packet), '派发落盘不完整')
        require(snapshot(repo) == record['snapshot_digest'], '落盘期间快照漂移')
        if location:
            require(dispatch_location(repo, raw, root) == location, f'{root} 派发期间目录变化')
            protect_write(root)
        if pending:
            from mdf_core.workspace import clear_commits
            with EvidenceSession(repo, phase='B', two_pass=True, staging_parent=root.parent) as session_b:
                session_b.record_git_attributes(consumer='git_facts')
                live_data = delivery_of(repo)
                require(live_data and json_equal(attempt.identity(repo, live_data), record['delivery']), '派发期间交付或合流尝试变化')
                require(json_equal(attempt.active(repo, live_data), pending), '派发期间合流尝试变化')
                session_b.live_clear('code_review', lambda: clear_commits.load(repo, 'code_review'), consumer='publish_shards')
                if record['parent']:
                    from .rechecks import check_frozen_parent
                    with history.Evaluation().reading():
                        check_frozen_parent(repo, live_data, record['review_snapshot'], anchor=record['parent'])
                session_b.assert_obligations()
                if pass_a_session is not None:
                    require_same_evidence(pass_a_session, session_b, exact=False, message='审查计划或快照漂移')
                originals_b = session_b.export_originals(head=record['head'], delivery=record['delivery'])
            verify_originals(repo, originals_b, require_clean=True, message='派发期间合流尝试变化')
            require(not root.exists() or not any(root.iterdir()), f'{root} 合流派发期间目录已占用')
            published = stage.stat(), (stage / 'reports').stat()
            names = [*packets, 'plan.json', *(f'index-{key}.json' for key in packet_files.indexes(ctx))]
            files = {name: published_file(stage / name) for name in names}
            binding = attempt.binding(root, record)
            stage.replace(root)
            try:
                require(snapshot(repo) == record['snapshot_digest'] and json_equal(read_json(path), state), '绑定前快照漂移')
                if state.get('superseded'):
                    previous = state['superseded']
                    require(digest(superseded.observed(Path(previous['run_dir']))) == previous['evidence_sha256'], '派发期间前轮变化')
                write_json(path, dict(state, review_binding=binding, review_bound=True,
                                      observed=superseded.observed(root), reports_stamp=(root / 'reports').stat().st_mtime_ns))
            except BaseException:
                withdraw_unbound(root, pending, binding, published, files, location[1] is not None)
                raise
        elif switch:
            from .preservation import isolate
            isolate(
                repo, root, delivery_of(repo), record, stage,
                pass_a_session=pass_a_session, request=request or record['request'], raw=raw, location=location,
            )
        elif managed:
            if pass_a_session is not None and (record['parent'] or root.name == 'repair'):
                with EvidenceSession(repo, phase='B', two_pass=True, staging_parent=root.parent) as session_b:
                    session_b.record_git_attributes(consumer='git_facts')
                    live_data = delivery_of(repo)
                    require(live_data and json_equal(attempt.identity(repo, live_data), record['delivery']), '派发期间交付或合流尝试变化')
                    live_active = attempt.active(repo, live_data)
                    require(not live_active or root.name == 'repair', '请按在途合流原请求续办')
                    parent_summary_b = []
                    _, record_b = replay.prepare_layer(
                        repo, root, request or record['request'], record['context_file'],
                        session=session_b, saved=None, historical=False, pure_memo=pure_memo,
                        parent_summary_out=parent_summary_b,
                    )
                    require(json_equal(record_b, record), '审查计划或快照漂移')
                    require(json_equal(parent_summary_b[0] if parent_summary_b else None, parent_summary), '审查计划或快照漂移')
                    session_b.assert_obligations()
                    require_same_evidence(pass_a_session, session_b, exact=True, message='审查计划或快照漂移')
                    originals_b = session_b.export_originals(head=record['head'], delivery=record['delivery'])
                verify_originals(repo, originals_b, require_clean=not record['dirty'], message='落盘期间快照漂移')
                require(snapshot(repo) == record['snapshot_digest'], '落盘期间快照漂移')
                if parent_summary is not None:
                    from .record_publish import _write_summary_exclusive
                    require(dispatch_location(repo, raw, root) == location, f'{root} 派发期间目录变化')
                    require(not root.exists() or not any(root.iterdir()), f'派发期间目录已占用 {root}')
                    _write_summary_exclusive(*parent_summary)
                    # 写前的 Git 视图已失效。按原请求重选父轮和授权，再核对实际暂存的子包。
                    with EvidenceSession(repo, phase='post_summary', two_pass=False, staging_parent=root.parent) as fresh:
                        missing = []
                        current, rebuilt = prepare_run(repo, root, request or record['request'], parent_summary_out=missing)
                        require(not missing and json_equal(rebuilt, record) and all(
                            json_equal(current[key], ctx[key]) for key in ('diff', 'contract_diffs', 'numstat')
                        ), '补写汇总后修复计划或差异变化')
                        replay.verify_existing_pack(repo, stage, current, rebuilt, session=fresh, run_dir=root)
                    verify_originals(repo, originals_b, pending_summary=parent_summary, summary_written=True,
                                     require_clean=not record['dirty'], message='补写汇总后父轮原件变化')
                    require(snapshot(repo) == record['snapshot_digest'], '落盘期间快照漂移')
                    require(dispatch_location(repo, raw, root) == location, f'{root} 派发期间目录变化')
            require(not root.exists() or not any(root.iterdir()), f'派发期间目录已占用 {root}')
            stage.replace(root)
        else:
            (root / 'reports').mkdir(parents=True, exist_ok=True)
            for file in stage.glob('layer-*'):
                file.replace(root / file.name)
            for file in stage.glob('*.json'):
                file.replace(root / file.name)
    if record.get('integration_repair'):
        superseded.remember(repo, root, record)
    return list(packets)


def command_packet(args):
    repo = repo_path(args.repo)
    require_git_root(repo)
    raw = Path(args.output_dir).expanduser().absolute()
    root = destination(repo, args.output_dir, readonly=bool(args.context_file))
    if root.name in ('next', 'repair') or raw.name in ('next', 'repair'):
        require(not raw.is_symlink() and not raw.parent.is_symlink(), '本地接续目录不得为 symlink')
    reports = root / 'reports'
    require(not reports.is_symlink(), '回执目录不得为 symlink')
    result = dict(output_dir=str(root), stage=args.stage)
    from .rechecks import is_recheck, protect_write
    source = getattr(args, 'adjudications_file', None)
    require(bool(source) == (args.stage == 'adjudicate'), 'adjudicate 须且仅可搭配 --adjudications-file')
    if args.stage == 'adjudicate':
        from mdf_core.lifecycle.pull_finish import finish_lock
        require(not any((args.context_file, args.against, args.initial_base, args.force, args.no_capacity_guard,
                         args.single_incremental, args.paths_file, args.verify_recheck)), 'adjudicate 只接受已派发的当前层')
        with finish_lock(repo):
            result.update(verdicts.append(repo, root, source))
        return emit(dict(ok=True, operation='review-packet', result=result))
    if args.stage == 'recheck':
        require(not any((args.context_file, args.against, args.initial_base, args.force, args.no_capacity_guard,
                         args.single_incremental, args.paths_file, getattr(args, 'verify_recheck', False))),
                'stage recheck 只接受这次 Recheck 根')
        from mdf_core.lifecycle.pull_finish import finish_lock
        from .rechecks import accept_recheck
        with finish_lock(repo):
            result = accept_recheck(repo, root)
        return emit(dict(ok=True, operation='review-packet', result=result))
    if args.stage == 'verify':
        require(not any((args.context_file, args.against, args.initial_base, args.force, args.no_capacity_guard,
                         args.single_incremental, args.paths_file, getattr(args, 'verify_recheck', False))),
                'verify 只接受本地合流目录')
        from mdf_core.lifecycle.pull_finish import finish_lock
        with finish_lock(repo):
            result = history.verify_integration(repo, root, sha(repo, 'HEAD'))
        return emit(dict(ok=True, operation='review-packet', result=result))
    if args.stage == 'shards':
        from mdf_core.lifecycle.pull_finish import finish_lock
        from . import replay
        request = options(args)
        path = str(Path(args.context_file).resolve()) if args.context_file else None
        require(not path or not any(v is not None and v is not False for v in request.values()), 'context-file 不接受覆盖参数')
        locked = not path and (root.name in ('next', 'repair') or request['frozen'] is not None)
        with finish_lock(repo) if locked else nullcontext():
            pure_memo = {}
            parent_summary_box = []
            with EvidenceSession(repo, phase='A', two_pass=locked, staging_parent=root.parent if locked else None) as session_a:
                session_a.record_git_attributes(consumer='git_facts')
                data = delivery_of(repo) if locked else None
                location = dispatch_location(repo, raw, root) if data else None
                identity = attempt.identity(repo, data) if data else None
                active = attempt.active(repo, data) if data else None
                pending = active if request['frozen'] is not None else None
                managed = bool(data and (root.name in ('next', 'repair') or pending))
                # paths-file 也可只限定普通 against 的范围。带合流端点的计划不能降为普通请求。
                if data and request['frozen'] is not None and 'diff_range' in request['frozen']:
                    require(pending, '合流派发缺少活动尝试')
                ctx, record = prepare_run(repo, root, request, path, prefix=pure_memo, parent_summary_out=parent_summary_box)
                if data:
                    require(json_equal(record['delivery'], identity)
                            and json_equal(record['review_snapshot'], pending[1]['review_snapshot'] if pending else None),
                            '派发期间交付或合流尝试变化')
                if managed:
                    require(not active or pending or root.name == 'repair', '请按在途合流原请求续办')
                    protect_write(root)
                    prior = root / 'plan.json'
                    require(not prior.is_symlink(), f'{prior} 不得为 symlink')
                    if prior.is_file():
                        plan = read_json(prior).get('plan')
                        require(isinstance(plan, dict), f'{prior} 计划残缺，保留现场')
                        require(plan.get('mode') != 'skip',
                                f'{root} 已有 skip 占位，保留原包与绑定，不自动解锁')
                        require(reports.is_dir(), f'{reports} 回执目录缺失，请恢复原件')
                    result['skip_review'] = record['plan']['mode'] == 'skip'
                    if not result['skip_review']:
                        is_resume_bound = bool(pending and pending[1].get('review_bound'))
                        is_resume_managed = bool(not pending and prior.is_file() and json_equal(read_json(prior), record))
                        if is_resume_bound or is_resume_managed:
                            if is_resume_bound:
                                require(json_equal(record['review_snapshot'], pending[1]['review_snapshot']) and not record['dirty'],
                                        '合流派发须固定 clean HEAD')
                                attempt.check_binding(repo, root, record)
                                require(not any(p.is_symlink() for p in root.rglob('*')), f'合流输入不得含 symlink {root}')
                                require(json_equal(read_json(prior), record), '仅允许同一输入续办')
                            replay.verify_existing_pack(
                                repo, root, ctx, record, session=session_a, checked=pure_memo.get(root),
                                historical=False, check_artifacts=True,
                            )
                            require(not (root / 'repair').exists() and not (root / 'repair').is_symlink(), f'{root} 已有后继，须原入口续办')
                            require(not (root / 'next').exists() and not (root / 'next').is_symlink(), f'{root} 已有后继，须原入口续办')
                            session_a.record_absence('no_repair', str(root / 'repair'), consumer='redispatch_target')
                            session_a.record_absence('no_next', str(root / 'next'), consumer='redispatch_target')
                            session_a.record_edge(
                                'redispatch_target', str(root), str(root.parent),
                                left=record['left'], head=record['head'], dirty=record['dirty'],
                            )
                session_a.assert_obligations()
            if managed and result.get('skip_review'):
                confirm_skip(repo, raw, root, location, request, record, active, pass_a_session=session_a, pure_memo=pure_memo)
                result.update(record, files=[])
                return emit(dict(ok=True, operation='review-packet', result=result))
            files = publish_shards(
                repo, root, ctx, record, pending, raw, location,
                pass_a_session=session_a if locked else None,
                request=request,
                pure_memo=pure_memo,
                parent_summary=parent_summary_box[0] if parent_summary_box else None,
            )
        result.update(files=files, plan_sha256=record['plan_sha256'], snapshot_digest=record['snapshot_digest'])
        return emit(dict(ok=True, operation='review-packet', result=result))
    saved = read_json(root / 'plan.json')
    from mdf_core.lifecycle.pull_finish import finish_lock
    protect_write(root)
    locked = saved.get('delivery') or root.name in ('next', 'repair') or is_recheck(saved)
    with finish_lock(repo) if locked else nullcontext():
        protect_write(root)
        require(json_equal(read_json(root / 'plan.json'), saved), '原包已移动')
        if args.context_file:
            require(str(Path(args.context_file).resolve()) == saved['context_file'], 'context-file 与 2A 不符')
        destination(repo, root, readonly=bool(saved['context_file']))
        ctx, record = prepare_run(repo, root, saved['request'], saved['context_file'], saved=saved)
        require(record['plan']['mode'] != 'skip', '跳过的轮次不运行 boundary')
        _, boundary = boundary_input(repo, root, ctx)
        result.update(boundary_required=bool(boundary))
        require(snapshot(repo) == record['snapshot_digest'], '落盘期间快照漂移')
        old = root / 'boundary-packet.json'
        if (not boundary and old.is_file()) or (boundary and (not old.is_file() or not json_equal(read_json(old), boundary[0]))):
            if (root / verdicts.NAME).exists():
                verdicts.writable(repo, root)
            (reports / 'boundary.json').unlink(missing_ok=True)
            for page in reports.glob('boundary-*.json'):
                page.unlink()
            (root / 'verification.json').unlink(missing_ok=True)
            for path in root.glob('boundary-*.json'):
                if path == old or path.stem.removeprefix('boundary-').isdigit():
                    path.unlink()
        if boundary:
            packet, batches = boundary
            if len(batches) > 1:
                for i, page in enumerate(batches):
                    write(root / f'boundary-{i+1}.json', page)
            write(old, packet)
            result.update(packet_sha256=packet['packet_sha256'], pages=len(batches))
        superseded.remember(repo, root, record)
    emit(dict(ok=True, operation='review-packet', result=result))
