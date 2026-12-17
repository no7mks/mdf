"""冻结合流的逐路径复核义务与容量维度。"""
from collections import defaultdict

from mdf_core.execution.modules import source_modules
from mdf_core.lifecycle.delivery_state import digest
from mdf_core.lifecycle.incremental_plan import rule_paths
from .capacity import MAX_SHARD_DIFF_BYTES, MAX_SHARD_DIFF_LINES, MAX_SHARD_FILES
from .git_evidence import sources
from .incremental_route import old_findings
from .interaction import interaction_groups


def dimensions(size):
    limits = (('diff_lines', MAX_SHARD_DIFF_LINES), ('text_files', MAX_SHARD_FILES), ('diff_bytes', MAX_SHARD_DIFF_BYTES))
    return [key for key, limit in limits if size[key] > limit]


def classify(repo, left, head, config, review, paths, rows, changed, dirty, snapshot, verified, previous, prior):
    indexes = {}
    interaction = review['interaction']
    edges, primary = interaction_groups(config, interaction, left, head, indexes)
    zeros = {p for p in paths if p not in changed and rows[p]['before'] == rows[p]['after'] and not rows[p]['diff_bytes']}
    guards = defaultdict(list)
    verified = bool(verified and snapshot and not dirty)
    if verified and zeros:
        from .report import references_path
        configs = [config, source_modules(repo, left)[0]]
        rules = rule_paths(repo, left) | rule_paths(repo, head)
        old = {f['path'] for _, f in old_findings(previous).values()}
        old.update({p for k, p in prior['exact_moves'].items() if k in old})
        unresolved = [c['evidence'] for c in previous['boundary_review']['checks'] if c['result'] == 'finding']
        for path in zeros:
            reasons = guards[path]
            if path not in primary or path not in interaction['upstream']:
                reasons.append('insufficient_evidence')
            if path in interaction['files']:
                reasons.append('shared')
            if path in rules:
                reasons.append('rules')
            if path in old or any(references_path(text, path) for text in unresolved):
                reasons.append('previous_finding')
            owners = []
            for cfg in configs:
                if any(m.contract(path) for m in cfg.modules.values()):
                    reasons.append('contract')
                if cfg.is_ignored(path):
                    reasons.append('ignored')
                names = cfg.modules_for_paths(repo, [path])
                if len(names) != 1:
                    reasons.append('ambiguous_owner' if names else 'unowned')
                owners.append(names)
            if owners[0] != owners[1]:
                reasons.append('ambiguous_owner')
        proofs = sources(repo, snapshot, review, zeros, rows, rules, previous.get('local_commits', ()))
    groups = defaultdict(list)
    entries = []
    counts = dict(changed=0, required_zero=0, reference=0)
    for path in paths:
        key = None
        kind, reasons = 'changed', ['git_delta']
        if path in zeros:
            kind = 'required_zero'
            reasons = ['dirty'] if dirty else ['history_unverified']
            if verified:
                reasons = guards[path] or proofs[path]
                if reasons[0] in ('pre_left', 'upstream_restore'):
                    kind, key = 'reference', primary[path]
                    groups[key].append(path)
        counts[kind] += 1
        entries.append(dict(path=path, kind=kind, reasons=sorted(set(reasons)), boundary_id=key))
    classification = dict(counts=counts, paths=entries,
                          reference_groups=[dict(boundary_id=k, paths=groups[k]) for k in sorted(groups)])
    fields = dict(classification=classification, history_verified=verified, review_snapshot_sha256=digest(snapshot) if snapshot else None,
                  parent_plan_sha256=prior['plan_sha256'] if prior else None, target_ref_oids=snapshot['target_ref_oids'] if snapshot else {},
                  indexes=indexes)
    return [e['path'] for e in entries if e['kind'] != 'reference'], edges, fields
