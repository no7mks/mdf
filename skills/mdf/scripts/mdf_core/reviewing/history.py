"""本机已验目录定位、逐段衔接与合流验收。指针不替代实际回放。"""
import os
import re
from contextlib import contextmanager
from contextvars import ContextVar
from copy import deepcopy
from pathlib import Path

from mdf_core.hub.envelope import snapshot
from mdf_core.lifecycle.delivery_state import digest, locate, read_json, write_json
from mdf_core.workspace.gitutil import git_common_dir, git_is_clean, review_object_reads
from mdf_core.workspace.merge_policy import ancestor
from .attempt import check_binding, delivery_at, identity, previous, states
from .evidence import current_session, json_equal, pause_session, read_recorded_json, validate_before_stamps
from .materials import MATERIAL, material_gap
from .design_reviews import reviewed_gap
from .report import require
from .worktree import git, sha


def receipt_digest(root, *, pending_stamps=None):
    session = current_session()
    rows = []
    while True:
        require(not root.is_symlink(), '修复目录不能是 symlink')
        if session is not None:
            session.record_dir_identity(root, consumer='receipt_files')
        record = read_recorded_json(root / 'plan.json', session, consumer='receipt_files')
        reports_dir = root / 'reports'
        report_paths = sorted(reports_dir.glob('*.json'))
        page_paths = sorted(root.glob('boundary-*.json'))
        reports = [(p.name, read_recorded_json(p, session, consumer='receipt_files', pending_stamps=pending_stamps), p.stat().st_mtime_ns)
                   for p in report_paths]
        pages = [(p.name, read_recorded_json(p, session, consumer='receipt_files')) for p in page_paths]
        if session is not None:
            session.record_dir_members(reports_dir, '*.json', [p.name for p in report_paths], consumer='receipt_files')
            session.record_dir_members(root, 'boundary-*.json', [p.name for p in page_paths], consumer='receipt_files')
        from .verdicts import NAME as VERDICT_NAME, revisions
        verdict_rows = revisions(root)
        if session is not None:
            verdict_path = root / VERDICT_NAME
            if verdict_path.exists():
                session.record_file(verdict_path, consumer='receipt_files')
            else:
                session.record_absence('no_adjudications', str(verdict_path), consumer='receipt_files')
        rows.append([record['plan_sha256'], pages, reports, verdict_rows])
        repair_dir = root / 'repair'
        require(not repair_dir.is_symlink(), '修复目录不能是 symlink')
        if not repair_dir.exists():
            if session is not None:
                session.record_absence('no_repair', str(repair_dir), consumer='receipt_files')
            return digest(rows), root, record
        root = repair_dir


def pointer_file(repo, data):
    return git_common_dir(repo) / 'mdf/review-runs' / (digest(identity(repo, data)) + '.json')


def instance_pointer(repo, data):
    from .record_publish import read_consistent, recovery_pointer_override
    path = pointer_file(repo, data)
    session = current_session(repo)
    overridden, override_val = recovery_pointer_override(repo, path)
    if overridden:
        if session is not None:
            require(not path.is_symlink(), f'{path} 不得为 symlink')
            if path.is_file():
                stamp = session.record_file(path, consumer='pointer')
                session.set_pointer_state(path, stamp)
            else:
                session.record_absence('pointer_absent', str(path), consumer='pointer')
                session.set_pointer_state(path, None)
        return override_val

    def _read():
        if session is not None:
            require(not path.is_symlink(), f'{path} 不得为 symlink')
            if path.is_file():
                value = read_json(path)
                stamp = session.record_file(path, consumer='pointer')
                session.set_pointer_state(path, stamp)
                return value
            session.record_absence('pointer_absent', str(path), consumer='pointer')
            session.set_pointer_state(path, None)
            return None
        return read_json(path) if path.is_file() else None

    return read_consistent(repo, _read)


def accepted(root):
    session = current_session()
    verif_path = root / 'verification.json'
    value = read_recorded_json(verif_path, session, consumer='accepted_verification')
    checksum, last, tip = receipt_digest(root)
    require(isinstance(value, dict) and value.get('receipts_sha256') == checksum and value.get('review_head') == tip['head'],
            f'上一轮合流回执已变化 {root}')
    if session is not None:
        stamp = session._files.get(str(verif_path))
        if stamp is not None:
            session.record_bound_file(
                verif_path,
                expected_sha256=stamp[5],
                stamp=stamp,
                message='上一轮合流回执已变化',
                consumer='accepted_verification',
            )
        session.record_receipt_check(root, expected_last=str(last), expected_sha256=value['receipts_sha256'], message='上一轮合流回执已变化')
    return dict(root=str(root), last=str(last), verification=value)


