"""交付材料的不可变原件、逐提交记录和同实例索引。调用方持有 finish_lock。"""
from contextlib import contextmanager
from contextvars import ContextVar
from hashlib import sha256
from pathlib import Path
import json
import re

from mdf_core.lifecycle.delivery_state import digest, read_json, write_json
from mdf_core.workspace.gitutil import git_common_dir
from .attempt import identity
from .git_evidence import changes
from .report import require
from .scope import collect
from .worktree import git


def directory(repo, data):
    path = git_common_dir(repo) / 'mdf/review-materials' / digest(identity(repo, data))
    require(path.resolve() == path, f'材料目录存在 symlink {path}')
    return path


def safe(path):
    require(path.resolve() == path, f'材料路径不能经过 symlink {path}')
    return path


def immutable(path, body):
    safe(path)
    if not path.exists():
        safe(path.with_suffix('.tmp'))
        write_json(path, body)
    require(read_json(path) == body, f'恢复原始材料 {path}')
    return digest(body)


def store(root, kind, value):
    raw = value if isinstance(value, bytes) else json.dumps(value, ensure_ascii=False, sort_keys=True).encode()
    key = sha256(raw).hexdigest()
    path = safe(root / 'originals' / key)
    path.parent.mkdir(parents=True, exist_ok=True)
    if not path.exists():
        import os
        from tempfile import NamedTemporaryFile
        with NamedTemporaryFile(dir=path.parent) as stream:
            stream.write(raw)
            stream.flush()
            os.fsync(stream.fileno())
            require(sha256(Path(stream.name).read_bytes()).hexdigest() == key, '原件写入不完整')
            try:
                os.link(stream.name, path)
            except FileExistsError:
                pass
    require(path.read_bytes() == raw, f'原件漂移 {path}')
    return dict(kind=kind, sha256=key)


def checked_file(path, *, commit=None, business=None):
    from .materials import fail
    if not path.is_file() or path.resolve() != path:
        fail('已绑定材料原件缺失或路径漂移', left=None, head=commit, commit=commit, path=business,
             missing_receipt=str(path), reason='missing_material' if not path.exists() else 'material_drift',
             next_action=f'恢复原件 {path} 后重验原请求，禁止补签')
    return path


def original(root, ref, *, commit=None, business=None):
    key = ref['sha256']
    require(re.fullmatch('[0-9a-f]{64}', key), '原件摘要非法')
    path = checked_file(root / 'originals' / key, commit=commit, business=business)
    raw = path.read_bytes()
    if sha256(raw).hexdigest() != key:
        from .materials import fail
        fail('原件摘要漂移', left=None, head=commit, commit=commit, path=business, missing_receipt=str(path),
             reason='material_drift', next_action=f'恢复 {path} 原始字节，核对 SHA256 {key} 后重验原请求')
    return raw


def tree(repo, ref):
    return git(repo, 'rev-parse', ref + '^{tree}').stdout.strip()


def step(repo, base, tip, covered):
    require(git(repo, 'show', '-s', '--format=%P', tip).stdout.split() == [base], f'{tip} 须为 {base} 的单亲提交')
    items = changes(repo, {tip})[tip]
    require(set(covered) <= items.keys(), f'{tip} 缺少实际变化')
    patches = collect(repo, base, tip, set(items))[1]
    rows = []
    for path, row in sorted(items.items()):
        if path in covered:
            require(not row['binary'] and {row['old'], row['new']} <= {'100644', '000000'}, f'{tip} {path} 材料必须是普通文本')
        rows.append(dict(parent=base, commit=tip, path=path, old_mode=row['old'], new_mode=row['new'],
                         before_oid=row['before'], after_oid=row['after'], diff_sha256=sha256(patches[path].encode()).hexdigest(),
                         purpose=covered.get(path)))
    return dict(parent=base, head=tip, parent_tree=tree(repo, base), tree=tree(repo, tip), rows=rows)


def coverage(item):
    return {r['path']: r['purpose'] for r in item['rows'] if r['purpose']}


def index(root, ident):
    path = safe(root / 'index.json')
    if not path.is_file():
        return []
    body = read_json(path)
    require(body['identity'] == ident and body['entries_sha256'] == digest(body['entries']), f'材料索引漂移 {path}')
    return body['entries']


def record(repo, data, kind, steps, originals, payload):
    return dict(kind=kind, identity=identity(repo, data), source_branch=data['branch'], left=steps[0]['parent'],
                head=steps[-1]['head'], steps=steps, originals=originals, payload=payload)


def load(root, ident, ref):
    key = ref['sha256']
    require(re.fullmatch('[a-f0-9]{64}', key), '材料摘要非法')
    path = checked_file(root / 'records' / (key + '.json'), commit=ref['head'])
    body = read_json(path)
    require(digest(body) == key and body['kind'] == ref['kind'] and body['identity'] == ident
            and body['source_branch'] == ident['branch'], f'材料身份或内容漂移 {path}')
    names = sorted(p for item in body['steps'] if item['head'] == ref['head'] for p in coverage(item))
    require(names, '记录未覆盖索引提交')
    for source in body['originals']:
        original(root, source, commit=ref['head'], business=names[0])
    return body


