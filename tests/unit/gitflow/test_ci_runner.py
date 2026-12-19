"""不调用真实 LLM，验证 CI 多路执行和失败时的报告边界。"""
import importlib.util
import json
from copy import deepcopy
from pathlib import Path
from types import SimpleNamespace

import pytest

from conftest import skill_dir
from mdf_core.foundation.errors import MDFError
from mdf_core.reviewing.context import fingerprint, rules_fingerprint
from mdf_core.reviewing.report import validate
from mdf_core.reviewing.scope import filter_diff, selected_diff
from mdf_test_support import git
from support_delivery import local_repo
from support_review import passing, shard, synthetic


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
    result.setdefault('rules', {'mdf': 'protocol'})
    result['rules_sha256'] = rules_fingerprint(result['rules'])
    paths = sorted(set(result['paths']))
    slots = [dict(slot_id=f'r{i+1}', shard_id=f's{i+1:02}-m', paths=group, shard_digest=str(i), binary=[])
             for i, group in enumerate([[paths[0]], paths[1:]] if len(paths) > 1 else [paths])]
    assignments = {slot['slot_id']: [] for slot in slots}
    assignments['boundary'] = []
    if result['previous_report']:
        for row in result['previous_report']['reviewers']:
            for finding in row['findings']:
                key = next(s['slot_id'] for s in slots if finding['path'] in s['paths'])
                assignments[key].append(dict(finding, untouched_path=False))
    result['review_plan'] = dict(slots=slots, mode='sharded', effective_strategy='partition', plan_sha256='digest',
                                 left=result['review_base'], head=result['review_head'], size={}, dirty=False, integration={},
                                 round_number=2 if result['previous_report'] else 1, assigned_previous_findings=assignments, boundaries=[])
    synthetic(result)
    result['context_sha256'] = fingerprint(result)
    return result


def report(context, reviewers):
    result = passing(context)
    for row, claim in zip(result['reviewers'], reviewers):
        items = {v['layer_checks'][0]['location']['path']: v for v in row['reviewed']}
        row['reviewed'] = [items.get(str(p), dict(item=999, layer_checks=[])) for p in claim['paths']]
    if len(reviewers) > len(result['reviewers']):
        result['reviewers'].extend(reviewers[len(result['reviewers']):])
    return result


@pytest.mark.parametrize('incremental', [False, True])
def test_ci_runner_keeps_independent_partition_and_owner_boundary(monkeypatch, tmp_path, incremental):
    module = load('review')
    a = 'diff --git a/a.py b/a.py\n@@ -1 +1 @@\n-old\n+first\n'
    b = 'diff --git a/b.py b/b.py\n@@ -1 +1 @@\n-old\n+second\n'
    previous = passing(ctx()) if incremental else None
    if incremental:
        for i, row in enumerate(reversed(previous['reviewers']), 1):
            from support_review import issue
            row['findings'] = [issue(ctx(), f"r1-{row['id']}-f1", 'a.py' if i == 1 else 'b.py', priority=2)]
    context = ctx(diff=a + b, target_paths=['other.py'], target_diff='target', artifacts={'CHANGE.md': 'change'},
                  rules={'mdf': 'protocol'}, round='incremental' if incremental else 'initial', previous_report=previous)
    original = deepcopy(context)
    repo = tmp_path / 'checkout'
    repo.mkdir()
    monkeypatch.setattr(module, 'context', lambda *args, **kwargs: context)
    monkeypatch.setattr(module, 'sha', lambda *args: context['review_head'])
    monkeypatch.setattr(module, 'snapshot', lambda *args: ['same', '', ''])
    import measure_code
    monkeypatch.setattr(measure_code, 'measure', lambda *a, **kw: {})
    calls = []
    def invoke(repo, backend, prompt, body, schema, prefix):
        calls.append(body)
        if 'slot' not in body:
            return dict(decision='pass', incomplete=[], adjudications=[])
        return shard(body)
    monkeypatch.setattr(module, 'invoke', invoke)
    args = SimpleNamespace(repo=str(repo), source='feature/x', head='HEAD', policy_ref='develop',
                           backend='codex', output_dir=str(tmp_path / 'output'))
    assert module.run(args) == 0
    for i, diff in enumerate((a, b)):
        body = calls[i]
        assert 'diff' not in body and body['slot']['paths'] == [context['paths'][i]]
        assert body['context_sha256'] == original['context_sha256']
        assert not {'previous_report', 'artifacts', 'target_diff', 'reviewers'} & body.keys()
        assert [f['path'] for f in body['assigned_previous_findings']] == (body['slot']['paths'] if incremental else [])
    assert context == json.loads((tmp_path / 'output/context.json').read_text()) == original
    assert len(calls) == 3 and not {'diff', 'reviewers', 'artifacts', 'target_diff'} & calls[2].keys()
    assert calls[2]['context']['context_sha256'] == context['context_sha256']
    assert len(json.loads((tmp_path / 'output/report.json').read_text())['reviewers']) == 2
    assert json.loads((tmp_path / 'output/checked.json').read_text())['valid']


