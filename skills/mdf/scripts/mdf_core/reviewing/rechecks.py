"""Verify Recheck 专用派发、逐 commit 覆盖、验收链接与父链回放。"""
from pathlib import Path

from mdf_core.execution.modules import source_modules
from mdf_core.lifecycle.delivery_state import digest, locate, read_json, write_json
from mdf_core.lifecycle.incremental_plan import classify, config_paths, rule_paths
from mdf_core.workspace.gitutil import git_common_dir, git_is_clean, review_object_reads
from mdf_core.workspace.merge_policy import ancestor
from .attempt import identity
from .design_reviews import KEY, reviewed_gap
from .evidence import current_session, json_equal, read_recorded_json
from .git_evidence import changes, reachable
from .materials import commits_between, fail, material_gap, proven_material, proofs_for_range
from .report import require
from .scope import changed_paths, review_paths
from .worktree import git, sha


def chain_path(repo, data, root_sha):
    return git_common_dir(repo) / 'mdf/review-rechecks' / digest(identity(repo, data)) / f'{root_sha}.json'


def empty_chain(ident, root_sha):
    return dict(identity=ident, root_sha256=root_sha, links=[], links_sha256=digest([]), archived=False)


def chain_key(pointer):
    if pointer.get('link'):
        return pointer['link']['root_sha256']
    if pointer.get('root_sha256') and pointer.get('rechecks') is not None:
        return pointer['root_sha256']
    return digest(pointer)


def load_chain(repo, data, pointer, *, archived=False):
    from .record_publish import read_consistent, recovery_unarchived_chain
    if not pointer:
        read_consistent(repo, lambda: None)
        return empty_chain(identity(repo, data), None)
    key = chain_key(pointer)
    path = chain_path(repo, data, key)
    session = current_session(repo)

    def _read():
        if not path.is_file():
            if session is not None:
                require(not path.is_symlink(), f'{path} 不得为 symlink')
                session.record_absence('chain_absent', str(path), consumer='recheck_link')
                session.set_chain_state(path, None)
            return empty_chain(identity(repo, data), key)
        value = read_recorded_json(path, session, consumer='recheck_link')
        if session is not None:
            session.set_chain_state(path, session._files[str(path)])
        require(json_equal(value.get('identity'), identity(repo, data)) and value.get('root_sha256') == key, 'Recheck 清单身份不符')
        require(value.get('links_sha256') == digest(value.get('links') or []), 'Recheck 链接摘要不符')
        if not archived and not recovery_unarchived_chain(path):
            require(not value.get('archived'), '已归档 Recheck 链不得再消费')
        return value

    return read_consistent(repo, _read)


def archive_chain(repo, data, pointer):
    if not pointer:
        return
    path = chain_path(repo, data, digest(pointer))
    if path.is_file():
        value = read_json(path)
        write_json(path, dict(value, archived=True))


def last_parent(repo, data, pointer, *, archived=False):
    from .record_publish import read_consistent
    return read_consistent(repo, lambda: _last_parent(repo, data, pointer, archived=archived))


def _last_parent(repo, data, pointer, *, archived=False):
    chain = load_chain(repo, data, pointer, archived=archived)
    return _parent_at(pointer, chain)


def _parent_at(pointer, chain):
    if not chain['links']:
        return pointer
    link = chain['links'][-1]
    origin_last = pointer.get('origin_last', pointer['last'])
    origin_root = pointer.get('origin_root', pointer['root'])
    return dict(pointer, root=link['root'], last=link['last'], last_plan_sha256=link['last_plan_sha256'],
                receipts_sha256=link['receipts_sha256'], rechecks=chain['links'],
                rechecks_sha256=chain['links_sha256'], link=link, root_sha256=chain['root_sha256'],
                origin_root=origin_root, origin_last=origin_last,
                origin_receipts_sha256=pointer['receipts_sha256'],
                origin_last_plan_sha256=pointer['last_plan_sha256'])


def check_ignored(path, configs, supplemental, *, left, head, commit=None):
    if path not in supplemental and any(config.is_ignored(path) for config in configs):
        fail('Recheck 路径命中 ignore', left=left, head=head, commit=commit, path=path, reason='ignored',
             next_action='保全现场，核对本窗补审绑定或回原审查入口')


