"""普通 feature consolidate 成功后写入不可变 PRP 证明。"""
from mdf_core.foundation.yamlutil import frontmatter_span, parse_yaml
from mdf_core.lifecycle.delivery_state import digest, locate, read_json, write_json
from mdf_core.reviewing.attempt import identity
from mdf_core.reviewing.materials import blob_bytes, proof_path, prove_prp_bytes, tree_entry
from mdf_core.workspace.merge_policy import git


def receipt_identity(repo, data):
    return identity(repo, data)


def inherited_proofs(repo, source, ident):
    from mdf_core.lifecycle.consolidation import record_path
    path = record_path(repo, source)
    state = read_json(path) if path.is_file() else {}
    if state.get('identity') and state['identity'] != ident:
        return []
    return list(state.get('proofs') or [])


def feature_prp_change(repo, data, start_head, head):
    if not data.get('proposal'):
        return None
    root, _ = locate(repo)
    folder = root.relative_to(repo).as_posix()
    change = git(repo, 'show', f'{head}:{folder}/CHANGE.md', check=False)
    if change.returncode:
        return None
    start, end, _ = frontmatter_span(change.stdout)
    meta = parse_yaml(change.stdout[start:end])
    proposal = data['proposal']
    if meta.get('proposals') != [proposal] or meta.get('source_branch') != data['branch']:
        return None
    listing = git(repo, 'ls-tree', '-r', '--name-only', head, '--', 'docs/proposals').stdout.splitlines()
    found = []
    for path in listing:
        if not path.startswith('docs/proposals/') or not path.endswith('.md'):
            continue
        raw = git(repo, 'show', f'{head}:{path}', check=False)
        if raw.returncode:
            continue
        try:
            begin, stop, _ = frontmatter_span(raw.stdout)
            item = parse_yaml(raw.stdout[begin:stop])
        except Exception:
            continue
        if item.get('id') == proposal and item.get('type') == 'proposal':
            found.append(path)
    if len(found) != 1:
        return None
    path = found[0]
    before, after = tree_entry(repo, start_head, path), tree_entry(repo, head, path)
    if not before or not after or before['oid'] == after['oid']:
        return None
    if before['mode'] != '100644' or after['mode'] != '100644':
        return None
    try:
        prove_prp_bytes(blob_bytes(repo, before['oid']), blob_bytes(repo, after['oid']), start_head, head, head, path)
    except Exception:
        return None
    return dict(proposal=proposal, prp_path=path, before_oid=before['oid'], after_oid=after['oid'])


def write_proof(repo, data, *, start_head, head, expected_tree, incremental, reviewed):
    ident = receipt_identity(repo, data)
    changed = feature_prp_change(repo, data, start_head, head)
    proofs = inherited_proofs(repo, data['branch'], ident)
    if not changed or not reviewed:
        return proofs, ident
    body = dict(identity=ident, source_branch=data['branch'], start_head=start_head, head=head,
                expected_tree=expected_tree, incremental=bool(incremental), strict_ok=True,
                strict=reviewed, **changed)
    path = proof_path(repo, data, head)
    path.parent.mkdir(parents=True, exist_ok=True)
    if path.is_file():
        current = read_json(path)
        if current != body:
            from mdf_core.foundation.errors import MDFError
            raise MDFError('consolidate 证明与已有原件不符', code='invalid_review_report')
    else:
        write_json(path, body)
        if read_json(path) != body:
            from mdf_core.foundation.errors import MDFError
            raise MDFError('consolidate 证明落盘不完整', code='invalid_review_report')
    item = dict(head=head, sha256=digest(body))
    if item not in proofs:
        proofs.append(item)
    return proofs, ident


def attach_receipt(receipt, proofs, ident):
    receipt['identity'] = ident
    receipt['proofs'] = proofs
    return receipt
