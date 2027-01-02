"""合流与 Recheck 材料区间：逐 commit 证明，PRP 只认 consolidate 原件。"""
import json
import re

from mdf_core.execution.modules import source_modules
from mdf_core.foundation.errors import MDFError
from mdf_core.foundation.yamlutil import frontmatter_span, parse_yaml
from mdf_core.lifecycle.delivery_state import digest, read_json
from mdf_core.lifecycle.incremental_plan import classify, config_paths, rule_paths
from mdf_core.workspace.gitutil import git_common_dir
from mdf_core.workspace.merge_policy import ancestor
from .attempt import delivery_at, identity
from .evidence import current_session, read_recorded_json
from .git_evidence import blob_contents, changes
from .release_archive import MANIFEST, archive_paths, release_material
from .testing_inputs import description_only, testing_page, tool_input
from .worktree import git

MATERIAL = {'objectives.md', 'code-review.md', 'fact-audit.md', 'CHANGE.md', 'verification-report.json',
            'catch-up-verification-report.json', 'incremental-integration-verification-report.json',
            'verification-report.md', 'delivery-summary.md'}
ADDED = {'verification-report.md', 'delivery-summary.md'}
STATUS_READY = re.compile(r'(?m)^status: ready$')
STATUS_DONE = re.compile(r'(?m)^status: implemented$')


def fail(message, *, left, head, commit=None, path=None, missing_receipt=None, reason, next_action):
    raise MDFError(message, code='invalid_review_report', details=dict(
        left=left, head=head, commit=commit, path=path, missing_receipt=missing_receipt,
        reason=reason, next_action=next_action))


def instance_digest(repo, data):
    return digest(identity(repo, data))


def proof_path(repo, data, head):
    return git_common_dir(repo) / 'mdf/consolidate-proofs' / instance_digest(repo, data) / f'{head}.json'


def blob_bytes(repo, oid):
    if not oid or set(oid) <= {'0'}:
        return None
    return next(blob_contents(repo, [oid]))[1]


def tree_entry(repo, ref, path):
    raw = git(repo, 'ls-tree', '-z', ref, '--', path).stdout
    if not raw:
        return None
    header, name = raw.split('\0', 1)[0].split('\t', 1)
    mode, kind, oid = header.split()
    return dict(mode=mode, kind=kind, oid=oid, path=name)


def commits_between(repo, left, head):
    if left == head:
        return []
    session = current_session(repo)
    if session is not None:
        return session.commits_between(left, head, lambda: _commits_between(repo, left, head), consumer='materials.commits_between')
    return _commits_between(repo, left, head)


def _commits_between(repo, left, head):
    if not ancestor(repo, left, head):
        fail('材料区间不是祖先链', left=left, head=head, reason='not_ancestor',
             next_action='回到原冻结范围恢复真实证据')
    lines = git(repo, 'rev-list', '--reverse', '--parents', head, '^' + left).stdout.splitlines()
    commits = [line.split() for line in lines]
    if any(len(item) != 2 for item in commits):
        bad = next(item[0] for item in commits if len(item) != 2)
        fail('材料区间不能包含 merge', left=left, head=head, commit=bad, reason='merge',
             next_action='无自动衔接入口，停止并保留现场')
    return commits


def check_config(repo, base, tip, path, row, left, head):
    if not description_only(repo, base, tip, path, row):
        action = '首次冻结前从已验父轮的 next 独立审查并 Record，补验后重试' if testing_page(path) else '未审配置须独立审查，无自动衔接入口'
        fail('材料区间含验证配置', left=left, head=head, commit=tip, path=path, reason='config', next_action=action)


def ordinary_text(row, path_exists):
    modes = {row['old'], row['new']}
    if row['binary'] or not modes <= {'000000', '100644'}:
        return False
    return (not path_exists) or (row['new'] in {'000000', '100644'} and row['old'] in {'000000', '100644'})


def delivery_folder(repo, ref, data, left, head, commit):
    try:
        folder, fixed = delivery_at(repo, ref, data)
    except Exception:
        fail('材料区间夹带其他文件', left=left, head=head, commit=commit, reason='identity',
             next_action='核对交付身份与目录后重验')
    return folder, fixed


