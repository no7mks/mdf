"""运行独立 reviewer CLI 并保留原始输出。"""
import json
import subprocess

from mdf_core.foundation.errors import MDFError


BACKENDS = ('codex',)


def require_backend(backend):
    if backend not in BACKENDS:
        raise MDFError(f'不支持的 reviewer backend {backend!r}，仅支持 codex', code='invalid_arguments')


def invoke(repo, backend, prompt, body, schema, prefix):
    require_backend(backend)
    output = prefix.with_suffix('.json')
    command = ['codex', '--ask-for-approval', 'never', 'exec', '--sandbox', 'read-only', '--json',
               '--output-schema', str(schema), '-o', str(output), prompt]
    proc = subprocess.run(command, cwd=repo, input=json.dumps(body, ensure_ascii=False),
                          text=True, capture_output=True, check=False)
    prefix.with_suffix('.stdout.log').write_text(proc.stdout)
    prefix.with_suffix('.stderr.log').write_text(proc.stderr)
    if proc.returncode:
        raise MDFError(f'{backend} reviewer 执行失败；读取 {prefix}.stderr.log', code='reviewer_failed')
    try:
        result = json.loads(output.read_text())
        if not isinstance(result, dict):
            raise ValueError('回复不是 JSON object')
        return result
    except (OSError, ValueError) as exc:
        raise MDFError('reviewer 未返回完整 JSON；保留原始日志', code='invalid_review_report') from exc
