"""独立 against 审查：历史版本与当前 HEAD 的只读审阅（要求 clean worktree）。"""
from pathlib import Path

from mdf_core.execution.modules import parse_modules
from mdf_core.foundation.yamlutil import parse_yaml
from .planning import freeze
from mdf_core.reviewing.worktree import sha
from mdf_core.reviewing.context import fingerprint, rules_fingerprint
from mdf_core.reviewing.policy import current_policy
from mdf_core.workspace.gitutil import ensure_clean
from mdf_core.workspace.project_rules import load_project_rule
from mdf_core.reviewing.schema import check


def against_context(repo, against, max_shards=None):
    max_shards = 1 if max_shards is None else max_shards
    ensure_clean(repo)
    base = sha(repo, against)
    head = sha(repo, 'HEAD')
    local = current_policy(repo)
    config = parse_modules(parse_yaml(local['modules']))
    protocol = Path(__file__).resolve().parents[3] / 'references/reviewer-protocol.md'
    rules = {'modules': local['modules'], 'agents': local['agents'], 'mdf': protocol.read_text(encoding='utf-8'),
             'project': load_project_rule(repo, local['manifest'], 'code-review')}
    from .prepare import rule_changes
    review = freeze(repo, base, head, config, rules, max_shards=max_shards, rules_changed=rule_changes(repo, base, head, False))
    result = {'schema_version': 3, 'mode': 'against', 'scope': 'head',
              'against': base, 'head': head, 'max_shards': max_shards, **review,
              'rules': rules, 'rules_sha256': rules_fingerprint(rules), 'incomplete': []}
    result['context_sha256'] = fingerprint(result)
    return result


def validate_against_report(context, report):
    from mdf_core.reviewing.report import require, receipts, schema
    check(report, schema(True))
    required = {'max_shards', 'schema_version', 'mode', 'scope', 'against', 'head',
                'paths', 'review_plan', 'rules', 'rules_sha256', 'context_sha256', 'incomplete'}
    require(required <= set(context), 'context 缺少必需字段')
    require(not {'source', 'delivery_base', 'roster', 'artifacts'} & set(context), '独立 context 不接受交付字段')
    require(context['schema_version'] == 3 and context['scope'] == 'head', 'context 模式无效')
    require(isinstance(context['paths'], list) and all(isinstance(p, str) for p in context['paths']), 'context paths 无效')
    require(isinstance(context['incomplete'], list), 'context incomplete 无效')
    original = {k: v for k, v in context.items() if k != 'context_sha256'}
    require(context['context_sha256'] == fingerprint(original), 'context 内容与指纹不符')
    require(context['rules_sha256'] == rules_fingerprint(context['rules']), 'context 规则与指纹不符')
    require(type(context.get('max_shards')) is int and context['review_plan'].get('max_shards') == context['max_shards'], '独立上限不一致')
    for key in ('mode', 'max_shards', 'against', 'head', 'rules_sha256', 'context_sha256'):
        require(report[key] == context[key], f'报告 {key} 与本轮不符')
    require(sorted(report['paths']) == sorted(context['paths']), '报告路径覆盖不完整')
    require(report['plan_mode'] == context['review_plan']['mode'], '计划模式不符')
    rows, boundary = report['shard_reports'], report['boundary_review']
    found, _ = receipts(context, rows, boundary)
    require(sorted(report['findings'], key=lambda f: f['id']) == [found[k] for k in sorted(found)], '汇总遗漏或改写 finding')
    decision = report['decision']
    if report['incomplete'] or context['incomplete'] or any(r['incomplete'] or r.get('unreviewed') for r in [*rows, boundary]):
        require(decision == 'error', '未审查不得作为报告结束')
    elif any(f['priority'] <= 1 for f in report['findings']):
        require(decision in {'changes_requested', 'needs-review', 'error'}, '阻断项不能批准')
    if decision == 'needs-review':
        require(bool(report['findings']), 'needs-review 必须有已审 finding')
    if decision == 'changes_requested':
        require(bool(report['findings']), 'request changes 需要 findings')
    return {'valid': True, 'decision': decision, 'against': context['against'], 'head': context['head']}
