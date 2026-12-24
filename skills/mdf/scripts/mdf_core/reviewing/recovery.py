"""本地有账本交付的恢复入口。锁内查重并提交单个事件，审阅和等待在锁外完成。"""
from contextlib import nullcontext
from hashlib import sha256
from pathlib import Path
from time import time
import re

from mdf_core.execution.modules import source_modules
from mdf_core.foundation.errors import MDFError, emit
from mdf_core.inspection.code_size import is_test_source
from mdf_core.lifecycle.delivery_state import digest, locate, read_json, write_json
from mdf_core.lifecycle.incremental_plan import classify, config_paths
from mdf_core.lifecycle.pull_finish import finish_lock
from mdf_core.workspace.gitutil import git_common_dir, git_is_clean, repo_path, require_git_root, review_object_reads
from mdf_core.workspace.merge_policy import ancestor
from .attempt import identity
from .capacity import exact_moves, measure_changes, working_blob
from .evidence import current_session, json_equal, read_recorded_json
from .fact_rules import rule_paths_at
from .git_evidence import changes
from .incremental_route import old_findings
from .materials import commits_between
from .rechecks import check_ignored, is_recheck
from .recovery_events import apply, event_key, paths, replay, strings, validate_mode
from .report import require
from .scope import changed_paths, diff
from .worktree import git, sha


def journal(repo, delivery):
    return git_common_dir(repo) / 'mdf/review-recovery' / digest(delivery) / 'events.json'


def load(path):
    if not path.exists():
        return []
    data = read_json(path)
    events = data.get('events')
    require(isinstance(events, list) and data.get('sha256') == digest(events), f'恢复记录损坏 {path}，请恢复原件')
    return events


class BindingHistory:
    """同一观察轮只读一次 journal，只推进到当前边所需的 bind，保留同名旧窗。"""

    def __init__(self, path):
        self.path = path
        self.events = load(path)
        self.positions = {}
        for index, row in enumerate(self.events):
            if isinstance(row, dict) and isinstance(row.get('run'), str):
                self.positions.setdefault(row['run'], []).append(index)
        self.state = replay([])
        self.cursor = 0
        self.windows = {}

    def bindings(self, run):
        for index in self.positions.get(run, ()):
            while self.cursor <= index:
                row = self.events[self.cursor]
                apply(self.state, row['event'], f'{self.path} events[{self.cursor}]')
                name = row.get('run')
                if isinstance(name, str) and name in self.state['bindings']:
                    # 同名新窗会改动 bindings 的索引。只保存当时的绑定和原始输入。
                    window = self.state['bindings'][name]
                    self.windows[self.cursor] = window, self.state['cases'][window['request']]['input']
                self.cursor += 1
            require(index in self.windows, f'补审绑定变化，请恢复原件 {self.path} events[{index}]')
            window, src = self.windows[index]
            yield index, window, src


def binding_history(path, histories):
    if path not in histories:
        histories[path] = BindingHistory(path)
    return histories[path]


def layers(repo, head):
    names = changed_paths(repo, head, head, dirty=True)
    if not names:
        return {}
    index = {}
    for entry in filter(None, git(repo, 'ls-files', '--stage', '-z').stdout.split('\0')):
        meta, path = entry.split('\t', 1)
        if path in names:
            index[path] = meta
    untracked = set(git(repo, 'ls-files', '--others', '--exclude-standard', '-z').stdout.split('\0'))
    result = {}
    for name in sorted(names):
        key = 'untracked' if name in untracked else 'worktree'
        result[name] = {'index': index.get(name), key: working_blob(repo, name, 'sha1' if len(head) == 40 else 'sha256')}
    return result


def archived_parent(folder, parent):
    """父计划已经 verify_run 重建。仅认已发布切换中同一层的原计划。"""
    plan = parent['plan']
    if not (plan.get('abandoned') or plan.get('switch_root_sha256')):
        return None
    session = current_session()
    root = folder
    while root.name == 'repair':
        root = root.parent
    initial = read_recorded_json(root / 'plan.json', session, consumer='preserved_switch')
    info = initial['plan']['abandoned']
    switch = root.parent / '.review-switch.json'
    switch_body = read_recorded_json(switch, session, consumer='preserved_switch')
    require(initial['plan_sha256'] == plan.get('switch_root_sha256', parent['plan_sha256'])
            and json_equal(switch_body, dict(abandoned=info, plan_sha256=initial['plan_sha256'], record_sha256=digest(initial))),
            '完整轮切换依据不符，请恢复原件')
    relative = folder.relative_to(root)
    depth = len(relative.parts)
    if depth >= len(info['plans']):
        return None
    return dict(run=str(Path(info['archive']) / relative), plan_sha256=info['plans'][depth])


