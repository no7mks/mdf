import json
from subprocess import CompletedProcess
from unittest.mock import patch

import pytest

from mdf_core.foundation.errors import MDFError
from mdf_core.reviewing.reviewer_cli import invoke


def test_cursor_reads_prompt_and_material_from_stdin(tmp_path):
    prompt = '只读审查。\nid 与 slot_id 均为 r1。'
    body = {'diff': '+中文 "材料"\n' * 15000, 'slot': {'paths': ['src/a.py']}}
    report = {'id': 'r1', 'slot_id': 'r1'}
    stdout = json.dumps({'subtype': 'success', 'result': json.dumps(report)})
    with patch('subprocess.run', return_value=CompletedProcess([], 0, stdout, '')) as run:
        result = invoke(tmp_path, 'cursor', prompt, body, tmp_path / 'schema.json', tmp_path / 'review')

    assert run.call_args.args[0] == ['agent', '-p', '--mode=ask', '--output-format', 'json']
    assert run.call_args.kwargs['input'] == prompt + '\n\n' + json.dumps(body, ensure_ascii=False)
    assert result == report == json.loads((tmp_path / 'review.json').read_text())
    assert (tmp_path / 'review.stdout.log').read_text() == stdout


@pytest.mark.parametrize('status, stdout, code', [
    (1, '', 'reviewer_failed'),
    (0, '{"subtype":"success","is_error":true,"result":"{}"}', 'invalid_review_report'),
    (0, '{"subtype":"success","result":"invalid"}', 'invalid_review_report'),
])
def test_cursor_failure_preserves_logs(tmp_path, status, stdout, code):
    with patch('subprocess.run', return_value=CompletedProcess([], status, stdout, 'details')):
        with pytest.raises(MDFError) as error:
            invoke(tmp_path, 'cursor', '只读审查', {}, tmp_path / 'schema.json', tmp_path / 'review')
    assert error.value.code == code
    assert (tmp_path / 'review.stdout.log').read_text() == stdout
    assert (tmp_path / 'review.stderr.log').read_text() == 'details'


def test_codex_keeps_prompt_argument_and_json_stdin(tmp_path):
    schema = tmp_path / 'schema.json'
    output = tmp_path / 'review.json'
    output.write_text('{"id":"r1"}')
    with patch('subprocess.run', return_value=CompletedProcess([], 0, 'events', '')) as run:
        result = invoke(tmp_path, 'codex', '只读审查', {'diff': '材料'}, schema, tmp_path / 'review')
    assert run.call_args.args[0] == ['codex', '--ask-for-approval', 'never', 'exec', '--sandbox', 'read-only', '--json',
                                     '--output-schema', str(schema), '-o', str(output), '只读审查']
    assert run.call_args.kwargs['input'] == '{"diff": "材料"}'
    assert result == {'id': 'r1'}


@pytest.mark.parametrize('backend', ['cursor', 'codex'])
@pytest.mark.parametrize('kind,limit', [('slot', 393216), ('boundaries', 131072), ('owner', 131072)])
@pytest.mark.parametrize('offset', [-1, 0, 1])
def test_actual_stdin_limit(tmp_path, backend, kind, limit, offset):
    from mdf_core.reviewing.dispatch import boundary, reviewer, OWNER
    prompt = {'slot': reviewer('r135', 20), 'boundaries': boundary(dict(page_index=23, total_pages=50, round_number=20), 101),
              'owner': OWNER}[kind]
    body = {kind: {}, 'text': '中文"\\'}
    overhead = len(prompt.encode()) + 2 if backend == 'cursor' else 0
    body['text'] += 'x' * (limit + offset - overhead - len(json.dumps(body, ensure_ascii=False).encode()))
    stdout = json.dumps(dict(subtype='success', result='{}'))
    (tmp_path / 'reply.json').write_text('{}')
    with patch('subprocess.run', return_value=CompletedProcess([], 0, stdout, '')) as run:
        if offset > 0:
            with pytest.raises(MDFError, match='超限'):
                invoke(tmp_path, backend, prompt, body, tmp_path / 'schema.json', tmp_path / 'reply')
            assert not run.called
        else:
            assert invoke(tmp_path, backend, prompt, body, tmp_path / 'schema.json', tmp_path / 'reply') == {}
            assert len(run.call_args.kwargs['input'].encode()) == limit + offset