def window_rows(repo, left, head, data, supplemental=()):
    session = current_session(repo)
    if session is not None:
        return session.window_rows(
            left, head, data, supplemental,
            lambda: _window_rows(repo, left, head, data, supplemental),
            consumer='rechecks.window_rows',
        )
    return _window_rows(repo, left, head, data, supplemental)


def _window_rows(repo, left, head, data, supplemental=()):
    from .prepare import rule_changes
    rows, seen = [], {}
    configs = None
    require(left != head, 'Recheck 窗须非空')
    commits = commits_between(repo, left, head)
    all_changes = changes(repo, {tip for tip, _ in commits}) if commits else {}
    for tip, base in commits:
        items = all_changes.get(tip, {})
        touched = set(items)
        rules = (rule_paths(repo, base) | rule_paths(repo, tip)) & touched
        if rules or rule_changes(repo, base, tip, False):
            fail('材料区间含实现、规则或契约', left=left, head=head, commit=tip, path=min(rules, default=None), reason='rules',
                 next_action='规则或契约变化退回适用的完整 code-review')
        configs = [source_modules(repo, ref)[0] for ref in (base, tip)]
        for path in sorted(items):
            row = items[path]
            if proven_material(repo, base, tip, path, row, data, left, head):
                continue
            if seen.get(path):
                fail('材料区间夹带其他文件', left=left, head=head, commit=tip, path=path, reason='repeated_path',
                     next_action=f'与 {seen[path]} 重复，保留现场，从上次已验窗口续办，不得移动左端点')
            seen[path] = tip
            check_ignored(path, configs, supplemental, left=left, head=head, commit=tip)
            if row['binary'] or {row['old'], row['new']} - {'000000', '100644'}:
                fail('材料区间含二进制或特殊类型', left=left, head=head, commit=tip, path=path, reason='mode',
                     next_action='无自动衔接入口，停止并保留现场')
            for config in configs:
                if any(module.contract(path) and not config.owns(path) for module in config.modules.values()):
                    fail('材料区间含实现、规则或契约', left=left, head=head, commit=tip, path=path, reason='external_contract',
                         next_action='sourceset 外契约须完整审查，专用 Recheck 拒绝')
            reviewable = classify(path) == 'code' or path in config_paths([path])
            if not reviewable:
                fail('材料区间夹带其他文件', left=left, head=head, commit=tip, path=path, reason='inexpressible',
                     next_action='无法表达的文档或材料须在提交前处理，无自动衔接入口')
            rows.append(dict(commit=tip, parent=base, path=path, old_mode=row['old'], new_mode=row['new'],
                             before_oid=row['before'], after_oid=row['after']))
    net = changes_net(repo, left, head)
    for row in rows:
        current = net.get(row['path'])
        if (not current or current['old'] != row['old_mode'] or current['new'] != row['new_mode']
                or current['before'] != row['before_oid'] or current['after'] != row['after_oid']):
            fail('材料区间夹带其他文件', left=left, head=head, commit=row['commit'], path=row['path'], reason='net_mismatch',
                 next_action='同窗改后还原或多次提交须拆窗独立复审')
    return rows


def changes_net(repo, left, head):
    if left == head:
        return {}
    session = current_session(repo)
    if session is not None:
        return session.changes_net(left, head, lambda: _changes_net(repo, left, head), consumer='rechecks.changes_net')
    return _changes_net(repo, left, head)


def _changes_net(repo, left, head):
    raw = git(repo, 'diff', '--raw', '--no-abbrev', '--no-renames', '-z', left, head).stdout
    result, fields = {}, iter(raw.split('\0'))
    for item in fields:
        if not item:
            continue
        old, new, before, after, _status = item[1:].split()
        result[next(fields)] = dict(old=old, new=new, before=before, after=after)
    return result


def recheck_paths(repo, left, head, data, supplemental=()):
    rows = window_rows(repo, left, head, data, supplemental)
    config = source_modules(repo, head)[0]
    selected = set(review_paths(changed_paths(repo, left, head), config))
    selected.update(row['path'] for row in rows)
    return sorted(selected), rows


def purpose_of(record):
    return (record.get('request') or {}).get('purpose') or (record.get('plan') or {}).get('purpose')