def added_material(path, folder):
    prefix = folder + '/'
    if not path.startswith(prefix):
        return False
    name = path[len(prefix):]
    return name in ADDED and '/' not in name


def load_proof(repo, data, head, proofs, left, tip):
    path = proof_path(repo, data, head)
    session = current_session(repo)
    if proofs is not None:
        item = next((row for row in proofs if row['head'] == head), None)
        if not item or not path.is_file():
            fail('材料区间夹带其他文件', left=left, head=tip, commit=head, reason='missing_proof',
                 next_action='合回后缺历史证明只允许恢复原冻结范围的真实证据')
        body = read_recorded_json(path, session, consumer='material_proof')
        if digest(body) != item['sha256']:
            fail('材料区间夹带其他文件', left=left, head=tip, commit=head, reason='proof_digest',
                 next_action='恢复原 consolidate 证明原件再重验')
        if session is not None:
            session.record_material_proof(
                path, item['sha256'], left=left, head=tip, commit=head,
                missing_next_action='合回后缺历史证明只允许恢复原冻结范围的真实证据',
                stamp=session._files.get(str(path)),
            )
        return body
    from mdf_core.lifecycle.consolidation import record_path
    receipt = record_path(repo, data['branch'])
    state = read_recorded_json(receipt, session, consumer='material_proof') if receipt.is_file() else {}
    listed = {row['head']: row['sha256'] for row in state.get('proofs', [])}
    if head not in listed or not path.is_file():
        fail('材料区间夹带其他文件', left=left, head=tip, commit=head, reason='missing_proof',
             next_action='不能证明的 PRP 转换须独立审查，无自动衔接入口')
    body = read_recorded_json(path, session, consumer='material_proof')
    if digest(body) != listed[head]:
        fail('材料区间夹带其他文件', left=left, head=tip, commit=head, reason='proof_digest',
             next_action='恢复原 consolidate 证明原件再重验')
    if session is not None:
        session.record_material_proof(
            path, listed[head], left=left, head=tip, commit=head,
            missing_next_action='不能证明的 PRP 转换须独立审查，无自动衔接入口',
            receipt_path=str(receipt),
            stamp=session._files.get(str(path)),
        )
    return body


def parse_frontmatter_bytes(raw, left, head, commit, path):
    if raw is None or b'\r' in raw:
        fail('材料区间夹带其他文件', left=left, head=head, commit=commit, path=path, reason='crlf_or_missing',
             next_action='不能证明的 PRP 转换须独立审查，无自动衔接入口')
    try:
        text = raw.decode('utf-8')
    except UnicodeDecodeError:
        fail('材料区间夹带其他文件', left=left, head=head, commit=commit, path=path, reason='utf8',
             next_action='不能证明的 PRP 转换须独立审查，无自动衔接入口')
    try:
        start, end, body = frontmatter_span(text)
        meta = parse_yaml(text[start:end])
    except MDFError:
        fail('材料区间夹带其他文件', left=left, head=head, commit=commit, path=path, reason='frontmatter',
             next_action='不能证明的 PRP 转换须独立审查，无自动衔接入口')
    return text, start, end, body, meta


def prove_prp_bytes(before, after, left, head, commit, path):
    old, start, end, body, meta = parse_frontmatter_bytes(before, left, head, commit, path)
    new, start2, end2, body2, meta2 = parse_frontmatter_bytes(after, left, head, commit, path)
    if old[body:] != new[body2:] or old[:start] != new[:start2] or old[end:body] != new[end2:body2]:
        fail('材料区间夹带其他文件', left=left, head=head, commit=commit, path=path, reason='prp_body',
             next_action='不能证明的 PRP 转换须独立审查，无自动衔接入口')
    front_old, front_new = old[start:end], new[start2:end2]
    if len(STATUS_READY.findall(front_old)) != 1 or len(STATUS_DONE.findall(front_new)) != 1:
        fail('材料区间夹带其他文件', left=left, head=head, commit=commit, path=path, reason='prp_status_line',
             next_action='不能证明的 PRP 转换须独立审查，无自动衔接入口')
    if STATUS_READY.sub('status: implemented', front_old) != front_new:
        fail('材料区间夹带其他文件', left=left, head=head, commit=commit, path=path, reason='prp_status_bytes',
             next_action='不能证明的 PRP 转换须独立审查，无自动衔接入口')
    if meta.get('status') != 'ready' or meta2.get('status') != 'implemented':
        fail('材料区间夹带其他文件', left=left, head=head, commit=commit, path=path, reason='prp_status_parse',
             next_action='不能证明的 PRP 转换须独立审查，无自动衔接入口')
    status_keys = re.findall(r"""(?m)^[ \t]*(?:-[ \t]+)?(?:status|"status"|'status')[ \t]*:""", front_old)
    if status_keys != ['status:'] or re.search(r'(?m)^[ \t]*(?:<<[ \t]*:|[&*?]\S*[ \t]+status[ \t]*:)', front_old):
        fail('材料区间夹带其他文件', left=left, head=head, commit=commit, path=path, reason='prp_status_shape',
             next_action='不能证明的 PRP 转换须独立审查，无自动衔接入口')