def parent_stamp(folder, parent, report, finding, boundary, *, run=None, prefix=None):
    from .verdicts import NAME as VERDICT_NAME, revisions
    session = current_session()
    rows = revisions(folder)
    if session is not None:
        vpath = folder / VERDICT_NAME
        if vpath.exists():
            session.record_file(vpath, consumer='recovery_binding')
        else:
            session.record_absence('no_adjudications', str(vpath), consumer='recovery_binding')
    if prefix is not None:
        require(type(prefix) is int and 0 <= prefix <= len(rows), '补审父裁定前缀不符')
        rows = rows[:prefix]
    require(finding in old_findings(report), f'缺少父轮 finding {finding}')
    checks = report['boundary_review']['checks']
    require(any(c['boundary_id'] == boundary and c['result'] == 'ok' for c in checks), f'缺少原 ok 边界 {boundary}')
    index = read_recorded_json(folder / 'boundary-packet.json', session, consumer='recovery_binding')
    count = index['total_pages']
    pages = [read_recorded_json(folder / f'boundary-{i}.json', session, consumer='recovery_binding')
             for i in range(1, count + 1)] if count > 1 else [index]
    page = next(p for p in pages if boundary in p['expected_boundary_ids'])
    reports = [(p.name, digest(read_recorded_json(p, session, consumer='recovery_binding')), p.stat().st_mtime_ns)
               for p in sorted((folder / 'reports').glob('*.json'))]
    stamp = dict(P=parent['head'], run=run or str(folder), plan_sha256=parent['plan_sha256'], rules_sha256=parent['rules_sha256'],
                 receipts_sha256=digest([reports, rows]), revision_count=len(rows), finding=finding, boundary=boundary, page=page['page_index'],
                 page_sha256=page['packet_sha256'])
    archived = archived_parent(folder, parent)
    if archived:
        stamp['archived_parent'] = archived
    return stamp


def matches_stamp(src, stamp):
    return src.get('archived_parent') == stamp.get('archived_parent') and all(src[k] == v for k, v in stamp.items())


def repair(repo, parent, report, tip, extra=None):
    from .local_context import validate_repair
    left = parent['head']
    commits_between(repo, left, tip)
    touched = changed_paths(repo, left, tip)
    rows = measure_changes(repo, left, tip, touched)[0]
    plan = dict(exact_moves=exact_moves(rows))
    if extra:
        plan['recovery'] = extra
    validate_repair(repo, parent, report, dict(left=left, head=tip, plan=plan), prefix=extra is None)


def eligible(repo, head, names):
    rules = rule_paths_at(repo, head, required=True)
    config = source_modules(repo, head)[0]
    for name in names:
        require(name not in rules and (classify(name) == 'code' or config_paths([name])),
                f'{name} 为规则或不可审输入，回适用的完整审查')
        require(config.owns(name) or not any(m.contract(name) for m in config.modules.values()),
                f'{name} 为外部契约，回完整审查')


def check_log(evidence, *, parent_plan_sha256='', run=''):
    path = Path(evidence['log_ref'])
    if path.is_absolute():
        session = current_session()
        if session is not None:
            session.record_external_log(path, evidence['log_sha256'], parent_plan_sha256=parent_plan_sha256, run=run)
            return
        require(path.is_file() and not path.is_symlink() and sha256(path.read_bytes()).hexdigest() == evidence['log_sha256'],
                f'复现日志缺失或变化 {path}，请恢复原件')