def is_recheck(record):
    return purpose_of(record) == 'verify_recheck'


def reject_after_merge(repo, data, left):
    from .attempt import previous, states
    head = sha(repo, 'HEAD')
    for _, _, state, done in states(repo, data):
        if done and previous(state):
            fail('局部审查不得作为完整根', left=left, head=head, reason='accepted_merge',
                 next_action='已验合流后从原增量入口续办，不得另开主链 Recheck')
        if not done and (state.get('review_snapshot') or state.get('merge_input') or state.get('previous_review')):
            fail('局部审查不得作为完整根', left=left, head=head, reason='active_merge',
                 next_action='已有 merge_input 或在途合流时不得补签 Verify Recheck')


def guard_dispatch(repo, root, request, data):
    require(request.get('single') and request.get('against') and request.get('frozen') is None
            and not request.get('force') and not request.get('waive') and not request.get('initial_base'),
            'verify-recheck 只接受单人增量 against')
    require(git_is_clean(repo), 'verify-recheck 需要 clean HEAD')
    if not data:
        from mdf_core.foundation.errors import MDFError
        raise MDFError('verify-recheck 需要交付账本和有效完整根', code='invalid_delivery')
    reject_after_merge(repo, data, request['against'])
    from .history import instance_pointer
    pointer = instance_pointer(repo, data)
    require(pointer, '缺少完整审查根')
    parent = last_parent(repo, data, pointer)
    require(root.name == 'next' and str(root.parent) == parent['last'], '须从末次已验目录的 next 派发')
    left, head = sha(repo, request['against']), sha(repo, 'HEAD')
    paths, rows = recheck_paths(repo, left, head, data)
    require(rows, '无可审变化仅走材料检查，不造空 Recheck')
    return dict(pointer=pointer, parent=parent, left=left, head=head, paths=paths, rows=rows,
                parent_sha256=digest(parent.get('link') or pointer))


def parent_checked(parent, pointer):
    if parent.get('link'):
        return parent['link']['checked_head']
    return pointer['head']


def stamp_plan(plan, guard, request):
    plan.pop('plan_sha256', None)
    plan['purpose'] = 'verify_recheck'
    plan['recheck'] = dict(identity=request['identity'], left=guard['left'], head=guard['head'],
                           parent_sha256=guard['parent_sha256'], changes_sha256=digest(guard['rows']))
    plan['plan_sha256'] = digest(plan)
    return plan


def verified_root(root):
    return (root / 'recheck.json').is_file()


def verified_last(root):
    last = root
    while (last / 'repair').exists():
        last = last / 'repair'
        require(not last.is_symlink(), '修复目录不能是 symlink')
    return last


def protect_write(root):
    require(not verified_root(root), '不得覆盖已验 Recheck 目录')
    folder = root.parent
    while folder != folder.parent:
        if verified_root(folder):
            allowed = verified_last(folder) / 'next'
            require(root == allowed or allowed in root.parents, '不得覆盖已验 Recheck 目录')
            return
        folder = folder.parent


def inputs_digest(root):
    rows = []
    folder = root
    while True:
        files = ['plan.json', 'adjudications.json', *sorted(p.name for p in folder.glob('shard-*.json')),
                 *sorted(p.name for p in folder.glob('index-*.json')),
                 *sorted(p.name for p in folder.glob('boundary-*.json'))]
        rows.append([(name, read_json(folder / name)) for name in files if (folder / name).is_file()])
        if not (folder / 'repair').exists():
            break
        folder = folder / 'repair'
    return digest(rows)