def _accepted_link(result):
    return dict(run_dir=result['root'], plan_sha256=result['verification']['plan_sha256'],
                verified_sha256=digest(result['verification']))


def _merge_chain(repo, state, done):
    session = current_session(repo)
    link = previous(state) if done else state.get('previous_review')
    if not link:
        return ()
    # 每次从真实 state 选入口。候选顺序按完整入边区分，不保存对 left 的判权结果。
    shared = session is not None and session.two_pass
    if shared:
        binding = digest(link)
        if binding in session.merge_candidates:
            return session.merge_candidates[binding]
    links = session.merge_links if shared else {}
    rows, seen = [], set()
    while link and link.get('run_dir') not in seen:
        name = link['run_dir']
        seen.add(name)
        if name not in links:
            result = accepted(Path(name))
            require(result['verification'].get('plan_sha256') == link['plan_sha256']
                    and link['verified_sha256'] == digest(result['verification']), f'已验合流指纹不符 {name}')
            end, actual = result['verification']['checked_head'], _accepted_link(result)
            parent = read_recorded_json(Path(result['root']) / 'plan.json', session, consumer='integration_bound').get('parent') or {}
            prior = _accepted_link(parent) if 'verification' in parent else None
            links[name] = end, actual, prior
        else:
            # 相同目录可由另一状态或另一父边引用，须独立核对入边指纹。
            end, actual, prior = links[name]
            require(actual['plan_sha256'] == link['plan_sha256'] and actual['verified_sha256'] == link['verified_sha256'],
                    f'已验合流指纹不符 {name}')
        rows.append((end, actual))
        link = prior
    ordered = tuple(rows)
    if shared:
        session.merge_candidates[binding] = ordered
    return ordered


def accepted_gap_left(repo, data, checked, left):
    start = checked
    for _, _, item, done in states(repo, data):
        head = item.get('unbound_head') or (done if done and not previous(item) else None)
        if head and ancestor(repo, start, head) and ancestor(repo, head, left):
            start = head
    return start


def predecessor(repo, data, left, *, current=None):
    from .record_publish import read_consistent
    return read_consistent(repo, lambda: _predecessor(repo, data, left, current=current))


def _predecessor(repo, data, left, *, current=None):
    candidates = []
    session = current_session(repo)
    for _, _, state, done in states(repo, data):
        if not done and state.get('superseded'):
            snap = state.get('review_snapshot') or {}
            if snap.get('base') == left:
                link = state['superseded']
                root = Path(link['run_dir'])
                checksum, last, _ = receipt_digest(root)
                require(read_json(root / 'plan.json')['plan_sha256'] == link['plan_sha256'], '重建前派发记录不符')
                return dict(root=str(root), last=str(last), replaced=link, receipts_sha256=checksum)
        for end, link in _merge_chain(repo, state, done):
            # 空增量的 checked_head 可与自身 base 相同；回放时排除当前记录，保留其他同端点前驱。
            if current is not None:
                saved = read_recorded_json(Path(link['run_dir']) / 'plan.json', session, consumer='integration_bound')
                if json_equal(saved.get('review_snapshot'), current):
                    continue
            if ancestor(repo, end, left):
                candidates.append((end, link))
    if candidates:
        end, link = candidates[0]
        for tip, item in candidates[1:]:
            if ancestor(repo, end, tip):
                end, link = tip, item
        return accepted(Path(link['run_dir']))
    value = instance_pointer(repo, data)
    for _, _, state, done in states(repo, data):
        if not done and state.get('review_snapshot'):
            require(state['review_pointer'] == (digest(value) if value else None), '完整审查指针已变化或丢失')
    if value:
        from .rechecks import last_parent
        frozen = any(not done and state.get('review_snapshot') for _, _, state, done in states(repo, data))
        return last_parent(repo, data, value, archived=frozen)
    return value


def manual_baseline(repo, data, left):
    folder, _ = delivery_at(repo, left, data)
    text = git(repo, 'show', f'{left}:{folder}/code-review.md').stdout
    steps = git(repo, 'show', f'{left}:{folder}/objectives.md').stdout
    from mdf_core.foundation.errors import MDFError
    from mdf_core.lifecycle.objectives import parse_items, unique
    try:
        checked = unique(parse_items(steps), 'code-review')['checked']
    except MDFError as exc:
        require(False, f'须补齐已闭合的审查终稿与清单：{exc}')
    require(checked and closed_report(text), '须补齐已闭合的审查终稿与清单')