def publish(repo, data, records):
    if not records:
        return []
    ident = identity(repo, data)
    root = directory(repo, data)
    before = index(root, ident)
    entries = list(before)
    refs = []
    for body in records:
        key = immutable(root / 'records' / (digest(body) + '.json'), body)
        for item in body['steps']:
            if not coverage(item):
                continue
            ref = dict(head=item['head'], kind=body['kind'], sha256=key)
            load(root, ident, ref)
            refs.append(ref)
            if ref in entries:
                continue
            for old in entries:
                if old['head'] == item['head']:
                    other = load(root, ident, old)
                    require(not any(s['head'] == item['head'] and coverage(s).keys() & coverage(item).keys()
                                    for s in other['steps']), f"{item['head']} 材料重复归属")
            entries.append(ref)
    if before != entries:
        from mdf_core.lifecycle.delivery_state import locate
        require(identity(repo, locate(repo)[1]) == ident, '材料发布期间交付身份漂移')
        require(index(root, ident) == before, '材料索引并发变化')
        safe(root / 'index.tmp')
        write_json(root / 'index.json', dict(identity=ident, entries=entries, entries_sha256=digest(entries)))
    return refs


_selection = ContextVar('material_selection', default=None)


@contextmanager
def selected(repo, data, saved):
    frozen = None
    if saved is not None and 'material_refs' in saved:
        verify_refs(repo, data, saved)
        frozen = saved['material_refs']
    used = []
    token = _selection.set((frozen, used))
    try:
        yield used
    finally:
        _selection.reset(token)


def retain_receipt(repo, data, receipt):
    root = directory(repo, data)
    for ref in receipt.get('input_proofs', []):
        body = load(root, receipt['identity'], ref)
        if body['payload']['consumer_head'] == receipt['head']:
            path = safe(root / 'receipts' / (ref['sha256'] + '.json'))
            if path.exists():
                prior = read_json(path)
                require(prior['identity'] == receipt['identity'] and prior['head'] == receipt['head']
                        and ref in prior['input_proofs'], '原消费回执不符')
            else:
                immutable(path, receipt)


def refs_for(repo, data, commits):
    root = directory(repo, data)
    selection = _selection.get()
    entries = selection[0] if selection and selection[0] is not None else index(root, identity(repo, data))
    return [ref for tip in commits for ref in entries if ref['head'] == tip]


def certified(repo, data, base, tip, path):
    ident = identity(repo, data)
    root = directory(repo, data)
    for ref in refs_for(repo, data, [tip]):
        body = load(root, ident, ref)
        item, = [s for s in body['steps'] if s['head'] == tip]
        paths = coverage(item)
        if path not in paths:
            continue
        require(step(repo, base, tip, paths) == item, f'{tip} {path} 提交内容漂移')
        if ref['kind'] == 'fact':
            from .fact_materials import replay
            replay(repo, root, body)
        if ref['kind'] == 'release_input':
            from mdf_core.lifecycle.consolidation import record_path
            receipt = read_json(safe(root / 'receipts' / (ref['sha256'] + '.json')))
            require(receipt['head'] == body['payload']['consumer_head'], '材料未由该消费轮发布')
            live_path = record_path(repo, data['branch'])
            selected_refs = _selection.get()
            if not selected_refs or selected_refs[0] is None:
                live = read_json(live_path)
                if live.get('identity') == ident:
                    require(ref in live.get('input_proofs', []), '当前实例未发布此准备材料')
            require(receipt.get('identity') == ident and ref in receipt.get('input_proofs', []), '须恢复实际收敛回执')
            validation = json.loads(original(root, body['payload']['validation_ref']))
            require(validation['head'] == body['payload']['consumer_head'] and not any(f.get('severity') == 'error' for f in validation['findings']),
                    '版本输入缺少对应 strict')
        selection = _selection.get()
        if selection and ref not in selection[1]:
            selection[1].append(ref)
        return True
    return False


def binding(refs):
    return dict(material_refs=refs, material_refs_sha256=digest(refs))


def verify_refs(repo, data, saved):
    refs = saved.get('material_refs', [])
    require(saved.get('material_refs_sha256') == digest(refs), '冻结材料引用漂移')
    root = directory(repo, data)
    ident = identity(repo, data)
    entries = index(root, ident)
    for ref in refs:
        if ref not in entries:
            from .materials import fail
            fail('冻结材料索引缺项', left=None, head=ref['head'], commit=ref['head'], missing_receipt=str(root / 'index.json'),
                 reason='missing_material', next_action=f"恢复 {root / 'index.json'} 的原引用 {ref['sha256']} 后重验")
        load(root, ident, ref)
