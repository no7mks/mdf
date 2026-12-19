"""运行独立 reviewer CLI 并保留原始输出。"""
import argparse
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


class Backend(argparse.Action):
    def __call__(self, parser, namespace, values, option_string=None):
        if getattr(namespace, self.dest, None) is not None:
            parser.error('--backend 只能指定一次')
        setattr(namespace, self.dest, values)


def require_codex(backend):
    if backend != 'codex':
        name = 'cursor' if backend == 'cursor' else '该 backend'
        raise MDFError(f'直接 reviewer 不支持 {name}，仅支持 codex。请检查 workflow 的 MDF_BACKEND、runner 和 --backend 参数。',
                       code='unsupported_reviewer_backend')


def invoke(repo, backend, prompt, body, schema, prefix):
    require_codex(backend)
    from .capacity import MAX_BOUNDARY_BYTES, MAX_OWNER_BYTES, MAX_PACKET_BYTES
    from .dispatch import budget
    limit = MAX_PACKET_BYTES if 'slot' in body else MAX_BOUNDARY_BYTES if 'boundaries' in body else MAX_OWNER_BYTES
    if 'fast_scope_digest' not in body:
        budget(body, limit, 0)
    output = prefix.with_suffix('.json')
    command = ['codex', '--ask-for-approval', 'never', 'exec', '--sandbox', 'read-only', '--json',
               '--output-schema', str(schema), '-o', str(output), prompt]
    try:
        proc = subprocess.run(command, cwd=repo, input=json.dumps(body, ensure_ascii=False),
                              text=True, capture_output=True, check=False, timeout=330)
    except (OSError, subprocess.TimeoutExpired) as exc:
        prefix.with_suffix('.stdout.log').write_bytes(getattr(exc, 'stdout', None) or b'')
        prefix.with_suffix('.stderr.log').write_bytes(getattr(exc, 'stderr', None) or str(exc).encode())
        raise MDFError(f'codex reviewer 未能完成；读取 {prefix}.stderr.log', code='reviewer_failed') from exc
    prefix.with_suffix('.stdout.log').write_text(proc.stdout)
    prefix.with_suffix('.stderr.log').write_text(proc.stderr)
    if proc.returncode:
        raise MDFError(f'codex reviewer 执行失败；读取 {prefix}.stderr.log', code='reviewer_failed')
    return read_json(output)