def closed_report(text):
    sections = {}
    current = None
    for raw in text.splitlines():
        line = re.sub(r'^[-*]\s+', '', raw.strip()).replace('**', '')
        label = re.fullmatch(r'(?:#{1,6}\s+)?(结论|已采纳|未解决)(?:问题|项)?(?:清单)?\s*[:：]?\s*(.*)', line)
        if label:
            current, line = label.groups()
            if current in sections:
                return False
            sections[current] = []
        elif line.startswith('#'):
            current = None
        if line and current:
            sections[current].append(line.rstrip('。.'))
    conclusion = sections.get('结论', [])
    unresolved = sections.get('未解决', [])
    return bool(conclusion and re.match(r'^(?:审查)?通过(?:$|[，,。 ])', conclusion[0]) and sections.get('已采纳')
                and len(unresolved) == 1 and re.fullmatch(r'无|为空|0\s*项|\[\]', unresolved[0]))


_evaluation = ContextVar('history_evaluation', default=None)


class Evaluation:
    """只在同一历史取证阶段共享重建。授权选父、衔接证明与绑定仍逐边检查。"""

    def __init__(self):
        self.nodes = {}
        self.active = set()
        self.shared = False
        self.dependencies = {}
        self.visiting = set()

    @contextmanager
    def reading(self, *, independent=False):
        if not independent and _evaluation.get() is not None:
            yield
            return
        token = _evaluation.set(self)
        try:
            if independent:
                with pause_session(), review_object_reads(fresh=True):
                    yield
            elif current_session() is not None:
                yield
            else:
                with review_object_reads(fresh=True):
                    yield
        finally:
            _evaluation.reset(token)

    def evidence(self):
        # 现行账本和历史端点的账本可合法不同。各自独立重建后只比较原件和回放结果。
        return {key: [(initial, checksum, result) for (_, initial, checksum, _), result in rows]
                for key, rows in self.nodes.items()}

    def dependency(self, repo, root, anchor, data, proofs, snap):
        # 相同子轮再入时仍验当前入边，已展开的出边仅在完整输入相同时合并。
        key = repo, root
        source = anchor, data, proofs, snap, os.environ.copy()
        if source in self.dependencies.get(key, ()):
            self.shared = True
            return
        require(key not in self.visiting, f'上轮修复链不完整 {root}')
        self.visiting.add(key)
        try:
            verify_parent(repo, Path(anchor['last']), anchor, snap['base'], data, proofs=proofs, frozen=snap)
            self.dependencies.setdefault(key, []).append(deepcopy(source))
        finally:
            self.visiting.remove(key)

    def rebuild(self, repo, last, data, initial, checksum):
        from .local_context import verify_run
        # 调用者已逐边核过原件、端点和证明。回放只依赖这里的实参和现场，
        # 不消费边上的 proofs、prefix 或 bindings。只处理原目录、非汇总的历史轮。
        key = repo, last
        source = data, initial, checksum, os.environ.copy()
        for prior, result in self.nodes.get(key, ()):
            if prior == source:
                self.shared = True
                return deepcopy(result)
        session = current_session(repo)
        node_key = ('history.node', os.path.abspath(repo), str(last), digest([data, initial, checksum]))
        if session is not None and session.two_pass:
            cached = session.verified_node(node_key)
            if cached is not None:
                self.shared = True
                self.nodes.setdefault(key, []).append((deepcopy(source), deepcopy(cached)))
                return cached
        require(key not in self.active, f'上轮修复链不完整 {last}')
        self.active.add(key)
        try:
            result = verify_run(repo, last, historical=True, aggregate=False)
            if session is not None and session.two_pass:
                session.remember_node(node_key, result)
            self.nodes.setdefault(key, []).append((deepcopy(source), deepcopy(result)))
            return result
        finally:
            self.active.remove(key)


def rebuild(repo, last, data, initial, checksum):
    stage = _evaluation.get()
    if stage is not None:
        return stage.rebuild(repo, last, data, initial, checksum)
    session = current_session(repo)
    if session is not None and session.two_pass:
        node_key = ('history.node', os.path.abspath(repo), str(last), digest([data, initial, checksum]))
        cached = session.verified_node(node_key)
        if cached is not None:
            return cached
        from .local_context import verify_run
        result = verify_run(repo, last, historical=True, aggregate=False)
        return session.remember_node(node_key, result)
    from .local_context import verify_run
    return verify_run(repo, last, historical=True, aggregate=False)