def proposal_path(repo, ref, data, folder, left, head, commit):
    delivery = json.loads(git(repo, 'show', f'{ref}:{folder}/delivery.json').stdout)
    change = git(repo, 'show', f'{ref}:{folder}/CHANGE.md', check=False)
    if change.returncode:
        fail('材料区间夹带其他文件', left=left, head=head, commit=commit, reason='change_missing',
             next_action='不能证明的 PRP 转换须独立审查，无自动衔接入口')
    text = change.stdout
    start, end, _ = frontmatter_span(text)
    meta = parse_yaml(text[start:end])
    proposal = delivery.get('proposal')
    if (not proposal or meta.get('proposals') != [proposal] or meta.get('source_branch') != data['branch']
            or delivery.get('branch') != data['branch']):
        fail('材料区间夹带其他文件', left=left, head=head, commit=commit, reason='proposal_identity',
             next_action='不能证明的 PRP 转换须独立审查，无自动衔接入口')
    listing = git(repo, 'ls-tree', '-r', '--name-only', ref, '--', 'docs/proposals').stdout.splitlines()
    named = [path for path in listing if path.startswith('docs/proposals/') and path.endswith('.md')]
    found = []
    for path in named:
        raw = git(repo, 'show', f'{ref}:{path}', check=False)
        if raw.returncode:
            continue
        try:
            begin, stop, _ = frontmatter_span(raw.stdout)
            item = parse_yaml(raw.stdout[begin:stop])
        except MDFError:
            continue
        if item.get('id') == proposal and item.get('type') == 'proposal':
            found.append(path)
    if len(found) != 1:
        fail('材料区间夹带其他文件', left=left, head=head, commit=commit, reason='proposal_path',
             next_action='不能证明的 PRP 转换须独立审查，无自动衔接入口')
    return proposal, found[0]


def verify_prp(repo, base, tip, path, row, data, folder, proofs, left, head):
    proof = load_proof(repo, data, tip, proofs, left, head)
    ident = identity(repo, data)
    if (proof.get('identity') != ident or proof.get('head') != tip or proof.get('source_branch') != data['branch']
            or not proof.get('strict_ok') or proof.get('strict', {}).get('head') != tip
            or any(item.get('severity') == 'error' for item in proof.get('strict', {}).get('findings', []))):
        fail('材料区间夹带其他文件', left=left, head=head, commit=tip, path=path, reason='proof_fields',
             next_action='恢复原 consolidate 证明原件再重验')
    tree = git(repo, 'rev-parse', f'{tip}^{{tree}}').stdout.strip()
    parent = git(repo, 'show', '-s', '--format=%P', tip).stdout.split()
    if parent != [proof['start_head']] or tree != proof['expected_tree'] or proof['start_head'] != base:
        fail('材料区间夹带其他文件', left=left, head=head, commit=tip, path=path, reason='proof_tree',
             next_action='恢复原 consolidate 证明原件再重验')
    proposal, prp = proposal_path(repo, tip, data, folder, left, head, tip)
    before, after = tree_entry(repo, base, path), tree_entry(repo, tip, path)
    if (path != prp or path != proof.get('prp_path') or proposal != proof.get('proposal')
            or not before or not after or before['mode'] != '100644' or after['mode'] != '100644'
            or before['oid'] != proof.get('before_oid') or after['oid'] != proof.get('after_oid')
            or row['before'] != before['oid'] or row['after'] != after['oid']):
        fail('材料区间夹带其他文件', left=left, head=head, commit=tip, path=path, reason='prp_oid',
             next_action='不能证明的 PRP 转换须独立审查，无自动衔接入口')
    prove_prp_bytes(blob_bytes(repo, before['oid']), blob_bytes(repo, after['oid']), left, head, tip, path)
    return proof