def test_partition_preserves_group_order_and_replicate_copies():
    from mdf_core.execution.modules import ModulesConfig
    from mdf_core.reviewing.sharding import plan_review
    paths = ['a', 'b', 'c', 'd', 'e']
    rows = {p: dict(added=1, deleted=0, is_binary=False, diff_bytes=10, diff_sha256=p) for p in paths}
    for count in (1, 2):
        plan = plan_review(paths, ModulesConfig(), rows, {}, roster={'review_strategy': 'partition', 'reviewers': count})
        assert [s['paths'] for s in plan['slots']] == [paths]
    plan = plan_review(paths, ModulesConfig(), rows, {}, roster={'review_strategy': 'replicate', 'reviewers': 2})
    first, second = [s['paths'] for s in plan['slots']]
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
    with pytest.raises(MDFError):
        filter_diff(unknown + diff, ['raw'])


@pytest.mark.parametrize('escaped', [r'\x41', r'\400', r'\12', r'\128', r'\q', r'\377', '\\'])
def test_filter_diff_rejects_invalid_git_quotes(escaped):
    block = f'diff --git "a/{escaped}" "b/{escaped}"\nopaque\n'
    with pytest.raises(MDFError):
        filter_diff(block, ['other'])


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
    (['a'], [['a'], []], False),
    (['a', 'b', 'c'], [['a'], ['c', 'b']], True),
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
def test_codex_missing_output_keeps_logs(monkeypatch, tmp_path, raw):
    module = load('review')
    monkeypatch.setattr(module.subprocess, 'run', lambda *a, **kw: SimpleNamespace(returncode=0, stdout=raw, stderr='details'))
    with pytest.raises(MDFError):
        module.invoke(tmp_path, 'codex', 'review', {}, tmp_path / 'schema', tmp_path / 'reviewer')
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
    import measure_code
    monkeypatch.setattr(measure_code, 'measure', lambda *a, **kw: {})
    def invoke(*args):
        (repo / 'unexpected.txt').write_text('reviewer 越界修改\n')
        return {'id': 'r1', 'paths': ['a.py']}
    monkeypatch.setattr(module, 'invoke', invoke)
    args = SimpleNamespace(repo=str(repo), source='feature/x', head='HEAD', policy_ref='develop',
                           backend='codex', output_dir=str(tmp_path / 'output'))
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


@pytest.mark.parametrize('request_text', ['优先用 最强推理模型，备用另一模型', 'gpt-5.4, claude-opus-4-6'])
def test_ci_uses_backend_model_for_shards_and_boundary(tmp_path, monkeypatch, request_text):
    from mdf_core.execution.modules import ModulesConfig
    from mdf_core.reviewing.sharding import plan_review
    module = load('review')
    roster = dict(reviewers=2, models={'code-review': request_text})
    rows = {'a.py': dict(added=1, deleted=0, is_binary=False, diff_bytes=10, diff_sha256='abc')}
    slots = plan_review(rows, ModulesConfig(), rows, {}, roster=roster)['slots']

    def run(command, **kwargs):
        assert command[0] == 'codex'
        assert '--model' not in command and json.loads(kwargs['input']) == body
        Path(command[command.index('-o') + 1]).write_text('{}')
        return SimpleNamespace(returncode=0, stdout='events', stderr='')

    monkeypatch.setattr(module.subprocess, 'run', run)
    for body in [dict(slot=slots[0]), dict(slot=slots[1]), dict(boundaries=[], model=slots[0]['model'])]:
        assert module.invoke(tmp_path, 'codex', 'review', body, tmp_path / 'schema', tmp_path / 'reviewer') == {}


def test_owner_excerpts_follow_new_lines_and_external_contracts():
    patch = ('diff --git a/a.py b/a.py\n@@ -1,6 +1,3 @@\n' + ''.join(f'-old{i}\n' for i in range(6))
             + '\\ No newline at end of file\n+new1_bug_here\n+new2\n+new3\n')
    contract = '@@ -20,2 +20,2 @@\n context\n-bad\n+fixed\n'
    context = ctx(diff=patch, contract_diffs={'schemas/api.proto': contract})
    found = dict(first=dict(path='a.py', line=1), missing=dict(path='a.py', line=4), external=dict(path='schemas/api.proto', line=21))
    owner = load('review').owner_input(context, found, set(), [], dict(incomplete=[]))
    assert owner['findings'] == list(found.values()) and 'excerpts' not in owner
    assert 'new1_bug_here' not in json.dumps(owner)