def verify_parent(repo, parent, anchor, left, data, *, proofs=None, prefix=False, frozen=None, bindings=None):
    args = repo, parent, anchor, left, data
    opts = dict(proofs=proofs, prefix=prefix, frozen=frozen, bindings=bindings)
    if _evaluation.get() is not None or not anchor or 'replaced' in anchor or 'verification' not in anchor:
        return _parent(*args, **opts)

    first = Evaluation()
    with first.reading():
        result = _parent(*args, **opts)
    session = current_session(repo)
    if not first.shared or (session is not None and session.two_pass):
        return result
    second = Evaluation()
    if bindings is not None:
        opts['bindings'] = {}
    with second.reading(independent=True):
        checked = _parent(*args, **opts)
    require(first.evidence() == second.evidence() and json_equal(result, checked) and json_equal(bindings, opts['bindings']),
            '审查计划或快照漂移')
    return checked


def _parent(repo, parent, anchor, left, data, *, proofs, prefix, frozen, bindings):
    from .verdicts import require_pass
    require(anchor and str(parent) == anchor['last'], '必须从上一轮末次已验目录继续',
            details=dict(left=left, head=None, commit=None, path=None, missing_receipt=None,
                         reason='parent_dir', next_action='从末次已验目录的空 next 继续'))
    if 'replaced' not in anchor:
        checked = (anchor.get('verification') or anchor.get('link') or {}).get('checked_head') or anchor['head']
        gap = reviewed_gap(repo, accepted_gap_left(repo, data, checked, left), left, data, proofs=proofs,
                           frozen=frozen if bindings is not None else frozen or {})
        if bindings is not None:
            bindings.update(gap)
        left = checked
    if 'replaced' in anchor:
        root = Path(anchor['root'])
        checksum, last, tip = receipt_digest(root)
        require(last == parent, f'上轮修复链不完整 {root}')
        initial = read_json(root / 'plan.json')
        require(anchor['receipts_sha256'] == checksum and initial['left'] == left and initial.get('review_snapshot')
                and initial['plan_sha256'] == anchor['replaced']['plan_sha256'], '前一尝试已变化')
        session = current_session(repo)
        if session is not None:
            session.record_receipt_check(root, expected_last=str(last), expected_sha256=anchor['receipts_sha256'], message='前一尝试已变化')
        from .superseded import recover
        record, report = recover(repo, root, last, anchor['replaced'])
        return record, report, initial['plan']['history_verified']
    if 'verification' in anchor:
        root = Path(anchor['root'])
        checksum, last, tip = receipt_digest(root)
        require(last == parent, f'上轮修复链不完整 {root}')
        initial = read_json(root / 'plan.json')
        verification = anchor['verification']
        require(accepted(root) == {k: anchor[k] for k in ('root', 'last', 'verification')} and initial.get('review_snapshot'),
                '合流父轮验收不符')
        end = verification['checked_head']
        expected = verification_result(root, end)
        if 'material_proofs' in verification:
            expected['material_proofs'] = verification['material_proofs']
        tail = verification.get('material_proofs')
        expected.update(reviewed_gap(repo, tip['head'], end, data, proofs=tail if tail is not None else proofs, frozen=verification))
        require(verification == expected, '历史合流验收已失效')
        verified = initial['plan']['history_verified']
        snap = initial.get('review_snapshot') or {}
        require(all(k in snap for k in ('parent_sha256', 'review_rechecks', 'review_rechecks_sha256', 'material_proofs')),
                '合流父证据缺失')
        parent_anchor = initial.get('parent')
        frozen = proofs if proofs is not None else snap.get('material_proofs')
        if parent_anchor:
            _evaluation.get().dependency(repo, root, parent_anchor, data, frozen, snap)
        else:
            require(snap.get('parent_sha256') is None and snap.get('review_rechecks') == [], '合流父证据缺失')
        record, report = rebuild(repo, last, data, initial, checksum)
        require_pass(report)
        return record, report, verified
    from .rechecks import replay_links
    source = anchor
    origin_root = Path(source.get('origin_root', source['root']))
    require(all(source[k] == v for k, v in identity(repo, data).items()), f'完整交付指针已失效 {origin_root}')
    session = current_session(repo)
    with validate_before_stamps(session) as pending:
        checksum, last, tip = receipt_digest(origin_root, pending_stamps=pending)
        initial = read_json(origin_root / 'plan.json')
        origin_receipts = source.get('origin_receipts_sha256', source['receipts_sha256'])
        origin_last_plan = source.get('origin_last_plan_sha256', source['last_plan_sha256'])
        require(origin_receipts == checksum and origin_last_plan == tip['plan_sha256']
                and source['plan_sha256'] == initial['plan_sha256'], f'完整交付指针已失效 {origin_root}')
    if session is not None:
        session.record_receipt_check(origin_root, expected_last=str(last), expected_sha256=origin_receipts, message='完整交付指针已失效')
    request = initial['request']
    require(not request['single'] and not request['against'] and request['frozen'] is None, '局部审查不得作为完整根')
    verified = initial['left'] == data['start_commit'] or initial.get('complete_history', False)
    record, report = rebuild(repo, last, data, initial, checksum)
    require_pass(report)
    links = source.get('rechecks') or []
    if links:
        # 补写汇总后的独立复核也已验完整根。仅沿本轮直接前驱推进，不跨确认复用节点。
        direct = (session is not None and (session.two_pass or session.phase == 'post_summary')
                  and proofs is None and _evaluation.get() is None)
        if direct:
            require(str(last) == source.get('origin_last'), f'上轮修复链不完整 {origin_root}')
        record, report, _ = replay_links(repo, data, source, str(parent), left, archived=True, links=links,
                                         proofs=proofs, prefix=prefix, origin=(record, report) if direct else None)
        return record, report, verified
    if not prefix:
        marker = parent / 'next/recheck.json'
        require(not marker.is_symlink() and not marker.exists(), '末端 next 留有未计入的验收标记')
        session = current_session(repo)
        if session is not None:
            session.record_absence('no_unrecorded_recheck', str(marker), consumer='full_root')
    require(str(last) == str(parent), f'上轮修复链不完整 {origin_root}')
    material_gap(repo, tip['head'], source['head'], data, proofs=proofs)
    return record, report, verified