def material_candidate(path, folder):
    allowed = {f'{folder}/{name}' for name in MATERIAL} | {'.mdf/evidence.lock', 'CHANGELOG.md'}
    return (path in allowed or classify(path) == 'fact' or added_material(path, folder)
            or path.startswith('docs/proposals/') and path.endswith('.md'))


def proven_material(repo, base, tip, path, row, data, left, head, *, proofs=None):
    folders = [delivery_folder(repo, ref, data, left, head, tip) for ref in (base, tip)]
    if folders[0][0] != folders[1][0]:
        archived = archive_paths(repo, base, tip, data)
        if archived is None:
            fail('材料区间夹带其他文件', left=left, head=head, commit=tip, reason='delivery_dir',
                 next_action='核对交付身份与目录后重验')
        if path in archived:
            return True
    folder = folders[0][0]
    if not material_candidate(path, folder) and not release_material(repo, base, path, row, folders[0][1], folder):
        return False
    if testing_page(path):
        check_config(repo, base, tip, path, row, left, head)
        return True
    configs = [source_modules(repo, ref)[0] for ref in (base, tip)]
    rules = rule_paths(repo, base) | rule_paths(repo, tip)
    if not ordinary_text(row, row['new'] != '000000'):
        fail('材料区间含二进制或特殊类型', left=left, head=head, commit=tip, path=path, reason='mode',
             next_action='无自动衔接入口，停止并保留现场')
    if (path in rules or config_paths([path]) or any(c.fact_owns(path) or tool_input(c, path)
                                                     or classify(path) == 'code' and c.owns(path) for c in configs)):
        fail('材料区间含实现、规则或契约', left=left, head=head, commit=tip, path=path, reason='implementation',
             next_action='未审代码或配置须独立审查，无自动衔接入口')
    if added_material(path, folder) and (row['new'] != '100644' or row['status'] not in {'A', 'M'}):
        fail('材料区间夹带其他文件', left=left, head=head, commit=tip, path=path, reason='added_material',
             next_action='新增材料只允许当前交付目录直属文件的新增或修改')
    if path.startswith('docs/proposals/') and path.endswith('.md'):
        verify_prp(repo, base, tip, path, row, data, folder, proofs, left, head)
    return True


def material_gap(repo, left, head, data, *, proofs=None, reviewed=()):
    used = []
    commits = commits_between(repo, left, head)
    all_changes = changes(repo, {tip for tip, _ in commits}) if commits else {}
    for tip, base in commits:
        items = all_changes.get(tip, {})
        configs = config_paths(items)
        archived = (archive_paths(repo, base, tip, data) or ()) if MANIFEST in configs else ()
        for path in configs:
            if path in archived:
                continue
            # 普通测试页在逐项证明中核对。已审路径也不能绕过配置检查。
            if not testing_page(path) or (tip, path) in reviewed:
                check_config(repo, base, tip, path, items[path], left, head)
        for path in sorted(items):
            if (tip, path) in reviewed or path in archived:
                continue
            if not proven_material(repo, base, tip, path, items[path], data, left, head, proofs=proofs):
                fail('材料区间夹带其他文件', left=left, head=head, commit=tip, path=path, reason='foreign',
                     next_action='额外诊断或不支持材料无自动衔接入口，停止并保留现场')
            if path.startswith('docs/proposals/'):
                used.append(path)
    return used


def proofs_for_range(repo, left, head, data, *, proofs=None):
    found = []
    for tip, _ in commits_between(repo, left, head):
        path = proof_path(repo, data, tip)
        if path.is_file():
            body = load_proof(repo, data, tip, proofs, left, head)
            found.append(dict(head=tip, sha256=digest(body)))
    return found
