"""不调用真实 LLM，验证 CI 多路执行和失败时的报告边界。"""
import importlib.util
import json
from copy import deepcopy
from pathlib import Path
from types import SimpleNamespace

import pytest

from conftest import skill_dir
from mdf_core.foundation.errors import MDFError
from mdf_core.reviewing.context import fingerprint
from mdf_core.reviewing.report import validate
from mdf_core.reviewing.scope import assigned_paths, filter_diff, selected_diff
from mdf_test_support import git
from support_delivery import local_repo


def load(name):
    path = skill_dir('mdf') / 'assets/ci' / (name + '.py')
    spec = importlib.util.spec_from_file_location('ci_example_' + name, path)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def ctx(**overrides):
    result = {'schema_version': 3, 'source': 'feature/x', 'target': 'develop', 'kind': 'feature',
              'delivery_base': 'a' * 40, 'review_base': 'a' * 40, 'review_head': 'b' * 40,
              'policy_ref': 'c' * 40, 'rules_sha256': 'rules', 'incomplete': [], 'paths': ['a.py', 'b.py'],
              'round': 'initial', 'roster': {'reviewers': 2, 'review_strategy': 'partition'}, 'previous_report': None}
    result.update(overrides)
    result['context_sha256'] = fingerprint(result)
    return result


def report(context, reviewers):
    result = {key: context[key] for key in
              ('source', 'delivery_base', 'review_base', 'review_head', 'policy_ref', 'rules_sha256', 'context_sha256')}
    result.update(schema_version=3, decision='pass', incomplete=[], reviewers=reviewers, adjudications=[])
    return result


@pytest.mark.parametrize('incremental', [False, True])
def test_ci_runner_keeps_independent_partition_and_owner_boundary(monkeypatch, tmp_path, incremental):
    module = load('review')
    a = 'diff --git a/a.py b/a.py\n@@ -1 +1 @@\n-old\n+first\n'
    b = 'diff --git a/b.py b/b.py\n@@ -1 +1 @@\n-old\n+second\n'
    previous = {'reviewers': [{'findings': [{'id': 'r1-f1'}]}, {'findings': [{'id': 'r2-f1'}]}]} if incremental else None
    context = ctx(diff=a + b, target_paths=['other.py'], target_diff='target', artifacts={'CHANGE.md': 'change'},
                  rules={'mdf': 'protocol'}, round='incremental' if incremental else 'initial', previous_report=previous)
    original = deepcopy(context)
    repo = tmp_path / 'checkout'
    repo.mkdir()
    monkeypatch.setattr(module, 'context', lambda *args, **kwargs: context)
    monkeypatch.setattr(module, 'sha', lambda *args: context['review_head'])
    monkeypatch.setattr(module, 'snapshot', lambda *args: ['same', '', ''])
    calls = []
    def invoke(repo, backend, prompt, body, schema, prefix):
        calls.append(body)
        if 'reviewers' in body:
            return report(context, body['reviewers'])
        rows = [{'id': name, 'state': 'resolved', 'evidence': '已复核'} for name in ('r1-f1', 'r2-f1')] if incremental else []
        return {'id': 'r' + str(len(calls)), 'rules_sha256': 'rules', 'paths': body['assigned_paths'],
                'incomplete': [], 'findings': [], 'previous_findings': rows}
    monkeypatch.setattr(module, 'invoke', invoke)
    args = SimpleNamespace(repo=str(repo), source='feature/x', head='HEAD', policy_ref='develop',
                           backend='codex', output_dir=str(tmp_path / 'output'))
    assert module.run(args) == 0
    assert calls[0]['assigned_paths'] == ['a.py'] and calls[1]['assigned_paths'] == ['b.py']
    for index, diff in enumerate((a, b)):
        body = calls[index]
        assert body['context'] == {**original, 'paths': body['assigned_paths'], 'diff': diff}
        assert body['context']['context_sha256'] == original['context_sha256']
        assert body['owned_previous_findings'] == (previous['reviewers'][index]['findings'] if incremental else [])
    assert context == calls[2]['context'] == json.loads((tmp_path / 'output/context.json').read_text()) == original
    assert 'reviewers' not in calls[0] and 'reviewers' not in calls[1]
    assert len(calls[2]['reviewers']) == 2
    assert json.loads((tmp_path / 'output/checked.json').read_text())['valid']


def test_assigned_paths_preserves_order_and_independent_copies():
    paths = ['a', 'b', 'c', 'd', 'e']
    assert assigned_paths(paths, {'review_strategy': 'partition', 'reviewers': 2}) == [['a', 'c', 'e'], ['b', 'd']]
    assert assigned_paths(paths, {'review_strategy': 'partition', 'reviewers': 1}) == [paths]
    first, second = assigned_paths(paths, {'review_strategy': 'replicate', 'reviewers': 2})
    assert first == second == paths
    assert first is not second and first is not paths and second is not paths