def test_indexed_ci_retry_and_failed_last_write(monkeypatch, tmp_path):
    from mdf_core.reviewing import local_context
    runner = load('review')
    repo = tmp_path / 'repo'
    repo.mkdir()
    output = tmp_path / ('中文"目录' * 12) / 'out'
    data = ctx(paths=[f'src/{i:04}-' + '长' * 40 + '.py' for i in range(820)])
    for slot in data['review_plan']['slots']:
        slot['measurement'] = dict(files=[], packages=[])
    data['context_sha256'] = fingerprint({k: v for k, v in data.items() if k != 'context_sha256'})
    monkeypatch.setattr(runner, 'context', lambda *_: data)
    monkeypatch.setattr(runner, 'snapshot', lambda *_: ['same', '', ''])
    monkeypatch.setattr(runner, 'sha', lambda *_: data['review_head'])
    calls = []
    def invoke(repo, backend, prompt, body, schema, prefix):
        calls.append(prefix.name)
        if 'slot' not in body:
            return dict(decision='pass', incomplete=[], adjudications=[])
        if 'item_pages' in body:
            assert str(output / 'indexes') in prompt
            entries = []
            for page in body['item_pages']:
                index = output / 'indexes' / ('index-' + page['sha256'] + '.json')
                entries.extend(json.loads(index.read_text())['items'])
            body = dict(body, slot=dict(body['slot'], items=entries))
        return shard(body)
    monkeypatch.setattr(runner, 'invoke', invoke)
    args = SimpleNamespace(repo=repo, output_dir=output, source='feature/x', head='HEAD', policy_ref='develop', backend='codex')
    original = local_context.write
    def fail_last(file, body):
        if file.name.startswith('index-') and body['items'][-1]['item'] == 819:
            raise OSError('注入最后一页写入失败')
        original(file, body)
    with monkeypatch.context() as patch:
        patch.setattr(local_context, 'write', fail_last)
        with pytest.raises(OSError, match='最后一页'):
            runner.run(args)
    assert not calls and not (output / 'indexes').exists()
    assert runner.run(args) == 0
    files = {p: p.stat().st_mtime_ns for p in (output / 'indexes').iterdir()}
    assert len(files) > 1
    assert runner.run(args) == 0
    assert {p: p.stat().st_mtime_ns for p in files} == files
    calls.clear()
    damaged = next(iter(files))
    damaged.write_text('{}')
    with pytest.raises(MDFError):
        runner.run(args)
    assert not calls and damaged.read_text() == '{}'


@pytest.mark.parametrize("delta", [-1, 0, 1])
def test_indexed_shard_excludes_codex_argv(tmp_path, delta):
    from mdf_core.reviewing import dispatch
    from mdf_core.reviewing.capacity import MAX_PACKET_BYTES, serialized
    from mdf_core.reviewing.local_context import shard_packet
    data = ctx(paths=[str(i) + 'x' * 110 for i in range(820)])
    slot = data['review_plan']['slots'][1]
    slot['measurement'] = dict(files=[], packages=[])
    directory = tmp_path / ('索引"路径' * 15) / 'indexes'
    original = shard_packet(None, data, slot)
    assert original['item_pages']
    prompt = dispatch.reviewer(slot['slot_id'], 1, index_dir=directory)
    assert str(directory) in prompt
    size = serialized(original)
    data['rules']['mdf'] += 'x' * (MAX_PACKET_BYTES - size + delta)
    if delta > 0:
        with pytest.raises(MDFError) as err:
            shard_packet(None, data, slot)
        assert err.value.details['excess'] == 1
    else:
        packet = shard_packet(None, data, slot)
        assert serialized(packet) == MAX_PACKET_BYTES + delta


@pytest.mark.parametrize('damaged', ['duplicate', 'symlink'])
def test_publish_rejects_untrusted_json(tmp_path, damaged):
    path = tmp_path / 'ctx.json'
    path.write_text('{"a": 1, "a": 2}' if damaged == 'duplicate' else '{}')
    link = tmp_path / 'link.json'
    link.symlink_to(path)
    args = SimpleNamespace(repo=tmp_path, context_file=link if damaged == 'symlink' else path, report_file=tmp_path / 'missing.json')
    with pytest.raises(MDFError) as err:
        load('publish').publish(args)
    assert path.name in str(err.value) or link.name in str(err.value)


