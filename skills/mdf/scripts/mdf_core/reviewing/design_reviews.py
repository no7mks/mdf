"""定向 design 审阅在首次消费处绑定，之后只核对固定区间与原件。"""
import hashlib
from pathlib import Path

from mdf_core.execution.modules import source_modules
from mdf_core.lifecycle.delivery_state import digest
from mdf_core.lifecycle.incremental_plan import CONTRACTS
from mdf_core.workspace.gitutil import git_common_dir
from .attempt import delivery_at, identity
from .evidence import current_session, read_recorded_json
from .fact_report import validate_fact_report
from .fact_rules import manifest_at_tree
from .git_evidence import blob_contents
from .materials import fail, material_gap
from .report import require
from .rule_review import declarations, direct_input, ordinary_changes, rule_blob
from .scope import changed_paths, review_document, selected_diff
from .worktree import git


KEY = 'design_rule_reviews'


def folder(repo, data):
    return git_common_dir(repo) / 'mdf/review-runs' / digest(identity(repo, data)) / 'design'


def tree_digest(repo, ref):
    files = {}
    for entry in filter(None, git(repo, 'ls-tree', '-rz', ref).stdout.split('\0')):
        header, name = entry.split('\t', 1)
        mode, kind, oid = header.split()
        if mode == '160000':
            continue
        require(mode in {'100644', '100755'} and kind == 'blob', f'Fact 固定树包含特殊文件 {name}')
        files[name] = (mode, oid)
    hashes = {oid: hashlib.sha256(raw).hexdigest() for oid, raw in blob_contents(repo, (v[1] for v in files.values()))}
    return digest({path: dict(mode=mode, sha256=hashes[oid]) for path, (mode, oid) in files.items()})


def evidence(repo, data, left, head, path, commits):
    source = folder(repo, data) / f'{left}..{head}.json'
    require(source.is_file() and source.resolve() == source, f'须恢复 design 交接原件 {source}')
    session = current_session(repo)
    statement = read_recorded_json(source, session, consumer='design_review')
    ident = identity(repo, data)
    require(isinstance(statement, dict) and statement.get('identity') == ident and statement.get('left') == left
            and statement.get('head') == head and statement.get('decision') == 'no_impact',
            f'design 结论或端点不符 {source}')
    for key in ('reviewer', 'evidence', 'rationale', 'audit', 'context', 'report', 'receipt'):
        require(isinstance(statement.get(key), str) and statement[key].strip(), f'{source} 缺少 {key}')
    originals = {'statement': source}
    for key in ('audit', 'context', 'report', 'receipt'):
        file = Path(statement[key])
        require(file.is_absolute() and file.resolve() == file and file.is_file()
                and not file.is_relative_to(repo), f'须恢复仓外原件 {file}')
        originals[key] = file
    audit, context, report, receipt = (
        read_recorded_json(originals[k], session, consumer='design_review')
        for k in ('audit', 'context', 'report', 'receipt')
    )
    refs = {
        k: dict(
            path=str(p),
            sha256=session._files[str(p)][5] if session is not None and str(p) in session._files
            else hashlib.sha256(p.read_bytes()).hexdigest(),
        )
        for k, p in originals.items()
    }
    require(isinstance(audit, dict) and isinstance(context, dict) and audit.get('ok') is True
            and audit.get('mode') == 'against' and audit.get('semantic_review') is True
            and audit.get('skip_audit') is False and audit.get('result') == context and 'clear_state' not in context
            and context.get('against') == left and context.get('worktree_sha256') == tree_digest(repo, head),
            f'须在 {head} 提供原 fact-audit --against {left} 结果')
    result = validate_fact_report(context, report)
    require(isinstance(receipt, dict) and receipt.get('ok') is True and receipt.get('result') == result
            and receipt.get('report') == report and result['decision'] == 'pass', f'Fact 回执不符 {source}')
    net = changed_paths(repo, left, head)
    # 已逐项验过材料。除规则本身，只有未忽略的文档或实现根下的材料进入 Fact patch。
    config, modules = source_modules(repo, head)
    manifest = manifest_at_tree(repo, head, required=True)
    roots = [Path(p) for p in manifest.get('implementation_roots') or [] if isinstance(p, str)]
    expected = sorted(p for p in net if p == path or not config.is_ignored(p)
                      and (review_document(p) or any(root in Path(p).parents for root in roots)))
    require(context['paths'] == expected and context.get('diff') == selected_diff(repo, left, head, expected),
            f'Fact 差异不符 {source}')
    require(isinstance(context['rules'], dict) and context['rules'].get('manifest') == manifest
            and context['rules'].get('modules') == modules and not context.get('staged_diff')
            and isinstance(context.get('input_identity'), dict) and context['input_identity'].get('tool_sha256'),
            f'Fact 原工作区输入不符 {source}')
    ends = {}
    project = context['rules'].get('project')
    require(isinstance(project, dict), f'Fact 缺少项目规则 {source}')
    for ref, side in ((left, 'base'), (head, 'worktree')):
        rule = rule_blob(repo, ref, 'design', path)
        ends[side] = {k: rule.pop(k) for k in ('oid', 'mode')}
        ends[side]['sha256'] = rule['sha256']
        require(isinstance(project.get(side), list) and rule in project[side], f'Fact 规则不符 {ref}:{path}')
    if path not in net:
        reverted = statement.get('reverted_changes')
        require(isinstance(reverted, list) and len(reverted) == len(commits),
                f'{source} 须逐笔提供 {path} 的抵消依据')
        for row, review in zip(commits, reverted):
            start, end = row['left'], row['head']
            patch = selected_diff(repo, start, end, [path])
            checksum = hashlib.sha256(patch.encode()).hexdigest()
            require(patch and isinstance(review, dict) and review.get('path') == path
                    and review.get('left') == start and review.get('head') == end
                    and review.get('diff_sha256') == checksum
                    and isinstance(review.get('evidence'), str) and review['evidence'].strip(),
                    f'{start}..{end} {path} 抵消依据不符，须核对原始 diff 和独立审阅定位')
            row.update(diff_sha256=checksum, evidence=review['evidence'])
    if session is not None:
        for k, p in originals.items():
            msg = f'须恢复 design 交接原件 {p}' if k == 'statement' else f'须恢复仓外原件 {p}'
            session.record_bound_file(
                p,
                expected_sha256=refs[k]['sha256'],
                stamp=session._files.get(str(p)),
                message=msg,
                consumer='design_review',
            )
    return dict(identity=ident, left=left, head=head, paths=[path], endpoints=ends, changes=commits,
                decision='no_impact', reviewer=statement['reviewer'], evidence=statement['evidence'],
                rationale=statement['rationale'], argv=['fact-audit', '--repo', '.', '--against', left], originals=refs)