def test_filter_diff_preserves_blocks_and_ignores_header_text_in_hunks():
    ordinary = ('diff --git a/a.py b/a.py\n@@ -1,2 +1,2 @@\n diff --git a/x b/x\n'
                '-diff --git a/y b/y\n+diff --git a/z b/z\n')
    spaced = 'diff --git a/one b/two words b/one b/two words\nnew file mode 100644\n'
    quoted = r'diff --git "a/\344\270\255\"\\\t.py" "b/\344\270\255\"\\\t.py"' + '\nnew file mode 100644\n'
    binary = 'diff --git a/raw b/raw\nBinary files a/raw and b/raw differ'
    diff = ordinary + spaced + quoted + binary
    assert filter_diff(diff, ['raw', 'a.py']) == ordinary + binary
    assert filter_diff(diff, ['one b/two words', '中"\\\t.py']) == spaced + quoted
    assert filter_diff(diff, ['one', 'two words', 'x', 'y', 'z']) == ''
    assert filter_diff(diff, []) == filter_diff('', ['raw']) == ''
    unknown = ('diff --git unexpected\nopaque\n'
               'diff --git a/old b/new\nopaque\n'
               'diff --git "a/old" "b/new"\nopaque\n'
               'diff --git a/x  b/x\nopaque\n')
    assert filter_diff(unknown + diff, ['raw']) == unknown + binary


@pytest.mark.parametrize('escaped', [r'\x41', r'\400', r'\12', r'\128', r'\q', r'\377', '\\'])
def test_filter_diff_keeps_invalid_git_quotes(escaped):
    block = f'diff --git "a/{escaped}" "b/{escaped}"\nopaque\n'
    assert filter_diff(block, ['other']) == block


@pytest.mark.parametrize('escaped, path', [
    (r'\\x41', r'\x41'),
    (r'\a\b\f\n\r\t\v', '\a\b\f\n\r\t\v'),
])
def test_filter_diff_matches_git_escapes_once(escaped, path):
    block = f'diff --git "a/{escaped}" "b/{escaped}"\nopaque\n'
    assert filter_diff(block, [path]) == block
    assert filter_diff(block, ['A']) == ''


@pytest.mark.parametrize('quote_path', ['true', 'false'])
def test_filter_diff_matches_selected_diff(tmp_path, quote_path):
    repo = local_repo(tmp_path)
    git(repo, 'config', 'core.quotePath', quote_path)
    paths = ['src/service.py', 'two words', 'one b/more b/end', '中文.py', '中"文\\\t\n.py', r'\x41', 'binary']
    for name in paths:
        path = repo / name
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_bytes(b'\0binary' if name == 'binary' else b'diff --git a/fake b/fake\n')
    git(repo, 'add', '--all')
    diff = selected_diff(repo, 'HEAD', None, paths)
    assert 'Binary files' in diff and '+diff --git a/fake b/fake' in diff
    for selected in (paths, paths[::2], paths[1::2], [], *([p] for p in paths)):
        assert filter_diff(diff, selected) == selected_diff(repo, 'HEAD', None, selected)


@pytest.mark.parametrize('paths, claims, valid', [
    (['a', 'b'], [['a'], ['b']], True),
    (['a', 'a'], [['a'], ['a']], False),
    (['a', 'b'], [['b'], ['a']], False),
    (['a', 'b'], [['a', 'b'], []], False),
    (['a', 'b'], [['a'], []], False),
    (['a', 'b'], [['a', 'a'], ['b']], False),
    (['a', 'b'], [['a', 'c'], ['b']], False),
    (['a', 'b'], [['a', {}], ['b']], False),
    (['a'], [['a'], []], True),
    (['a', 'b', 'c'], [['c', 'a'], ['b']], True),
])
def test_validate_partition_coverage(paths, claims, valid):
    context = ctx(paths=paths)
    reviewers = [{'id': f'r{i}', 'rules_sha256': 'rules', 'paths': own, 'incomplete': [],
                  'findings': [], 'previous_findings': []} for i, own in enumerate(claims, 1)]
    result = report(context, reviewers)
    if valid:
        assert validate(context, result)['valid']
    else:
        with pytest.raises(MDFError) as exc:
            validate(context, result)
        assert exc.value.code == 'invalid_review_report'


@pytest.mark.parametrize('raw', ['invalid JSON', '{"type":"result","subtype":"error"}',
                                 '{"subtype":"success","result":"not JSON"}'])
def test_cursor_output_failure_keeps_logs(monkeypatch, tmp_path, raw):
    module = load('review')
    monkeypatch.setattr(module.subprocess, 'run', lambda *a, **kw: SimpleNamespace(returncode=0, stdout=raw, stderr='details'))
    with pytest.raises(MDFError):
        module.invoke(tmp_path, 'cursor', 'review', {}, tmp_path / 'schema', tmp_path / 'reviewer')
    assert (tmp_path / 'reviewer.stdout.log').read_text() == raw
    assert (tmp_path / 'reviewer.stderr.log').read_text() == 'details'