def freeze(repo, data, e, state):
    from .local_context import destination, repair_parent
    bundle = e['bundle']
    strings(bundle, 'run', 'owner', 'fixer', 'finding', 'boundary')
    evidence = bundle['evidence']
    strings(evidence, 'steps', 'expected', 'actual', 'command', 'log_ref', 'log_sha256')
    require(re.fullmatch('[0-9a-f]{64}', evidence['log_sha256']), '需实测日志或 trace 摘要')
    check_log(evidence)
    folder = destination(repo, bundle['run'])
    require(not (folder / 'repair/plan.json').exists(), '已有修复窗，请从直接父轮续办')
    plan_sha = read_json(folder / 'plan.json')['plan_sha256']
    first = not any(c['input']['run'] == str(folder) and c['input']['plan_sha256'] == plan_sha for c in state['cases'].values())
    parent, report = repair_parent(repo, folder, data, first=first)
    root = folder
    while root.name == 'repair':
        root = root.parent
    initial = read_json(root / 'plan.json')
    stage = (initial.get('review_snapshot') or {}).get('kind') or ('verify' if is_recheck(initial) else 'code-review')
    require(e['stage'] == stage and parent['delivery'] == e['identity'], '父轮所属阶段或实例不符')
    head = e['head']
    if parent['head'] != head:
        repair(repo, parent, report, head)
    names = paths(bundle['paths'])
    eligible(repo, head, names)
    draft = layers(repo, head)
    sources = bundle.get('draft_sources', {})
    require(set(sources) == set(draft), f'须说明草稿归属，保留各层 {draft}')
    for name in draft:
        strings(sources, name)
    stamp = parent_stamp(folder, parent, report, bundle['finding'], bundle['boundary'])
    return dict(**stamp, H=head, stage=stage, identity=e['identity'], paths=sorted(names), evidence=evidence,
                owner=bundle['owner'], fixer=bundle['fixer'], draft=draft, draft_sources=sources)


def confirm(repo, data, case, *, writing=False):
    from .local_context import repair_parent
    src = case['input']
    check_log(src['evidence'])
    folder = Path(src['run'])
    require(not (folder / 'repair/plan.json').exists(), '修复已派发，回原包续办')
    parent, report = repair_parent(repo, folder, data, first=False)
    stamp = parent_stamp(folder, parent, report, src['finding'], src['boundary'], prefix=src['revision_count'])
    require(matches_stamp(src, stamp), '补审父轮或回执漂移，恢复原件')
    if not writing:
        current = layers(repo, src['H'])
        require(src['draft'] == current, f"补审草稿漂移，先保全原件 {sorted(set(src['draft']) | set(current))}")
    return parent, report


def delta(repo, *refs):
    session = current_session(repo)
    if session is not None and len(refs) == 2:
        return session.delta(refs[0], refs[1], lambda: digest(diff(repo, '--raw', '--no-abbrev', '-z', *refs)),
                             consumer='recovery.delta')
    return digest(diff(repo, '--raw', '--no-abbrev', '-z', *refs))


def check_staged(repo, parent, report, src, work, head):
    from .local_context import related_paths, closing_paths
    touched = set(filter(None, diff(repo, '--cached', '--name-only', '-z').split('\0')))
    require(touched and not diff(repo, '--name-only') and set(layers(repo, head)) == touched, '请先核对所有待提交层')
    left = src['P']
    commits_between(repo, src['H'], head)
    combined = changed_paths(repo, left, head) | touched
    rows = measure_changes(repo, left, head, combined, dirty=True)[0]
    closing = closing_paths(repo)
    allowed = related_paths(repo, parent, report, combined, exact_moves(rows)) | set(work['adopt']) | closing
    for path in set(work['adopt']) & touched:
        row = rows[path]
        require(not row['is_binary'] and all(not blob or blob['mode'] == '100644' for blob in (row['before'], row['after'])),
                f'{path} 二进制或特殊类型无法表达，回完整审查')
    bad = {p for p in touched - allowed if not is_test_source(Path(p))} | (rule_paths_at(repo, head, required=True) & touched)
    require(not bad, f'拟提交夹带 {sorted(bad)}，请保全并隔离')
    if is_recheck(parent):
        config = source_modules(repo, head)[0]
        for path in sorted(touched - closing):
            check_ignored(path, [config], work['adopt'], left=left, head=head)
        for commit, _ in commits_between(repo, left, head):
            repeated = (set(changes(repo, {commit})[commit]) & touched) - closing
            require(not repeated, f'repeated_path {commit} {sorted(repeated)}，保全草稿，在 clean H 单独交验前缀')