def replay_links(repo, data, pointer, parent_dir, left, *, archived=False, links=None, proofs=None, prefix=False, origin=None):
    from .history import receipt_digest, rebuild
    from .verdicts import require_pass
    session = current_session(repo)
    stored = load_chain(repo, data, pointer, archived=archived)
    if prefix and links is not None:
        require(json_equal(stored['links'][:len(links)], links), 'Recheck 历史前缀不符')
        stored = dict(stored, links=links, links_sha256=digest(links))
    if links is not None:
        require(json_equal(stored['links'], links) and stored['links_sha256'] == digest(links), 'Recheck 链接摘要不符')
    chain = stored
    require(pointer.get('head') and pointer.get('last'), '合流父证据缺失')
    origin_last = pointer.get('origin_last', pointer['last'])
    origin_head = pointer['head']
    cursor_head, last_dir, report, record = origin_head, origin_last, None, None
    tip_head = read_json(Path(origin_last) / 'plan.json')['head']
    material_gap(repo, tip_head, origin_head, data, proofs=proofs)
    if last_dir == parent_dir:
        _gap_or_ordinary(repo, cursor_head, left, data, proofs=proofs)
        from .local_context import verify_run
        record, report = verify_run(repo, Path(origin_last), historical=True, aggregate=False)
        require_pass(report)
        return record, report, chain
    own = []
    for index, link in enumerate(chain['links']):
        require(link['identity'] == identity(repo, data) and link['root_sha256'] == chain['root_sha256'], 'Recheck 链接身份不符')
        expect_parent = chain['root_sha256'] if index == 0 else digest(chain['links'][index - 1])
        require(link['parent_sha256'] == expect_parent and link['purpose'] == 'verify_recheck', 'Recheck 链接顺序不符')
        initial = read_recorded_json(Path(link['root']) / 'plan.json', session, consumer='recheck_link')
        require(initial['left'] == link['left'] and initial['head'] == link['head']
                and initial['plan_sha256'] == link['plan_sha256'], 'Recheck 根端点不符')
        gap = reviewed_gap(repo, cursor_head, link['left'], data, proofs=proofs, frozen=initial['plan'])
        root, last = Path(link['root']), Path(link['last'])
        marker = read_recorded_json(root / 'recheck.json', session, consumer='recheck_link')
        require(type(marker.get('index')) is int and json_equal(marker, dict(identity=link['identity'], root_sha256=link['root_sha256'], index=index,
                               link_sha256=digest(link))), 'Recheck 标记与链接不符')
        checksum, found, tip = receipt_digest(root)
        require(str(found) == link['last'] and checksum == link['receipts_sha256'], 'Recheck 回执已变化')
        if session is not None:
            session.record_receipt_check(
                root, expected_last=link['last'], expected_sha256=link['receipts_sha256'],
                message='Recheck 回执已变化', consumer='recheck_link',
            )
        require(inputs_digest(root) == link['inputs_sha256'], 'Recheck 输入已变化')
        if origin is None:
            record, report = rebuild(repo, last, data, initial, checksum)
        else:
            from .replay import RecheckParent, replay_repair_ancestry
            if index == 0:
                base = initial.get('parent')
                require(isinstance(base, dict) and digest(base) == chain['root_sha256']
                        and json_equal(_parent_at(base, chain), pointer), '完整交付指针已失效')
                record, report = origin
            prior_links = chain['links'][:index]
            anchor = _parent_at(base, dict(chain, links=prior_links, links_sha256=digest(prior_links)))
            require(str(root.parent) == last_dir == anchor['last'] and root.name == 'next', 'Recheck 父链末端不符')
            require(tip['plan_sha256'] == link['last_plan_sha256'], 'Recheck 末层端点不符')
            outcome = replay_repair_ancestry(
                repo, last, session=session, historical=True, write_summary=False,
                recheck_parent=RecheckParent(anchor, record, report, gap),
            )
            record, report = outcome.record, outcome.report
        require_pass(report)
        require(record['plan'].get('purpose') == 'verify_recheck' or is_recheck(record), '普通 against 包不得追认为 Recheck')
        replay_windows(repo, root, data)
        require(record['head'] == link['review_head'], 'Recheck 末层端点不符')
        reviewed_gap(repo, link['review_head'], link['checked_head'], data, proofs=proofs, frozen=link)
        own.extend(reachable(repo, '--no-merges', link['checked_head'], '^' + link['left']))
        report = dict(report, local_commits=sorted(set(report.get('local_commits', ())) | set(own)))
        cursor_head, last_dir = link['checked_head'], link['last']
        nxt = Path(link['last']) / 'next'
        if not prefix and index == len(chain['links']) - 1:
            if nxt.is_dir() and (nxt / 'recheck.json').is_file():
                require(False, '末端 next 留有未计入的验收标记')
            if session is not None:
                session.record_absence('no_unrecorded_recheck', str(nxt / 'recheck.json'), consumer='recheck_link')
        if session is not None:
            session.record_edge(
                'recheck_link', str(root), str(root.parent),
                chain_path=str(chain_path(repo, data, chain['root_sha256'])),
                left=link['left'], review_head=link['review_head'], checked_head=link['checked_head'],
            )
        if last_dir == parent_dir:
            _gap_or_ordinary(repo, cursor_head, left, data, proofs=proofs)
            return record, report, chain
        if not (ancestor(repo, cursor_head, left) or ancestor(repo, left, cursor_head) or cursor_head == left):
            fail('材料区间不是祖先链', left=cursor_head, head=left, reason='not_ancestor',
                 next_action='回到原冻结范围恢复真实证据')
    require(last_dir == parent_dir, '必须从上一轮末次已验目录继续',
            details=dict(left=left, head=None, commit=None, path=None, missing_receipt=None,
                         reason='parent_dir', next_action='从末次已验目录的空 next 继续'))
    _gap_or_ordinary(repo, cursor_head, left, data, proofs=proofs)
    return record, report, chain


