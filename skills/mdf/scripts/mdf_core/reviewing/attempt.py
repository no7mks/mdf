"""由 lifecycle 写入的本机合流尝试。只允许 Core 由活态记录授权一次绑定。"""
import json
from pathlib import Path

from mdf_core.lifecycle.delivery_state import digest, locate, read_json, write_json
from mdf_core.lifecycle.incremental_plan import build_plan, target_refs
from mdf_core.workspace.gitutil import current_branch
from .evidence import current_session, json_equal, read_recorded_json
from .report import require
from .worktree import git, sha


def identity(repo, data):
    session = current_session(repo)
    if session is not None:
        return session.live_identity(data, lambda: _identity(repo, data), consumer='attempt.identity')
    return _identity(repo, data)


def _identity(repo, data):
    branch = data['branch']
    instance = git(repo, 'config', '--local', '--get', f'branch.{branch}.mdf-instance', check=False).stdout.strip()
    if not instance:
        ledger = f"changes/unreleased/{data['slug']}/delivery.json"
        instance = git(repo, 'log', '-1', '--format=%H', '--diff-filter=A', '--', ledger).stdout.strip()
    require(instance, '缺少已提交的交付身份')
    return dict(branch=branch, instance=instance, start=data['start_commit'])


def delivery_at(repo, head, data):
    session = current_session(repo)
    if session is not None:
        return session.delivery_at(head, data, lambda: _delivery_at(repo, head, data), consumer='attempt.delivery_at')
    return _delivery_at(repo, head, data)


def _delivery_at(repo, head, data):
    from mdf_core.lifecycle.roster import require_roster
    from mdf_core.foundation.textutil import stable_semver
    for folder in ('changes/unreleased', 'changes'):
        name = f"{folder}/{data['slug']}"
        raw = git(repo, 'show', f'{head}:{name}/delivery.json', check=False)
        if not raw.returncode:
            fixed = json.loads(raw.stdout)
            require(all(fixed[k] == data[k] for k in ('branch', 'slug', 'start_commit')), '历史交付身份不符')
            fixed['roster'] = require_roster(fixed['roster'])
            return name, fixed
    if data['branch'].startswith('hotfix/') and stable_semver(data['slug']) is None:
        from mdf_core.lifecycle.hotfix_version import delivery_record
        record = delivery_record(repo, data['branch'], ref=head)
        if record:
            path, fixed = record
            require(all(fixed.get(k) == data[k] for k in ('branch', 'slug', 'start_commit')), '历史交付身份不符')
            fixed['roster'] = require_roster(fixed['roster'])
            return path.rsplit('/', 1)[0], fixed
    require(False, '历史交付材料缺失')


def remote_of(state):
    return state.get('target_head', state.get('remote'))


def begin(repo, path, state, remote, head):
    # 必须在 merge 前持久化，冲突续办仅认可同一尝试的有序双亲。
    state['merge_input'] = dict(before=head, other=remote)
    write_json(path, state)


def inputs(repo, data, state, head):
    old = state.get('review_snapshot')
    if old and old['head'] == head and old['base'] == state['base'] and state['review_remote'] == remote_of(state):
        return old['target_ref_oids']
    return target_refs(repo, data, head)


def freeze_attempt(repo, path, kind, state, data, plan, refs):
    expected = dict(state)
    if state.get('review_snapshot'):
        require('review_bound' in state and bool(state.get('review_binding')) == state['review_bound']
                and state.get('snapshot_sha256') == digest(state['review_snapshot']), '合流重入时原绑定或快照受损')
    state.setdefault('review_bound', False)
    head = plan['head']
    merge = None
    pair = state.get('merge_input')
    if pair and pair['other'] == remote_of(state):
        if git(repo, 'show', '-s', '--format=%P', head).stdout.split() == [pair['before'], pair['other']]:
            merge = dict(pair, commit=head)
    snap = dict(kind=kind, **identity(repo, data), base=state['base'], head=head,
                target_ref_oids=refs, merge=merge, review_sha256=digest(plan['review']))
    from .rechecks import check_frozen_parent, freeze_parent
    old = state.get('review_snapshot')
    if old:
        require(all(k in old for k in ('parent_sha256', 'review_rechecks', 'review_rechecks_sha256', 'material_proofs')),
                '合流父证据缺失')
        parent_fields = {k: old[k] for k in ('parent_sha256', 'review_rechecks', 'review_rechecks_sha256', 'material_proofs')}
        if 'design_rule_reviews' in old:
            parent_fields['design_rule_reviews'] = old['design_rule_reviews']
        snap.update(parent_fields)
        check_frozen_parent(repo, data, snap)
    else:
        snap.update(freeze_parent(repo, data, state['base']))
    if old and old['head'] == head and state['review_remote'] == remote_of(state):
        require(old == snap, '原合流证据发生漂移')
    elif state.get('review_bound'):
        # 新增合流或实现从原基线重新覆盖，保留上一次派发和已发现问题。
        require(state.get('review_binding'), '原合流绑定缺失')
        from .superseded import freeze
        state['superseded'] = freeze(state)
        state['review_bound'] = False
    if not old:
        from .history import instance_pointer
        pointer = instance_pointer(repo, data)
        state['review_pointer'] = digest(pointer) if pointer is not None else None
    state.update(review_snapshot=snap, review_remote=remote_of(state), snapshot_sha256=digest(snap))
    require(read_json(path) == expected and sha(repo, 'HEAD') == head, '合流期间 HEAD 漂移')
    write_json(path, state)
    return snap