def verify_window(repo, folder, parent, report, src, window, events, *, run=None):
    check_log(src['evidence'], parent_plan_sha256=parent['plan_sha256'], run=run or str(folder))
    require(window['P'] == parent['head'] and json_equal(src['identity'], parent['delivery']),
            '补审实例或父轮不符')
    stamp = parent_stamp(folder, parent, report, src['finding'], src['boundary'], run=run, prefix=src['revision_count'])
    require(matches_stamp(src, stamp), '补审父证据漂移，请恢复原件')
    if window['P'] != window['H']:
        repair(repo, parent, report, window['H'])
    commits = commits_between(repo, window['H'], window['R'])
    require(commits, '修复终点必须在 H 之后')
    actual = changes(repo, {c for c, _ in commits})
    for commit, base in commits:
        names = set(window['paths']).intersection(actual[commit])
        for ref in (base, commit):
            eligible(repo, ref, names)
        for name in names:
            row = actual[commit][name]
            require(not row['binary'] and {row['old'], row['new']} <= {'000000', '100644'},
                    f'{commit} {name} 二进制或特殊类型无法表达，回完整审查')
    repair(repo, parent, report, window['R'], window)
    checked = {e['head']: e['staged_sha256'] for row in events if (e := row['event'])['action'] == 'check'
               and e['work'] == window['work']}
    for commit, base in commits:
        require(checked.get(base) == delta(repo, base, commit), f'{base}..{commit} 与提交前 check 不符，保全现场回原入口')
    return tuple((base, commit) for commit, base in commits)


def binding(repo, folder, run, parent, report, saved):
    """仅从本层原父目录定位唯一一次 bind。回放只消费当时已封印的前缀。"""
    pinned = saved['plan'].get('recovery') if saved else None
    if saved and not pinned:
        return None
    session = current_session(repo)
    path = journal(repo, parent['delivery'])
    history = binding_history(path, session.journals if session is not None else {})
    for i, window, src in history.bindings(run):
        # 切换后的同名目录属于新的父计划，不能消费已保全的旧窗。
        if src['plan_sha256'] != parent['plan_sha256']:
            archived = archived_parent(folder, parent)
            require(archived and archived['plan_sha256'] == src['plan_sha256'], '补审父计划与切换依据不符')
            continue
        prefix = history.events[:i+1]
        result = dict(window, events_sha256=digest(prefix))
        if saved:
            require(json_equal(pinned, result) and saved['head'] == window['R'], '补审绑定变化，请恢复原件')
        else:
            require(sha(repo, 'HEAD') == window['R'] and git_is_clean(repo), '补审终点漂移，回原 clean R')
        window_commits = verify_window(repo, folder, parent, report, src, window, prefix, run=run)
        if session is not None:
            session.record_journal_prefix(path, run, parent['plan_sha256'], len(prefix), result['events_sha256'])
            session.record_edge(
                'recovery_binding',
                f'{folder}:{run}',
                str(folder),
                journal_path=str(path),
                run=run,
                parent_plan_sha256=parent['plan_sha256'],
                log_path=src['evidence']['log_ref'],
                window_h=window['H'],
                window_r=window['R'],
                window_commits=window_commits,
            )
        return result
    require(not pinned, '缺少原补审记录，恢复原件')
    if session is not None:
        session.record_absent_binding(path, run, parent['plan_sha256'])
    return None