def replay_windows(repo, root, data):
    folder = root
    while True:
        saved = read_json(folder / 'plan.json')
        # 调用方已通过 verify_run 递归核实每层绑定。
        window_rows(repo, saved['left'], saved['head'], data, saved['plan'].get('recovery', {}).get('paths', ()))
        if not (folder / 'repair').exists():
            return
        folder = folder / 'repair'
        require(not folder.is_symlink(), '修复目录不能是 symlink')


def _gap_or_ordinary(repo, checked, left, data, *, proofs=None):
    if checked == left or ancestor(repo, checked, left):
        material_gap(repo, checked, left, data, proofs=proofs)
        return
    require(ancestor(repo, left, checked), 'Recheck 端点越过本次左端点')


def _merge_proofs(prior, extra):
    seen, rows = set(), []
    for item in [*(prior or []), *(extra or [])]:
        if item['head'] not in seen:
            seen.add(item['head'])
            rows.append(item)
    return rows


def freeze_parent(repo, data, base, *, proofs=None, frozen_snapshot=None, selected=None, replaced=None):
    from .record_publish import read_consistent

    def _run():
        chosen = [] if selected is not None else None
        result = _freeze_parent(
            repo, data, base, proofs=proofs, frozen_snapshot=frozen_snapshot, selected=chosen, replaced=replaced,
        )
        return result, chosen

    result, chosen = read_consistent(repo, _run)
    if selected is not None and chosen is not None:
        selected.extend(chosen)
    return result


