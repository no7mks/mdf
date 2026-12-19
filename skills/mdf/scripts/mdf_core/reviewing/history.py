"""本机已验目录定位、逐段衔接与合流验收。指针不替代实际回放。"""
from pathlib import Path
import re

from mdf_core.execution.modules import source_modules, match
from mdf_core.hub.envelope import snapshot
from mdf_core.lifecycle.delivery_state import digest, locate, read_json, write_json
from mdf_core.lifecycle.incremental_plan import classify, config_paths, rule_paths
from mdf_core.workspace.gitutil import git_common_dir, git_is_clean
from mdf_core.workspace.merge_policy import ancestor
from .attempt import check_binding, delivery_at, identity, previous, states
from .git_evidence import changes
from .report import require
from .worktree import git, sha

MATERIAL = {'objectives.md', 'code-review.md', 'fact-audit.md', 'CHANGE.md', 'verification-report.json',
            'catch-up-verification-report.json', 'incremental-integration-verification-report.json'}


def material_gap(repo, left, head, data):
    if left == head:
        return
    require(ancestor(repo, left, head), '材料区间不是祖先链')
    lines = git(repo, 'rev-list', '--parents', head, '^' + left).stdout.splitlines()
    commits = [line.split() for line in lines]
    require(all(len(c) == 2 for c in commits), '材料区间不能包含 merge')
    deltas = changes(repo, {c[0] for c in commits})
    for tip, base in commits:
        items = deltas.get(tip, {})
        require(not config_paths(items), '材料区间含验证配置')
        for ref in (base, tip):
            folder, _ = delivery_at(repo, ref, data)
            config = source_modules(repo, ref)[0]
            rules = rule_paths(repo, ref)
            allowed = {f'{folder}/{name}' for name in MATERIAL} | {'.mdf/evidence.lock', 'CHANGELOG.md'}
            for path, row in items.items():
                require(path in allowed or classify(path) == 'fact', '材料区间夹带其他文件')
                require(not row['binary'] and {row['old'], row['new']} <= {'000000', '100644'}, '材料区间含二进制或特殊类型')
                require(path not in rules and not config.fact_owns(path), '材料区间含实现、规则或契约')
                for module in config.modules.values():
                    for suite in (module.quick, module.smoke, module.release):
                        require(not any(match(path, p) for p in (*suite.tests, *suite.extra_inputs, *module.extra_inputs)), '材料区间含测试或工具输入')


def receipt_digest(root):
    rows = []
    while True:
        record = read_json(root / 'plan.json')
        reports = [(p.name, read_json(p), p.stat().st_mtime_ns) for p in sorted((root / 'reports').glob('*.json'))]
        pages = [(p.name, read_json(p)) for p in sorted(root.glob('boundary-*.json'))]
        rows.append([record['plan_sha256'], pages, reports])
        if not (root / 'repair').exists():
            return digest(rows), root, record
        root = root / 'repair'
        require(not root.is_symlink(), '修复目录不能是 symlink')


def pointer_file(repo, data):
    return git_common_dir(repo) / 'mdf/review-runs' / (digest(identity(repo, data)) + '.json')


def instance_pointer(repo, data):
    path = pointer_file(repo, data)
    return read_json(path) if path.is_file() else None


def record_pointer(repo, data, head, run_dir):
    from .local_context import destination
    path = pointer_file(repo, data)
    root = destination(repo, run_dir)
    checksum, last, record = receipt_digest(root)
    initial = read_json(root / 'plan.json')
    write_json(path, dict(**identity(repo, data), head=head, root=str(root), last=str(last), plan_sha256=initial['plan_sha256'],
                          last_plan_sha256=record['plan_sha256'], receipts_sha256=checksum))


def accepted(root):
    value = read_json(root / 'verification.json')
    checksum, last, tip = receipt_digest(root)
    require(value['receipts_sha256'] == checksum and value['review_head'] == tip['head'], '上一轮合流回执已变化')
    return dict(root=str(root), last=str(last), verification=value)


