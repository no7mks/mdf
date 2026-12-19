import json
from subprocess import CompletedProcess, TimeoutExpired
from unittest.mock import patch

import pytest

from mdf_core.foundation.errors import MDFError
from mdf_core.reviewing.reviewer_cli import invoke


@pytest.mark.parametrize('backend', ['cursor', 'Codex', 'codex ', '', None, 'untrusted-value'])
def test_unsupported_backend_never_starts_process(tmp_path, backend):
    with patch('subprocess.run') as run, pytest.raises(MDFError) as error:
        invoke(tmp_path, backend, 'review', {}, tmp_path / 'schema.json', tmp_path / 'review')
    run.assert_not_called()
    assert error.value.code == 'unsupported_reviewer_backend'
    assert 'untrusted-value' not in str(error.value)
    assert not list(tmp_path.iterdir())


@pytest.mark.parametrize('status, raw, code', [
    (1, '', 'reviewer_failed'),
    (0, '{"id":1,"id":2}', 'invalid_review_report'),
    (0, '[]', 'invalid_review_report'),
    (0, 'text {}', 'invalid_review_report'),
    (0, '{"id":', 'invalid_review_report'),
])
def test_codex_failure_preserves_logs(tmp_path, status, raw, code):
    output = tmp_path / 'review.json'
    output.write_text(raw)
    with patch('subprocess.run', return_value=CompletedProcess([], status, 'events', 'details')):
        with pytest.raises(MDFError) as error:
            invoke(tmp_path, 'codex', '只读审查', {}, tmp_path / 'schema.json', tmp_path / 'review')
    assert error.value.code == code and output.read_text() == raw
    assert (tmp_path / 'review.stdout.log').read_text() == 'events'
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


@pytest.mark.parametrize('kind,limit', [('slot', 393216), ('boundaries', 131072), ('owner', 131072)])
@pytest.mark.parametrize('offset', [-1, 0, 1])
def test_actual_stdin_limit(tmp_path, kind, limit, offset):
    from mdf_core.reviewing.dispatch import boundary, reviewer, OWNER
    prompt = {'slot': reviewer('r135', 20), 'boundaries': boundary(dict(page_index=23, total_pages=50, round_number=20), 101),
              'owner': OWNER}[kind]
    body = {kind: {}, 'text': '中文"\\'}
    body['text'] += 'x' * (limit + offset - len(json.dumps(body, ensure_ascii=False).encode()))
    stdout = json.dumps(dict(subtype='success', result='{}'))
    (tmp_path / 'reply.json').write_text('{}')
    with patch('subprocess.run', return_value=CompletedProcess([], 0, stdout, '')) as run:
        if offset > 0:
            with pytest.raises(MDFError, match='超限'):
                invoke(tmp_path, 'codex', prompt, body, tmp_path / 'schema.json', tmp_path / 'reply')
            assert not run.called
        else:
            assert invoke(tmp_path, 'codex', prompt, body, tmp_path / 'schema.json', tmp_path / 'reply') == {}
            assert len(run.call_args.kwargs['input'].encode()) == limit + offset


@pytest.mark.parametrize('failure', [FileNotFoundError('codex'), TimeoutExpired(['codex'], 330, output=b'partial', stderr=b'timeout')])
def test_no_fallback_on_unavailable_codex(tmp_path, failure):
    with patch('subprocess.run', side_effect=failure) as run, pytest.raises(MDFError) as error:
        invoke(tmp_path, 'codex', 'review', {}, tmp_path / 'schema.json', tmp_path / 'review')
    assert run.call_count == 1 and error.value.code == 'reviewer_failed'
    assert (tmp_path / 'review.stderr.log').read_bytes()
    assert not (tmp_path / 'review.json').exists()
