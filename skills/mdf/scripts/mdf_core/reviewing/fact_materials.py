"""有账本 branch Fact 的固定输入、逐轮处置和按提交归属的入口证明。"""
import json
from pathlib import Path

from mdf_core.lifecycle.delivery_state import digest, locate, read_json, write_json
from mdf_core.workspace.gitutil import current_branch, git_is_clean
from mdf_core.workspace.merge_policy import ancestor
from .attempt import identity, states
from .design_reviews import tree_digest
from .git_evidence import changes
from .material_records import directory, immutable, original, publish, record, safe, step, store, tree
from .materials import commits_between
from .report import require
from .worktree import sha

ENTRIES = {'README.md': 'user', 'PROJECT.md': 'project', 'docs/README.md': 'routing'}


def scene(repo, context):
    _, data = locate(repo)
    head = sha(repo, 'HEAD')
    require(current_branch(repo) == data['branch'] and git_is_clean(repo) and (context.get('clear_state') or {}).get('head') == head,
            '交付 Fact 需要同一 clean owner HEAD')
    root = directory(repo, data)
    folder = safe(root / 'fact' / head / context['context_sha256'])
    return data, root, folder, head


def capture(repo, base, args, output):
    ctx = output['result']
    data, root, folder, head = scene(repo, ctx)
    if output['skip_audit']:
        return
    require(ancestor(repo, base, head), 'Fact 请求基线须为当前祖先')
    argv = ['fact-audit', '--repo', args.repo, '--scope', 'branch', '--delivery-materials']
    if args.base:
        argv.extend(['--base', args.base])
    if args.force:
        argv.append('--force')
    body = dict(identity=identity(repo, data), requested_base=base, against=ctx['against'], head=head, tree=tree(repo, head),
                argv=argv, audit=store(root, 'audit', output), context=store(root, 'context', ctx))
    immutable(folder / 'audit.json', body)


def gate(repo, ctx, report, args):
    data, root, folder, head = scene(repo, ctx)
    audit = read_json(safe(folder / 'audit.json'))
    source = json.loads(original(root, audit['audit']))
    require(audit['identity'] == identity(repo, data) and audit['tree'] == tree(repo, head)
            and source['semantic_review'] and not source['skip_audit'] and source['result'] == ctx
            and json.loads(original(root, audit['context'])) == ctx, '交付 Fact 原审阅输入不符')
    basis = []
    for raw in args.material_basis:
        path = Path(raw).absolute()
        require(safe(path).is_file(), '交付依据须为原文件')
        item = read_json(path)
        require(all(isinstance(item.get(k), str) and item[k].strip() for k in ('path', 'role', 'source', 'evidence')),
                '须提供 path、role、source、evidence')
        require(item['path'] in ctx['paths'], '交付依据超出本轮实际审阅范围')
        basis.append(store(root, 'basis', path.read_bytes()))
    path = safe(folder / (digest(report) + '.json'))
    journal = safe(path.with_suffix('.publishing'))
    if journal.exists():
        transaction = read_json(journal)
        prior = transaction['row']
        require(prior['basis'] == basis and prior['audit'] == audit['audit'] and json.loads(original(root, prior['report'])) == report,
                '未完成的 Fact 发布与本次输入不符')
        finish_publication(repo, data, root, path, transaction)
        return json.loads(original(root, prior['receipt'])), None
    if path.exists():
        prior = read_json(path)
        require(prior['basis'] == basis and prior['audit'] == audit['audit'] and json.loads(original(root, prior['report'])) == report,
                '原 Fact 回执已存在，恢复相同输入')
        return json.loads(original(root, prior['receipt'])), None
    return None, (data, root, path, audit, basis)


def finish_publication(repo, data, root, path, transaction):
    from .material_pending import open_scene
    row = transaction['row']
    if transaction['records']:
        open_scene(repo, data)
    require(scene(repo, json.loads(original(root, row['context'])))[0] == data, 'Fact 发布期间身份漂移')
    series = safe(root / 'fact' / (row['requested_base'] + '.json'))
    refs = read_json(series)['rounds'] if series.exists() else []
    ref = store(root, 'fact_round', row)
    require(refs in (transaction['before'], [*transaction['before'], ref]), 'Fact 轮次变化，恢复原发布现场')
    immutable(path, row)
    if refs == transaction['before']:
        write_json(series, dict(rounds=[*refs, ref]))
    publish(repo, data, transaction['records'])
    path.with_suffix('.intent').unlink(missing_ok=True)
    path.with_suffix('.publishing').unlink()