def _freeze_parent(repo, data, base, *, proofs=None, frozen_snapshot=None, selected=None, replaced=None):
    bindings = {}
    from .history import instance_pointer, predecessor, verify_parent
    pred = predecessor(repo, data, base, current=frozen_snapshot)
    if pred and ('verification' in pred or 'replaced' in pred):
        initial = read_json(Path(pred['root']) / 'plan.json')
        snap = initial.get('review_snapshot') or {}
        require(all(k in snap for k in ('parent_sha256', 'review_rechecks', 'review_rechecks_sha256', 'material_proofs')),
                '合流父证据缺失')
        frozen = proofs if proofs is not None else snap['material_proofs']
        if 'replaced' in pred:
            from .history import receipt_digest
            checksum, last, _ = receipt_digest(Path(pred['root']))
            require(str(last) == pred['last'] and checksum == pred['receipts_sha256'], '重建前派发记录不符')
            session = current_session(repo)
            if session is not None:
                session.record_receipt_check(Path(pred['root']), expected_last=pred['last'], expected_sha256=pred['receipts_sha256'], message='重建前派发记录不符')
            parent_anchor = initial.get('parent')
            # 外层重选须验被替换轮的分片原件。回放该轮自身时只沿原父继续。
            check_replaced = replaced is not None and replaced != parent_anchor
            if check_replaced:
                verify_parent(repo, last, pred, base, data, proofs=frozen, frozen=frozen_snapshot)
                selected.append(pred)
            if parent_anchor:
                verify_parent(repo, Path(parent_anchor['last']), parent_anchor, snap['base'], data, proofs=frozen, frozen=snap)
                # 被替换轮回放时，实际复核的是它原来的父轮。
                if selected is not None and not check_replaced:
                    selected.append(parent_anchor)
            pointer = instance_pointer(repo, data)
            if pointer and snap['review_rechecks']:
                chain = load_chain(repo, data, pointer, archived=True)
                require(chain['links'] == snap['review_rechecks']
                        and chain['links_sha256'] == snap['review_rechecks_sha256'], '合流父证据已变化或丢失')
            return dict(parent_sha256=snap['parent_sha256'], review_rechecks=snap['review_rechecks'],
                        review_rechecks_sha256=snap['review_rechecks_sha256'], material_proofs=snap['material_proofs'], **({KEY: snap[KEY]} if KEY in snap else {}))
        start = pred['verification']['checked_head']
        extra = proofs_for_range(repo, start, base, data, proofs=proofs)
        # 父轮快照只覆盖冻结当时的证明；冻结后 consolidate 的转换用当前回执核验。
        gap_proofs = frozen if proofs is not None else _merge_proofs(frozen, extra)
        verify_parent(repo, Path(pred['last']), pred, base, data, proofs=gap_proofs, frozen=frozen_snapshot, bindings=bindings)
        if selected is not None:
            selected.append(pred)
        used = proofs if proofs is not None else _merge_proofs(snap['material_proofs'], extra)
        used = _merge_proofs(used, pred['verification'].get('material_proofs'))
        return dict(parent_sha256=snap['parent_sha256'], review_rechecks=[],
                    review_rechecks_sha256=digest([]), material_proofs=used, **bindings)
    pointer = instance_pointer(repo, data)
    if not pointer:
        return dict(parent_sha256=None, review_rechecks=[], review_rechecks_sha256=digest([]), material_proofs=[])
    chain = load_chain(repo, data, pointer)
    parent = last_parent(repo, data, pointer)
    if proofs is None:
        from .history import accepted_gap_left
        proofs = proofs_for_range(repo, accepted_gap_left(repo, data, pointer['head'], base), base, data)
    verify_parent(repo, Path(parent['last']), parent, base, data, proofs=proofs, frozen=frozen_snapshot, bindings=bindings)
    if selected is not None:
        selected.append(parent)
    return dict(parent_sha256=digest(pointer), review_rechecks=chain['links'],
                review_rechecks_sha256=chain['links_sha256'], material_proofs=proofs, **bindings)


def check_frozen_parent(repo, data, snap, *, anchor=None):
    from .materials import proof_path
    require(all(k in snap for k in ('parent_sha256', 'review_rechecks', 'review_rechecks_sha256', 'material_proofs')),
            '合流父证据缺失')
    require(snap.get('parent_sha256') is not None or snap.get('review_rechecks') == [], '合流父证据缺失')
    session = current_session(repo)
    for item in snap.get('material_proofs') or []:
        path = proof_path(repo, data, item['head'])
        require(path.is_file() and not path.is_symlink(), '合流父证据已变化或丢失')
        proof = read_json(path) if session is None else read_recorded_json(path, session, consumer='material_proof')
        require(digest(proof) == item['sha256'], '合流父证据已变化或丢失')
    selected = [] if anchor else None
    replaced = anchor if anchor and 'replaced' in anchor else None
    current = freeze_parent(repo, data, snap['base'], proofs=snap['material_proofs'], frozen_snapshot=snap, selected=selected, replaced=replaced)
    if selected is not None and selected != [anchor]:
        from .history import Evaluation, verify_parent
        with Evaluation().reading(independent=True):
            verify_parent(repo, Path(anchor['last']), anchor, snap['base'], data, proofs=snap['material_proofs'], frozen=snap)
        require(False, '合流父证据已变化或丢失')
    for key in ('parent_sha256', 'review_rechecks', 'review_rechecks_sha256', 'material_proofs', KEY):
        require(snap.get(key) == current.get(key), '合流父证据已变化或丢失')