def test_ci_runner_rejects_output_directory_in_checkout(tmp_path):
    module = load('review')
    args = SimpleNamespace(repo=str(tmp_path), output_dir=str(tmp_path / 'output'))
    with pytest.raises(MDFError, match='checkout 外'):
        module.run(args)


def test_contract_switch_fast_path_skips_reviewers(monkeypatch, tmp_path):
    module = load('review')
    repo = tmp_path / 'checkout'
    repo.mkdir()
    head = 'a' * 40
    monkeypatch.setattr(module, 'sha', lambda *args: head)
    monkeypatch.setattr(module, 'snapshot', lambda *args: [head, '', '', ''])
    monkeypatch.setattr(module, 'valid_contract_source', lambda *args: True)
    args = SimpleNamespace(
        repo=str(repo), source='codex/contract-switch', head='HEAD', policy_ref='master',
        target='master', backend='codex', output_dir=str(tmp_path / 'output'),
    )
    assert module.run(args) == 0
    proof = json.loads((tmp_path / 'output' / 'contract-switch.json').read_text())
    assert proof['decision'] == 'pass'
    assert proof['source'] == 'codex/contract-switch'


def test_publisher_stale_head_does_not_publish(monkeypatch, tmp_path):
    module, context = load('publish'), ctx()
    reviewers = [{'id': f'r{i}', 'rules_sha256': 'rules', 'paths': [path], 'incomplete': [],
                  'findings': [], 'previous_findings': []} for i, path in enumerate(context['paths'])]
    (tmp_path / 'context.json').write_text(json.dumps(context))
    (tmp_path / 'report.json').write_text(json.dumps(report(context, reviewers)))
    class Forge:
        def get(self, number):
            return {'state': 'open', 'source': 'feature/x', 'target': 'develop', 'head': 'changed'}
        def api(self, *args):
            pytest.fail('陈旧 head 不得发写请求')
    monkeypatch.setattr(module, 'origin', lambda *args: {})
    monkeypatch.setattr(module, 'Forge', lambda *args: Forge())
    args = SimpleNamespace(repo=str(tmp_path), provider='github', number=1,
                           context_file=str(tmp_path / 'context.json'), report_file=str(tmp_path / 'report.json'))
    with pytest.raises(ValueError, match='已变化'):
        module.publish(args)


def test_ci_runner_detects_reviewer_writing_checkout(monkeypatch, tmp_path):
    module, context = load('review'), ctx()
    repo = local_repo(tmp_path)
    monkeypatch.setattr(module, 'context', lambda *args, **kwargs: context)
    monkeypatch.setattr(module, 'sha', lambda *args: context['review_head'])
    def invoke(*args):
        (repo / 'unexpected.txt').write_text('reviewer 越界修改\n')
        return {'id': 'r1', 'paths': ['a.py']}
    monkeypatch.setattr(module, 'invoke', invoke)
    args = SimpleNamespace(repo=str(repo), source='feature/x', head='HEAD', policy_ref='develop',
                           backend='cursor', output_dir=str(tmp_path / 'output'))
    with pytest.raises(MDFError, match='只读边界'):
        module.run(args)
    assert (repo / 'unexpected.txt').exists()


def test_ci_runner_refuses_dirty_checkout_before_starting_llm(monkeypatch, tmp_path):
    module, context = load('review'), ctx()
    repo = local_repo(tmp_path)
    (repo / 'src/service.py').write_text('uncommitted = True\n')
    monkeypatch.setattr(module, 'context', lambda *args, **kwargs: context)
    monkeypatch.setattr(module, 'sha', lambda *args: context['review_head'])
    monkeypatch.setattr(module, 'invoke', lambda *args: pytest.fail('脏 checkout 不得启动 LLM'))
    args = SimpleNamespace(repo=str(repo), source='feature/x', head='HEAD', policy_ref='develop',
                           backend='codex', output_dir=str(tmp_path / 'output'))
    with pytest.raises(MDFError, match='checkout 必须干净'):
        module.run(args)


def test_ci_runner_rejects_against_before_starting_agent(monkeypatch, tmp_path, capsys):
    module = load('review')
    monkeypatch.setattr(module, 'invoke', lambda *args: pytest.fail('不得启动 Agent'))
    monkeypatch.setattr(module.sys, 'argv', [
        'review.py', '--repo', str(tmp_path), '--output-dir', str(tmp_path / 'output'),
        '--backend', 'codex', '--against', 'HEAD',
    ])
    with pytest.raises(SystemExit) as exc:
        module.main()
    assert exc.value.code == 2
    assert 'unrecognized arguments: --against HEAD' in capsys.readouterr().err
    assert not (tmp_path / 'output').exists()
