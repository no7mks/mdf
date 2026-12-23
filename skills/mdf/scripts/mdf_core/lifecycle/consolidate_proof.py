"""本次 strict 成功后发布唯一的逐提交收敛证明。"""
from mdf_core.foundation.errors import MDFError
from mdf_core.lifecycle.delivery_state import digest, read_json, write_json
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
    from mdf_core.reviewing.materials import delivery_folder, fail, proposal_path
    delta = git(repo, 'diff', '--no-renames', '--name-only', '-z', start_head, head, '--', 'docs/proposals').stdout
    if not delta:
        return None
    folder, _ = delivery_folder(repo, head, data, start_head, head, head)
    proposal, path = proposal_path(repo, head, data, folder, start_head, head, head)
    before, after = tree_entry(repo, start_head, path), tree_entry(repo, head, path)
    if (proposal != data['proposal'] or not before or not after or before['mode'] != '100644'
            or after['mode'] != '100644' or path not in delta.split('\0') or before['oid'] == after['oid']):
        fail('PRP 转换无法证明', left=start_head, head=head, commit=head, path=path, reason='prp_oid',
             next_action='保留现场，核对原 PRP 两端路径、mode 和 OID 后重验')
    prove_prp_bytes(blob_bytes(repo, before['oid']), blob_bytes(repo, after['oid']), start_head, head, head, path)
    return dict(proposal=proposal, prp_path=path, before_oid=before['oid'], after_oid=after['oid'])


def write_proof(repo, data, *, start_head, head, expected_tree, incremental, reviewed, release, page, kind, version, args):
    from mdf_core.reviewing.git_evidence import changes
    from mdf_core.reviewing.material_records import step
    from .archive_proof import fixed_bugs, release_fields, verify_output
    ident = receipt_identity(repo, data)
    paths = changes(repo, {head})[head]
    changed = feature_prp_change(repo, data, start_head, head) if kind == 'feature' else None
    from mdf_core.execution.verify_history import verify_sources
    with verify_sources(repo, ident) as sources:
        bugs = fixed_bugs(repo, data, start_head, head, paths) if kind in ('feature', 'bugfix') else []
    versioned = release is not None or page and page[0] in paths
    proofs = inherited_proofs(repo, data['branch'], ident)
    if not (changed or bugs or versioned):
        return proofs, ident
    if (not reviewed or reviewed.get('head') != head or any(f.get('severity') == 'error' for f in reviewed['findings'])
            or git(repo, 'show', '-s', '--format=%P', head).stdout.split() != [start_head]
            or git(repo, 'rev-parse', f'{head}^{{tree}}').stdout.strip() != expected_tree):
        raise MDFError('PRP 证明需要本次 strict 与唯一父提交、预期 tree', code='invalid_review_report')
    fields, refs = (release_fields(repo, data, start_head, head, version, release, page, args, paths)
                    if versioned else (None, []))
    body = dict(identity=ident, source_branch=data['branch'], start_head=start_head, head=head,
                kind=kind, steps=[step(repo, start_head, head, dict.fromkeys(paths, kind))], originals=refs, bugs=bugs, release=fields,
                expected_tree=expected_tree, incremental=bool(incremental), strict_ok=True,
                strict=reviewed, verify_sources=sources, **(changed or {}))
    verify_output(repo, data, start_head, head, body)
    path = proof_path(repo, data, head)
    if path.resolve() != path:
        raise MDFError('收敛证明目录不可经过 symlink', code='invalid_review_report')
    path.parent.mkdir(parents=True, exist_ok=True)
    if path.is_file():
        current = read_json(path)
        if current != body:
            raise MDFError('consolidate 证明与已有原件不符', code='invalid_review_report')
    else:
        write_json(path, body)
        if read_json(path) != body:
            raise MDFError('consolidate 证明落盘不完整', code='invalid_review_report')
    item = dict(head=head, sha256=digest(body))
    if item not in proofs:
        proofs.append(item)
    return proofs, ident


def attach_receipt(receipt, proofs, ident):
    receipt['identity'] = ident
    receipt['proofs'] = proofs
    return receipt