@review_object_reads()
def accept_recheck(repo, root):
    from mdf_core.hub.envelope import snapshot
    from .history import instance_pointer, receipt_digest
    from .local_context import verify_run
    require(root.name != 'repair' and (root / 'plan.json').is_file(), 'stage recheck 只接受 Recheck 根目录')
    saved = read_json(root / 'plan.json')
    require(is_recheck(saved) and not saved.get('review_snapshot') and not saved.get('context_file'),
            'stage recheck 只接受这次 Recheck 根')
    data = locate(repo)[1]
    reject_after_merge(repo, data, saved['left'])
    stamp = snapshot(repo)
    head = sha(repo, 'HEAD')
    require(git_is_clean(repo), '验收需要 clean HEAD')
    pointer = instance_pointer(repo, data)
    require(pointer, '缺少完整审查根')
    chain = load_chain(repo, data, pointer)
    existing = root / 'recheck.json'
    saved_parent = saved.get('plan', {}).get('recheck', {}).get('parent_sha256')
    marker = read_json(existing) if existing.is_file() else None
    n = len(chain['links'])
    if marker is not None:
        require(type(marker.get('index')) is int and 0 <= marker['index'] <= n, 'Recheck 标记序号不符')
    if marker is not None and marker['index'] < n:
        link = chain['links'][marker['index']]
        require(saved_parent == link['parent_sha256'] and link['root'] == str(root), 'Recheck 父链末端不符')
    else:
        parent_round = last_parent(repo, data, pointer)
        require(saved['parent'] == parent_round and saved_parent == digest(parent_round.get('link') or pointer),
                'Recheck 父链末端不符')
        require(str(root.parent) == parent_round['last'], '须从末次已验目录的 next 验收')
    last = verified_last(root)
    last_saved = read_json(last / 'plan.json')
    record, report = verify_run(repo, last, historical=marker is not None or last_saved['head'] != head,
                                aggregate=marker is None)
    from .verdicts import require_pass
    require_pass(report)
    prior = chain['links'][marker['index']] if marker and marker['index'] < n else None
    tail = reviewed_gap(repo, record['head'], head, data, frozen=prior)
    index = marker['index'] if marker is not None else n
    parent = digest(pointer) if not index else digest(chain['links'][index - 1])
    checksum, found, tip = receipt_digest(root)
    link = dict(identity=identity(repo, data), root_sha256=digest(pointer), parent_sha256=parent, purpose='verify_recheck',
                left=saved['left'], head=saved['head'], review_head=record['head'], checked_head=head,
                root=str(root), last=str(found), plan_sha256=saved['plan_sha256'], last_plan_sha256=tip['plan_sha256'],
                receipts_sha256=checksum, inputs_sha256=inputs_digest(root),
                proofs=proofs_for_range(repo, record['head'], head, data), **tail)
    if index < n:
        require(chain['links'][index] == link, '已验 Recheck 链接不符')
    expected = dict(identity=link['identity'], root_sha256=link['root_sha256'], index=index,
                  link_sha256=digest(link))
    require(snapshot(repo) == stamp and sha(repo, 'HEAD') == head and git_is_clean(repo), '验收期间现场变化')
    if marker is None:
        write_json(existing, expected)
    else:
        require(marker == expected, '已验 Recheck 标记不符')
        if index < n:
            return dict(valid=True, root=str(root), last=str(found), review_head=record['head'],
                        checked_head=head, link_sha256=digest(link))
    links = [*chain['links'], link]
    write_json(chain_path(repo, data, digest(pointer)),
               dict(chain, links=links, links_sha256=digest(links)))
    return dict(valid=True, root=str(root), last=str(found), review_head=record['head'],
                checked_head=head, link_sha256=digest(link))


def ordinary_tail(repo, checked, head, data, plan, reviewed):
    from .rule_review import check_rule, ordinary_changes
    require(ancestor(repo, checked, head), '完整轮须覆盖末次已验端点以来的变化')
    covered = {p for slot in plan['slots'] for p in slot['paths']}
    for tip, base, items in ordinary_changes(repo, checked, head):
        rules = rule_paths(repo, base) | rule_paths(repo, tip)
        for path, row in sorted(items.items()):
            if (tip, path) in reviewed:
                continue
            if path in rules:
                check_rule(repo, plan, tip, base, path, row, checked, head)
            elif path not in covered and not proven_material(repo, base, tip, path, row, data, checked, head):
                fail('材料区间夹带其他文件', left=checked, head=head, commit=tip, path=path,
                     reason='uncovered', next_action='普通完整增量须覆盖 Recheck 之后的非材料变化')