def complete(repo, pending, context, output):
    data, root, path, audit, basis = pending
    require(scene(repo, context)[0] == data, '交付现场漂移')
    series = safe(root / 'fact' / (audit['requested_base'] + '.json'))
    refs = read_json(series)['rounds'] if series.exists() else []
    earlier = []
    for ref in refs:
        item = json.loads(original(root, ref))
        if ancestor(repo, item['head'], audit['head']):
            require(item['identity'] == audit['identity'] and item['requested_base'] == audit['requested_base'], '历史 Fact 身份不符')
            require(item['previous_round_sha256'] == (earlier[-1][0]['sha256'] if earlier else None), '历史 Fact 轮次断开')
            earlier.append((ref, item))
    report = output['report']
    row = dict(audit, worktree_sha256=context['worktree_sha256'], rules_sha256=context['rules_sha256'],
               context_sha256=context['context_sha256'], input_identity=context['input_identity'],
               report=store(root, 'report', report), receipt=store(root, 'receipt', output), decision=report['decision'],
               previous_round_sha256=earlier[-1][0]['sha256'] if earlier else None, basis=basis, dispositions=report['warnings'])
    ref = store(root, 'fact_round', row)
    rounds = [*earlier, (ref, row)]
    records = []
    if row['decision'] == 'pass' and any(r['basis'] for _, r in rounds):
        require(not any(not done and (state.get('merge_input') or state.get('review_snapshot')) for _, _, state, done in states(repo, data)),
                '已合回或冻结，不能补签 Fact')
        steps, covered, originals = [], [], []
        cursor = audit['requested_base']
        from .history import instance_pointer
        from .rechecks import last_parent, parent_checked
        pointer = instance_pointer(repo, data)
        if pointer:
            checked = parent_checked(last_parent(repo, data, pointer), pointer)
            if ancestor(repo, checked, audit['head']) and ancestor(repo, cursor, checked):
                cursor = checked
        findings = {}
        for round_ref, current in rounds:
            ctx, old = verify_round(repo, root, current)
            originals.extend([round_ref, *(current[k] for k in ('audit', 'context', 'report', 'receipt')), *current['basis']])
            if current['decision'] not in ('changes_requested', 'pass'):
                continue
            reasons = {}
            for source in current['basis']:
                item = json.loads(original(root, source))
                name = item['path']
                role = ENTRIES.get(name)
                if name.startswith('docs/context/adr/') and name.endswith('.md'):
                    role = 'structure'
                    prior = findings.get((item.get('round_sha256'), item['source']))
                    require(prior and prior['path'] == name and item.get('target') in ctx['paths']
                            and item.get('constraint') and item['constraint'] in prior['evidence'],
                            'ADR 须引用同路径原结构问题、轮次与实际迁移约束')
                require(role and item['role'] == role and name in ctx['paths'] and name not in reasons, '入口职责、范围或依据不符')
                reasons[name] = source
            if old['decision'] == 'changes_requested':
                findings.update({(round_ref['sha256'], f['id']): f for f in old['findings']})
            if reasons and ancestor(repo, cursor, current['head']):
                seen = set()
                for tip, base in commits_between(repo, cursor, current['head']):
                    selected = reasons.keys() & changes(repo, {tip})[tip].keys()
                    if not selected:
                        continue
                    require(not seen.intersection(selected), '同一入口多个版本需要逐次原审阅依据')
                    seen.update(selected)
                    require(ancestor(repo, ctx['against'], base), 'Fact 实际 against 未覆盖该提交')
                    part = step(repo, base, tip, dict.fromkeys(selected, 'fact'))
                    for change in part['rows']:
                        name = change['path']
                        if name in selected:
                            require(change['new_mode'] == '100644', '入口必须存在')
                            if name.startswith('docs/context/adr/'):
                                structural_rewrite(repo, name, base, tip, json.loads(original(root, reasons[name])))
                            covered.append(dict(commit=tip, path=name, basis_ref=reasons[name], review_ref=round_ref, diff_sha256=change['diff_sha256']))
                    steps.append(part)
                cursor = current['head']
        if steps:
            payload = dict(requested_base=audit['requested_base'], round_refs=[r for r, _ in rounds], final_round_sha256=ref['sha256'], coverage=covered)
            from .material_records import refs_for
            published = {entry['head'] for entry in refs_for(repo, data, [s['head'] for s in steps]) if entry['kind'] == 'fact'}
            steps = [s for s in steps if s['head'] not in published]
            if steps:
                records.append(record(repo, data, 'fact', steps, originals, payload))
    from .fact_report import update_clear
    from mdf_core.workspace import clear_commits
    require(scene(repo, context)[0] == data, '发布前 Fact 输入漂移')
    intent = safe(path.with_suffix('.intent'))
    state = context['clear_state']
    if intent.exists():
        saved = read_json(intent)
        require(saved['row'] == row and saved['before'] == refs, '上次 Fact 清理点输入漂移')
    else:
        saved = dict(row=row, before=refs, clear=clear_commits.load(repo, 'fact_audit'))
        immutable(intent, saved)
    current = clear_commits.load(repo, 'fact_audit')
    if (row['decision'] == 'pass' and state['complete'] and current == state['head']
            and saved['clear'] == state['base'] and current != saved['clear']):
        output['result']['recorded'] = True
    elif row['decision'] != 'changes_requested' or current is not None:
        update_clear(repo, context, output['result'])
    prior_receipt = row['receipt']
    row['receipt'] = store(root, 'receipt', output)
    final = store(root, 'fact_round', row)
    for body in records:
        body['originals'] = [final if r == ref else row['receipt'] if r == prior_receipt else r for r in body['originals']]
        body['payload']['round_refs'][-1] = final
        body['payload']['final_round_sha256'] = final['sha256']
        for change in body['payload']['coverage']:
            if change['review_ref'] == ref:
                change['review_ref'] = final
    transaction = dict(row=row, before=refs, records=records)
    immutable(path.with_suffix('.publishing'), transaction)
    finish_publication(repo, data, root, path, transaction)