def states(repo, data):
    from mdf_core.lifecycle import catchup, target_integration
    session = current_session(repo)
    for kind, module, done in [('catch-up', catchup, 'completed_head'), ('incremental-integration', target_integration, 'accepted_head')]:
        path = module.state_path(repo, data['branch'])
        if path.is_file():
            value = read_recorded_json(path, session, consumer='integration_bound')
            yield path, kind, value, value.get(done)
        elif session is not None:
            require(not path.is_symlink(), f'{path} 不得为 symlink')
            session.record_absence('attempt_state_absent', str(path), consumer='integration_bound')


def active(repo, data):
    if not data:
        return None
    pending = [(p, kind, s) for p, kind, s, done in states(repo, data) if not done and (s.get('review_snapshot') or s.get('review_bound'))]
    require(len(pending) <= 1, '有多个待验合流尝试')
    if not pending:
        return None
    path, kind, state = pending[0]
    snap = state.get('review_snapshot')
    require(snap and digest(snap) == state.get('snapshot_sha256') and snap['kind'] == kind and state['base'] == snap['base'] and state['review_remote'] == remote_of(state)
            and current_branch(repo) == data['branch'] and all(snap[k] == v for k, v in identity(repo, data).items()), '合流尝试不符')
    if snap['merge']:
        require(snap['merge']['other'] == remote_of(state) and snap['merge'] == dict(state['merge_input'], commit=snap['head']),
                '合流对端不符')
    require(bool(state.get('review_binding')) == bool(state.get('review_bound')), '合流绑定残缺')
    return path, state


def authorize(repo, data, review, left, head, saved=None, *, observed=None, anchor=None):
    current = None
    if saved is None:
        current = active(repo, data)
        snap = current[1]['review_snapshot'] if current else None
    else:
        snap = saved.get('review_snapshot')
    if not snap:
        return None
    require(snap['base'] == left and snap['head'] == head and digest(review) == snap['review_sha256']
            and all(snap[k] == v for k, v in identity(repo, data).items()), '冻结合流范围或身份不符')
    refs = snap['target_ref_oids']
    require(all(sha(repo, oid) == oid for oid in refs.values()), '冻结 ref 对象不符')
    _, fixed = delivery_at(repo, head, data)
    actual = build_plan(repo, None, fixed, left, explicit_head=head, ref_oids=refs)
    require(actual['review'] == review, '冻结合流证据与 Git 不符')
    from .rechecks import check_frozen_parent
    session = current_session(repo)
    if observed is None or (session is not None and session.two_pass):
        check_frozen_parent(repo, data, snap, anchor=anchor)
    else:
        from .history import Evaluation
        confirmation = Evaluation()
        with confirmation.reading(independent=True):
            check_frozen_parent(repo, data, snap, anchor=anchor)
        require(confirmation.evidence() == observed.evidence(), '合流父证据已变化或丢失')
    if session is not None:
        session.record_edge(
            'integration_bound', f'{left}..{head}', anchor['last'] if anchor else None,
            historical=saved is not None,
            attempt_path=str(current[0]) if current else None,
            left=left, head=head, branch=data['branch'], slug=data['slug'], start=data['start_commit'],
            ref_oids=tuple(sorted(set(refs.values()))),
        )
    return snap


def binding(root, record):
    snap = record.get('review_snapshot')
    return dict(run_dir=str(root), plan_sha256=record['plan_sha256'], parent_plan_sha256=record['plan']['parent_plan_sha256'],
                snapshot_sha256=digest(snap) if snap else None)


def check_binding(repo, root, record):
    session = current_session(repo)
    data = session.live_locate(lambda: locate(repo), consumer='attempt.check_binding')[1] if session is not None else locate(repo)[1]
    attempt = active(repo, data)
    require(attempt and json_equal(attempt[1]['review_snapshot'], record['review_snapshot'])
            and json_equal(attempt[1].get('review_binding'), binding(root, record)), '当前合流绑定与派发不符')
    return attempt


def complete_bound(repo, path, state, head, remote, *, retry_check=None):
    require(read_json(path) == state, '完成前 pending 发生变化')
    if 'review_snapshot' in state:
        require('review_bound' in state and state.get('snapshot_sha256') == digest(state['review_snapshot']), '本轮绑定状态残缺')
        from .rechecks import check_frozen_parent
        if state.get('review_bound'):
            from .history import Evaluation
            with Evaluation().reading(independent=True):
                check_frozen_parent(repo, locate(repo)[1], state['review_snapshot'])
        else:
            check_frozen_parent(repo, locate(repo)[1], state['review_snapshot'])
    if not (state.get('review_bound') or state.get('review_binding') or state.get('superseded')):
        return
    from .history import verify_integration
    require(state.get('review_bound') and state.get('review_binding') and state['review_remote'] == remote, '本轮合流须完成绑定复核')
    root = Path(state['review_binding']['run_dir'])
    result = verify_integration(repo, root, head, replay=True, retry_check=retry_check)
    require(read_json(path) == state and sha(repo, 'HEAD') == head, '完成期间合流状态变化')
    state['verified_sha256'] = digest(result)


def previous(state):
    if state.get('review_binding'):
        return dict(state['review_binding'], verified_sha256=state['verified_sha256'])
    return state.get('previous_review')


def carried_attempt(state, base):
    nxt = {'base': base, 'previous_review': previous(state)}
    if nxt['previous_review']:
        return nxt
    if state.get('accepted_head') == base or state.get('completed_head') == base:
        nxt['unbound_head'] = base
    elif state.get('unbound_head'):
        nxt['unbound_head'] = state['unbound_head']
    return nxt
