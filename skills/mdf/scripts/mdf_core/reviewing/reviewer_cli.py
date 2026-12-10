"""运行独立 reviewer CLI 并保留原始输出。"""
import json
import subprocess

from mdf_core.foundation.errors import MDFError


def invoke(repo, backend, prompt, body, schema, prefix):
    output = prefix.with_suffix('.json')
    if backend == 'codex':
        command = ['codex', '--ask-for-approval', 'never', 'exec', '--sandbox', 'read-only', '--json',
                   '--output-schema', str(schema), '-o', str(output), prompt]
    else:
        command = ['agent', '-p', '--mode=ask', '--output-format', 'json', prompt]
    proc = subprocess.run(command, cwd=repo, input=json.dumps(body, ensure_ascii=False),
                          text=True, capture_output=True, check=False)
    prefix.with_suffix('.stdout.log').write_text(proc.stdout)
    prefix.with_suffix('.stderr.log').write_text(proc.stderr)
    if proc.returncode:
        raise MDFError(f'{backend} reviewer 执行失败；读取 {prefix}.stderr.log', code='reviewer_failed')
    try:
        if backend == 'codex':
            result = json.loads(output.read_text())
        else:
            envelope = json.loads(proc.stdout)
            if envelope.get('subtype') != 'success' or envelope.get('is_error'):
                raise ValueError('CLI 返回失败')
            result = json.loads(envelope['result'])
            output.write_text(json.dumps(result, ensure_ascii=False, indent=2) + '\n')
        if not isinstance(result, dict):
            raise ValueError('回复不是 JSON object')
        return result
    except (OSError, ValueError, KeyError, TypeError) as exc:
        raise MDFError('reviewer 未返回完整 JSON；保留原始日志', code='invalid_review_report') from exc