def structural_rewrite(repo, path, base, tip, basis):
    """只允许原结构问题点名的文字移到架构页并在 ADR 原位留链接。"""
    from mdf_core.lifecycle.archive_proof import content
    from .git_evidence import changes
    from posixpath import dirname, relpath
    target = basis.get('target', '')
    moved, link = basis.get('constraint'), basis.get('link')
    import re
    require(isinstance(target, str) and target.startswith('docs/system/architecture/') and target in changes(repo, {tip})[tip] and target.endswith('.md')
            and isinstance(moved, str) and moved.strip() and isinstance(link, str)
            and re.fullmatch(r'\[[^\]\n]+\]\(' + re.escape(relpath(target, dirname(path))) + r'\)', link), '缺少结构修复的原约束、目标或替换链接')
    before = content(repo, base, path).decode()
    after = content(repo, tip, path).decode()
    require(before.count(moved) == 1 and before.replace(moved, link, 1) == after
            and moved in content(repo, tip, target).decode() and moved not in content(repo, base, target).decode(), 'ADR 必须只替换已迁入架构页的约束，保留其他决策字节')


def verify_round(repo, root, row):
    from .fact_report import validate_fact_report
    ctx, audit, report, receipt = [json.loads(original(root, row[k])) for k in ('context', 'audit', 'report', 'receipt')]
    checked = validate_fact_report(ctx, report)
    require(audit['ok'] and audit['semantic_review'] and not audit['skip_audit'] and audit['result'] == ctx
            and receipt['ok'] and receipt['report'] == report and all(receipt['result'].get(k) == v for k, v in checked.items())
            and row['head'] == ctx['clear_state']['head'] and row['tree'] == tree(repo, row['head'])
            and tree_digest(repo, row['head']) == ctx['worktree_sha256'] and row['decision'] == checked['decision']
            and all(ctx[k] == row[k] for k in ('against', 'context_sha256', 'rules_sha256', 'worktree_sha256', 'input_identity')),
            'Fact 历史轮次原件不符')
    return ctx, report


def replay(repo, root, body):
    previous = None
    payload = body['payload']
    for ref in payload['round_refs']:
        row = json.loads(original(root, ref))
        require(row['identity'] == body['identity'] and row['requested_base'] == payload['requested_base']
                and row['previous_round_sha256'] == previous, 'Fact 历史轮次断链')
        verify_round(repo, root, row)
        folder = root / 'fact' / row['head'] / row['context_sha256']
        require(read_json(safe(folder / (digest(json.loads(original(root, row['report']))) + '.json'))) == row,
                'Fact 历史回执已变化')
        previous = ref['sha256']
    require(previous == payload['final_round_sha256'] and row['decision'] == 'pass', '缺少最终 Fact 通过回执')