@pytest.mark.parametrize('source', ['codex/workflow-switch', 'codex/contract-switch', 'pm/entry-mdf',
                                    'pm/patch-record-1.0.0', 'feature/x', 'fast/code', 'ordinary'])
@pytest.mark.parametrize('backend', ['cursor', 'unknown-untrusted', 'CODEX', ''])
def test_backend_rejected_before_routing(tmp_path, monkeypatch, capsys, source, backend):
    runner = load('review')
    repo = tmp_path / 'repo'
    repo.mkdir()
    output = tmp_path / 'output'
    args = ['review.py', '--repo', str(repo), '--source', source, '--target', 'master', '--head', 'HEAD',
            '--policy-ref', 'master', '--backend', backend, '--output-dir', str(output), '--previous-report', 'missing']
    monkeypatch.setattr(runner.sys, 'argv', args)
    monkeypatch.setattr(runner.subprocess, 'run', lambda *a, **kw: pytest.fail('不得调用 Git 或 reviewer'))
    assert runner.main() == 1 and not list(repo.iterdir())
    error, = output.iterdir()
    assert error.name == 'error.json'
    body = json.loads(error.read_text())
    assert body['decision'] == 'error' and body['code'] == 'unsupported_reviewer_backend'
    assert body['reason'] == capsys.readouterr().err.strip() and 'unknown-untrusted' not in body['reason']
    if backend == 'cursor':
        assert body['reason'] == '直接 reviewer 不支持 cursor，仅支持 codex。请检查 workflow 的 MDF_BACKEND、runner 和 --backend 参数。'


@pytest.mark.parametrize('args', [[], ['--backend'], ['--backend', 'cursor', '--backend=codex'], ['--backend=codex', '--backend=cursor']])
def test_backend_syntax_errors(tmp_path, monkeypatch, args):
    runner = load('review')
    monkeypatch.setattr(runner.sys, 'argv', ['review.py', '--repo', str(tmp_path), '--output-dir', str(tmp_path / 'out'), *args])
    monkeypatch.setattr(runner.subprocess, 'run', lambda *a, **kw: pytest.fail('不应启动'))
    with pytest.raises(SystemExit) as error:
        runner.main()
    assert error.value.code == 2 and not list(tmp_path.iterdir())


def test_unsafe_error_destination(tmp_path, monkeypatch, capsys):
    runner = load('review')
    repo, output = tmp_path / 'repo', tmp_path / 'out'
    repo.mkdir()
    output.mkdir()
    (output / 'error.json').symlink_to(repo / 'error.json')
    for destination in (repo, repo / 'dir', output, output / 'error.json' / 'dir'):
        monkeypatch.setattr(runner.sys, 'argv', ['review.py', '--repo', str(repo), '--output-dir', str(destination), '--backend', 'cursor'])
        assert runner.main() == 1 and capsys.readouterr().err and not list(repo.iterdir())


@pytest.mark.parametrize('delta', [-1, 0, 1])
def test_owner_real_limit(tmp_path, monkeypatch, delta):
    runner = load('review')
    data = ctx()
    monkeypatch.setattr(runner, 'context', lambda *_: data)
    monkeypatch.setattr(runner, 'sha', lambda *_: data['review_head'])
    monkeypatch.setattr(runner, 'snapshot', lambda *_: ['same', '', ''])
    calls = []
    original = runner.owner_input

    def owner(*args):
        body = original(*args)
        body['context']['long'] = '中文'
        body['context']['long'] += 'x' * (runner.MAX_OWNER_BYTES + delta - runner.serialized(body))
        return body

    def invoke(repo, backend, prompt, body, schema, prefix):
        calls.append(prefix.name)
        if 'slot' in body:
            return shard(body)
        assert runner.serialized(body) == runner.MAX_OWNER_BYTES + delta
        return dict(decision='pass', incomplete=[], adjudications=[])

    monkeypatch.setattr(runner, 'owner_input', owner)
    monkeypatch.setattr(runner, 'invoke', invoke)
    args = SimpleNamespace(repo=tmp_path / 'repo', output_dir=tmp_path / 'out', source='feature/x', head='HEAD', policy_ref='develop', backend='codex')
    assert runner.run(args) == int(delta > 0)
    assert calls == ['reviewer-1', 'reviewer-2'] + (['owner'] if delta <= 0 else [])
    assert json.loads((args.output_dir / 'checked.json').read_text())['decision'] == ('pass' if delta <= 0 else 'needs-review')