@review_object_reads()
def transact(repo, event=None, *, now=None):
    data = locate(repo)[1]
    delivery = identity(repo, data)
    require(git(repo, 'branch', '--show-current').stdout.strip() == delivery['branch'], '须回 owner worktree')
    path = journal(repo, delivery)
    events = load(path)
    now = int(time()) if now is None else now
    head = sha(repo, 'HEAD')
    if event is None:
        state = replay(events, path)
        for case in state['cases'].values():
            if case['attempts']:
                last = case['attempts'][-1]
                case['status'] = last.get('outcome', 'in_flight')
                if now >= case['deadline'] and (last.get('timed_out') or not last.get('outcome')):
                    case['status'] = 'wait_timeout'
        return dict(identity=delivery, head=head, dirty=layers(repo, head), **state)
    require(event['identity'] == delivery, '恢复实例不符')
    validate_mode(event, '恢复事件')
    key = event_key(event)
    for index, row in enumerate(events):
        if row['key'] == key:
            validate_mode(row['event'], f'{path} events[{index}]')
            require(row['content'] == digest(event), '同键异内容，先查原结果')
            return row['result']
    require(event['head'] == head, '恢复 HEAD 漂移，请重核现场')
    require(not {'time', 'input', 'message_sha256', 'staged_sha256'} & set(event), '不得自填时间或冻结输入')
    e = dict(event, time=now)
    state = replay(events, path)
    action = e['action']
    if action in ('raise', 'baseline', 'reserve', 'bind', 'check', 'complete', 'settle'):
        prior = next((r['event'] for r in reversed(events) if r['event']['stage'] == e['stage']
                      and r['event']['action'] in ('open', 'raise', 'bind', 'settle')), None)
        require(not prior or ancestor(repo, prior['head'], head), '阶段进度断链，回原现场')
    if action in ('look', 'allow') and 'bundle' in e:
        require('request' not in e, '新输入由 Core 计算请求摘要')
        e['input'] = freeze(repo, data, e, state)
        e['request'] = digest(e['input'])
    if 'message' in e:
        e['message_sha256'] = digest(e['message'])
    if action == 'attempt':
        require(not any(a['stage'] == e['stage'] for a in state['active'].values()), '先结算在途预留')
    apply(state, e)
    result = dict(action=action, budget=state['budgets'].get(e['stage']), sessions=state['sessions'])
    if 'request' in e:
        case = state['cases'][e['request']]
        result.update(request=e['request'], deadline=case['deadline'])
        if action in ('result', 'correct') and case['attempts'][-1].get('timed_out'):
            result['status'] = 'wait_timeout'
        if action in ('attempt', 'reserve', 'allow', 'look') and 'input' not in e:
            parent, report = confirm(repo, data, case)
        if action == 'reserve':
            from .local_context import closing_paths, related_paths
            draft = case['input']['draft']
            allowed = related_paths(repo, parent, report, draft, {}) | set(e['adopt']) | closing_paths(repo)
            for name, layer in draft.items():
                require(name in allowed or is_test_source(Path(name)), f'无关 dirty {name} {layer}，保全并隔离')
                strings(e['adopt_draft'], name)
    row = dict(key=key, event=e, content=digest(event), result=result)
    if action in ('bind', 'check'):
        work = state['active'][e['work']]
        case = state['cases'][work['request']]
        src = case['input']
        parent, report = confirm(repo, data, case, writing=True)
        if action == 'check':
            e['staged_sha256'] = delta(repo, '--cached', head)
            check_staged(repo, parent, report, src, work, head)
            require(delta(repo, '--cached', head) == e['staged_sha256'], '暂存内容漂移')
            result.update(staged_sha256=e['staged_sha256'])
        else:
            if not git_is_clean(repo):
                require(False, f'修复终点须 clean，保留现场 {layers(repo, head)}')
            row['run'] = src['run']
            verify_window(repo, Path(src['run']), parent, report, src, state['bindings'][src['run']], events)
    require(head == sha(repo, 'HEAD') and identity(repo, locate(repo)[1]) == delivery, '记录期间身份漂移')
    if action in ('look', 'allow', 'attempt', 'reserve') and 'request' in e:
        require(case['input']['draft'] == layers(repo, head), '补审草稿漂移，先保全原件')
    if action == 'bind':
        require(git_is_clean(repo), '绑定期间现场漂移')
    events.append(row)
    write_json(path, dict(events=events, sha256=digest(events)))
    return result


def command_recovery(args):
    repo = repo_path(args.repo)
    require_git_root(repo)
    event = read_json(Path(args.event_file)) if args.event_file else None
    try:
        with finish_lock(repo) if event is not None else nullcontext():
            result = transact(repo, event)
    except (KeyError, TypeError, ValueError, AttributeError) as exc:
        raise MDFError(f'恢复记录缺项或格式错误 {exc}', code='invalid_delivery') from exc
    emit(dict(ok=True, operation='review-recovery', result=result))