def verification_result(root, head):
    initial = read_json(root / 'plan.json')
    checksum, _, last = receipt_digest(root)
    result = dict(valid=True, base=initial['left'], review_head=last['head'], checked_head=head, plan_sha256=initial['plan_sha256'],
                  history_verified=initial['plan']['history_verified'], receipts_sha256=checksum)
    return result


def unverified_layer(root, folder, state):
    session = current_session()
    previous = root / 'verification.json'
    if not previous.exists():
        if session is not None:
            require(not previous.is_symlink(), f'{previous} 不得为 symlink')
            session.record_absence('verification_absent', str(previous), consumer='accepted_verification')
        return not state.get('checked_review')
    checked = read_recorded_json(previous, session, consumer='accepted_verification')
    require(isinstance(checked, dict) and state.get('checked_review') == digest(checked), '原合流验收记录漂移')
    if session is not None:
        stamp = session._files.get(str(previous))
        if stamp is not None:
            session.record_bound_file(
                previous,
                expected_sha256=stamp[5],
                stamp=stamp,
                message='原合流验收记录漂移',
                consumer='accepted_verification',
            )
    return checked.get('review_head') != read_recorded_json(folder / 'plan.json', session, consumer='repair')['head']


def verify_integration(repo, root, head, *, replay=False, retry_check=None):
    from .local_context import verify_run, write
    initial = read_json(root / 'plan.json')
    require(initial.get('review_snapshot') and not initial['context_file'], '只接受本轮本地合流根目录')
    attempt = check_binding(repo, root, initial)
    stamp = snapshot(repo)

    def check_scene():
        require(sha(repo, 'HEAD') == head, '验收期间 HEAD 变化')
        if replay and retry_check and initial['review_snapshot']['kind'] == 'catch-up':
            retry_check()
        else:
            require(git_is_clean(repo), '验收需要 clean HEAD')

    check_scene()
    last = root
    while (last / 'repair').exists():
        last = last / 'repair'
        require(not last.is_symlink(), '修复目录不能是 symlink')
    data = locate(repo)[1]
    from .rechecks import check_frozen_parent
    snap = initial['review_snapshot']
    # 下方 verify_run 从原件重建，并在授权时再次独立选父。
    with Evaluation().reading(independent=True):
        check_frozen_parent(repo, data, snap)
    first = not replay and unverified_layer(root, last, attempt[1])
    record, report = verify_run(repo, last, historical=True, aggregate=first)
    from .verdicts import require_pass
    require_pass(report)
    previous_result = read_json(root / 'verification.json') if (root / 'verification.json').exists() else None
    result = verification_result(root, head)
    result.update(reviewed_gap(repo, record['head'], head, data, frozen=previous_result))
    from .materials import proofs_for_range
    tail = proofs_for_range(repo, record['head'], head, data)
    if tail:
        result['material_proofs'] = tail
    check_scene()
    require(attempt == check_binding(repo, root, initial) and snapshot(repo) == stamp, '验收期间现场变化')
    if replay:
        require(read_json(root / 'verification.json') == result, '须按当前 HEAD 重新验收合流回执')
    else:
        from .superseded import remember
        write(root / 'verification.json', result)
        remember(repo, root, initial, verified=True)
    return result