def review_segments(repo, left, head, data, fixed=None, *, proofs=None):
    """仅在实际命中的 design commit 上定位交接件。返回已核验的逐笔差异。"""
    if fixed is not None:
        require(isinstance(fixed, list) and all(isinstance(row, dict) and 'left' in row and 'head' in row for row in fixed),
                'design 审阅引用不完整')
    # 普通轮可包含区间外的 merge。只对选中的 design 区间及调用方指定的材料段执行单亲检查。
    commits = ordinary_changes(repo, left, head)
    refs = [left, *(tip for tip, _, _ in commits)]
    found, covered = [], set()
    rules = declarations(repo, left) if commits else {}
    for i, (tip, _, touched) in enumerate(commits, 1):
        old = rules
        if '.mdf/manifest.yaml' in touched:
            rules = declarations(repo, tip)
        path = old.get('design')
        if path not in touched or (tip, path) in covered:
            continue
        if fixed is None:
            paths = folder(repo, data)
            candidates = [(a, b) for a, start in enumerate(refs[:i]) for b, end in enumerate(refs[i:], i)
                          if (paths / f'{start}..{end}.json').is_file()]
        else:
            candidates = [(refs.index(r['left']), refs.index(r['head'])) for r in fixed
                          if r['left'] in refs and r['head'] in refs and refs.index(r['left']) < i <= refs.index(r['head'])]
        if len(candidates) != 1:
            fail('缺少唯一的 design 定向审阅', left=left, head=head, commit=tip, path=path, reason='design_review',
                 next_action='恢复固定区间原件，未冻结且影响不明时确认后走完整轮')
        a, b = candidates[0]
        require(not found or refs.index(found[-1]['head']) <= a, 'design 区间重叠')
        rows = []
        for end, start, items in commits[a:b]:
            for ref in (start, end):
                delivery_at(repo, ref, data)
                mapping = declarations(repo, ref)
                config = source_modules(repo, ref)[0]
                require(mapping.get('design') == path and mapping.get('code-review') != path and path not in CONTRACTS
                        and not direct_input(path, [config]) and not config.fact_owns(path),
                        f'{ref}:{path} 非专属 design 规则，须完整审查')
            row = items.get(path)
            if row:
                require(not row['binary'] and row['old'] == row['new'] and row['old'] in {'100644', '100755'},
                        f'{end}:{path} 非普通文本变化')
                rows.append(dict(left=start, head=end, before=rule_blob(repo, start, 'design', path)['sha256'],
                                 after=rule_blob(repo, end, 'design', path)['sha256']))
                covered.add((end, path))
        material_gap(repo, refs[a], refs[b], data, proofs=proofs, reviewed=covered)
        found.append(evidence(repo, data, refs[a], refs[b], path, rows))
    require(fixed is None or fixed == found, 'design 审阅绑定缺失或已变化')
    return found, covered


def reviewed_gap(repo, left, head, data, *, proofs=None, frozen=None):
    fixed = frozen.get(KEY, []) if frozen is not None else None
    found, covered = review_segments(repo, left, head, data, fixed, proofs=proofs)
    material_gap(repo, left, head, data, proofs=proofs, reviewed=covered)
    return {KEY: found} if found else {}