def predecessor(repo, data, left):
    candidates = []
    for _, _, state, done in states(repo, data):
        if not done and state.get('superseded'):
            link = state['superseded']
            root = Path(link['run_dir'])
            checksum, last, _ = receipt_digest(root)
            require(read_json(root / 'plan.json')['plan_sha256'] == link['plan_sha256'], '重建前派发记录不符')
            return dict(root=str(root), last=str(last), replaced=link, receipts_sha256=checksum)
        if done and previous(state) and ancestor(repo, done, left):
            candidates.append((done, previous(state)))
        if not done and state.get('previous_review'):
            candidates.append((state['base'], state['previous_review']))
    if candidates:
        end, link = candidates[0]
        for tip, item in candidates[1:]:
            if ancestor(repo, end, tip):
                end, link = tip, item
        result = accepted(Path(link['run_dir']))
        require(result['verification']['plan_sha256'] == link['plan_sha256']
                and link['verified_sha256'] == digest(result['verification']), '已验合流指纹不符')
        return result
    value = instance_pointer(repo, data)
    for _, _, state, done in states(repo, data):
        if not done and state.get('review_snapshot'):
            require(state['review_pointer'] == (digest(value) if value else None), '完整审查指针已变化或丢失')
    return value


def manual_baseline(repo, data, left):
    folder, _ = delivery_at(repo, left, data)
    text = git(repo, 'show', f'{left}:{folder}/code-review.md').stdout
    steps = git(repo, 'show', f'{left}:{folder}/objectives.md').stdout
    from mdf_core.lifecycle.delivery_state import split_objectives_steps
    checked = re.search(r'(?m)^[-*]\s+\[[xX]\]\s+code-review\s*$', split_objectives_steps(steps)[1])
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


def verify_parent(repo, parent, anchor, left, data):
    from .local_context import verify_run
    require(anchor and str(parent) == anchor['last'], '必须从上一轮末次已验目录继续')
    root = Path(anchor['root'])
    checksum, last, tip = receipt_digest(root)
    require(last == parent, '上轮修复链不完整')
    initial = read_json(root / 'plan.json')
    if 'replaced' in anchor:
        require(anchor['receipts_sha256'] == checksum and initial['left'] == left and initial.get('review_snapshot')
                and initial['plan_sha256'] == anchor['replaced']['plan_sha256'], '前一尝试已变化')
        from .superseded import recover
        record, report = recover(repo, root, last, anchor['replaced'])
        return record, report, initial['plan']['history_verified']
    if 'verification' in anchor:
        verification = anchor['verification']
        require(accepted(root) == anchor and initial.get('review_snapshot'), '合流父轮验收不符')
        end = verification['checked_head']
        require(verification == verification_result(root, end), '历史合流验收已失效')
        verified = initial['plan']['history_verified']
    else:
        require(all(anchor[k] == v for k, v in identity(repo, data).items()) and anchor['receipts_sha256'] == checksum
                and anchor['last_plan_sha256'] == tip['plan_sha256'] and anchor['plan_sha256'] == initial['plan_sha256'], '完整交付指针已失效')
        request = initial['request']
        require(not request['single'] and not request['against'] and request['frozen'] is None, '局部审查不得作为完整根')
        end = anchor['head']
        verified = initial['left'] == data['start_commit'] or initial.get('complete_history', False)
    material_gap(repo, tip['head'], end, data)
    material_gap(repo, end, left, data)
    record, report = verify_run(repo, last, historical=True)
    return record, report, verified


def verification_result(root, head):
    initial = read_json(root / 'plan.json')
    checksum, _, last = receipt_digest(root)
    return dict(valid=True, base=initial['left'], review_head=last['head'], checked_head=head, plan_sha256=initial['plan_sha256'],
                history_verified=initial['plan']['history_verified'], receipts_sha256=checksum)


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
    record, _ = verify_run(repo, last, historical=True, aggregate=not replay)
    material_gap(repo, record['head'], head, locate(repo)[1])
    result = verification_result(root, head)
    check_scene()
    require(attempt == check_binding(repo, root, initial) and snapshot(repo) == stamp, '验收期间现场变化')
    if replay:
        require(read_json(root / 'verification.json') == result, '须按当前 HEAD 重新验收合流回执')
    else:
        from .superseded import remember
        write(root / 'verification.json', result)
        remember(repo, root, initial, verified=True)
    return result
