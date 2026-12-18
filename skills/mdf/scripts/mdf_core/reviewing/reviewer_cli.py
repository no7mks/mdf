"""运行独立 reviewer CLI 并保留原始输出。"""
import json
import subprocess

from mdf_core.foundation.errors import MDFError


def unique(items):
    value = dict(items)
    if len(items) != len(value):
        raise ValueError('JSON 键重复')
    return value


def read_json(path):
    try:
        if path.is_symlink():
            raise ValueError('审查材料为 symlink')
        item = json.loads(path.read_text(encoding='utf-8'), object_pairs_hook=unique)
        if not isinstance(item, dict):
            raise ValueError('不是 JSON object')
        return item
    except (ValueError, OSError) as exc:
        raise MDFError(f'无法核实审查记录 {path.name}', code='invalid_review_report') from exc


def invoke(repo, backend, prompt, body, schema, prefix):
    output = prefix.with_suffix('.json')
    stdin = json.dumps(body, ensure_ascii=False)
    if backend == 'codex':
        command = ['codex', '--ask-for-approval', 'never', 'exec', '--sandbox', 'read-only', '--json',
                   '--output-schema', str(schema), '-o', str(output), prompt]
    else:
        # Cursor 有位置参数时会忽略 stdin，指令和材料必须一起传入。
        command = ['agent', '-p', '--mode=ask', '--output-format', 'json']
        stdin = f'{prompt}\n\n{stdin}'
    from .capacity import MAX_BOUNDARY_BYTES, MAX_OWNER_BYTES, MAX_PACKET_BYTES
    limit = MAX_PACKET_BYTES if 'slot' in body else MAX_BOUNDARY_BYTES if 'boundaries' in body else MAX_OWNER_BYTES
    if 'fast_scope_digest' not in body and len(stdin.encode()) > limit:
        raise MDFError('实际输入超限', code='review_capacity', details=dict(actual=len(stdin.encode()), limit=limit))
    proc = subprocess.run(command, cwd=repo, input=stdin,
                          text=True, capture_output=True, check=False)
    prefix.with_suffix('.stdout.log').write_text(proc.stdout)
    prefix.with_suffix('.stderr.log').write_text(proc.stderr)
    if proc.returncode:
        raise MDFError(f'{backend} reviewer 执行失败；读取 {prefix}.stderr.log', code='reviewer_failed')
    try:
        if backend == 'codex':
            result = json.loads(output.read_text(), object_pairs_hook=unique)
        else:
            envelope = json.loads(proc.stdout, object_pairs_hook=unique)
            if envelope.get('subtype') != 'success' or envelope.get('is_error'):
                raise ValueError('CLI 返回失败')
            result = json.loads(envelope['result'], object_pairs_hook=unique)
            output.write_text(json.dumps(result, ensure_ascii=False, indent=2) + '\n')
        if not isinstance(result, dict):
            raise ValueError('回复不是 JSON object')
        return result
    except (OSError, ValueError, KeyError, TypeError) as exc:
        raise MDFError('reviewer 未返回完整 JSON；保留原始日志', code='invalid_review_report') from exc
