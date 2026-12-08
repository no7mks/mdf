"""against → 当前工作区的事实审阅 context（允许 dirty）。"""
import posixpath
from concurrent.futures import ThreadPoolExecutor
from functools import cache
from pathlib import Path, PurePosixPath
from tempfile import TemporaryDirectory

from mdf_core.execution.modules import parse_modules
from mdf_core.foundation.errors import MDFError
from mdf_core.foundation.paths import EVIDENCE_LOCK
from mdf_core.foundation.constants import FACT_ROOTS
from mdf_core.inspection.evidence_lock import affected as lock_changes, fact_name
from mdf_core.foundation.yamlutil import parse_yaml
from mdf_core.inspection.audit import audit_payload
from mdf_core.inspection.scan_context import RepoScanContext, ancestors, blob_frontmatter
from mdf_core.inspection.validate_evidence import frontmatter_evidence
from mdf_core.reviewing.context import fingerprint
from mdf_core.reviewing.fact_identity import input_identity
from mdf_core.reviewing.policy import current_policy
from mdf_core.reviewing.scope import review_document, selected_diff
from mdf_core.reviewing.worktree import clean_manifest, git, sha, snapshot, working_snapshot


def references_of(metadata):
    refs = frontmatter_evidence(metadata)
    generated = metadata.get('generated')
    if isinstance(generated, dict):
        refs.extend(value for key in ('source', 'generator')
                    if isinstance(value := generated.get(key), str) and value.strip())
    return sorted(set(refs))


def base_inventory(repo, base, changed):
    entries = git(repo, 'ls-tree', '-r', '-t', '-z', base).stdout.split('\0')
    roots = {str(parent) for root in FACT_ROOTS for parent in (PurePosixPath(root), *PurePosixPath(root).parents)}
    paths, names, facts = set(), {}, set()
    for entry in filter(None, entries):
        header, name = entry.split('\t', 1)
        mode, kind, oid = header.split()
        if (name.startswith('/') or any(part.lower() in {'.git', '..'} for part in name.split('/'))
                or mode == '120000' and name in roots):
            raise MDFError(f'snapshot 路径不安全：{name}', code='invalid_fact_snapshot')
        if kind != 'tree':
            paths.add(name)
        if mode not in {'100644', '100755'} or kind != 'blob':
            continue
        if fact_name(name) or name in FACT_ROOTS:
            facts.add(name)
            names[name] = oid
        elif name in changed and name.endswith(('.md', '.html')):
            names[name] = oid
    metadata = blob_frontmatter(repo, names, '--no-replace-objects')
    return paths, {p: references_of(metadata.get(p, {})) for p in sorted(facts)}, metadata


def fact_context(repo, against, *, include_index=False, global_objects=False):
    return fact_contexts(repo, against, None, include_index=include_index, global_objects=global_objects)[0]


def fact_contexts(repo, against, second, *, include_index, global_objects, rules_changed=False, clean_head=None):
    base = sha(repo, against)
    identity = input_identity(repo)
    tracked = RepoScanContext(repo).tracked
    with TemporaryDirectory(prefix='mdf-fact-') as folder:
        after = Path(folder).resolve() / 'worktree'
        files = clean_manifest(repo, clean_head) if clean_head else None
        if files is None:
            files = working_snapshot(repo, after)
        else:
            after = repo
        fixed = clean_head if after == repo else None
        scan = RepoScanContext(after, original_tracked=tracked)
        if fixed:
            scan.tracked = tracked
            scan.untracked = set()
        if not fixed and (EVIDENCE_LOCK in files or EVIDENCE_LOCK in tracked):
            staged = git(repo, 'diff', '--cached', '--name-only', '--no-renames', '--ignore-submodules=none', '-z', 'HEAD').stdout
            scan.original_staged = ancestors(set(staged.split('\0')) - {''})
        new = {}
        for path in sorted(scan.facts):
            try:
                new[scan.name(path)] = references_of(scan.frontmatter(path)[0])
            except MDFError:
                new[scan.name(path)] = []
        local = current_policy(after)
        config = parse_modules(parse_yaml(local['modules']))
        references = Path(__file__).resolve().parents[3] / 'references'
        rules = {**local, 'mdf': {name: (references / name).read_text(encoding='utf-8') for name in
                 ('fact-audit-against.md', 'fact-audit-delivery.md', 'fact-audit.md', 'repository-contract.md',
                  'repository-documents.md', 'modules.md', 'doc-structure.md')}}

        ignored_path = cache(config.is_ignored)
        owned_path = cache(config.owns)
        document_path = cache(review_document)

        def scope(base):
            changed = git(after, 'diff', '--no-renames', '--ignore-submodules=none', '--name-only', '-z',
                          base, *([fixed] if fixed else []), '--').stdout.split('\0')
            changed = [p for p in changed if p]
            if include_index:
                from mdf_core.workspace.clear_commits import changed_paths

                changed = sorted(set(changed) | changed_paths(repo, base, dirty=True))
            paths, old, previous = base_inventory(repo, base, set(changed))
            validation_paths = files.keys() | paths
            ignored = {}
            for path in changed:
                if not ignored_path(path):
                    continue
                for owner, rule in config.all_ignore_rules():
                    if config.ignore_matches(path, owner, rule):
                        ignored[path] = {'path': path, 'ignore_path': rule.pattern, 'reason': rule.reason}
                        break
            implementations = [p for p in changed if owned_path(p) and not document_path(p) and p not in ignored]
            owned = set(implementations)
            review_paths = [p for p in changed if (p in owned or document_path(p)) and p not in ignored]
            touched = ancestors(set(changed) - ignored.keys())
            changed_set = set(changed)
            if EVIDENCE_LOCK in changed_set:
                reviewed = lock_changes(after, base)
                changed_set.update(old.keys() | new.keys() if reviewed is None else reviewed)
            documents = sorted(p for p in old.keys() | new.keys()
                               if not ignored_path(p) and (p in changed_set or any(
                                   posixpath.normpath(raw) in touched for raw in old.get(p, []) + new.get(p, []))))
            return {'paths': review_paths, 'document_paths': documents, 'implementation_paths': implementations,
                    'ignored': [ignored[p] for p in sorted(ignored)], 'base_mappings': old,
                    'validation_paths': validation_paths, 'previous': previous, 'changed': set(changed),
                    'scope_changes': [p for p in changed if owned_path(p) or document_path(p)]}

        primary = scope(base)
        documents = primary['document_paths']
        review_paths = primary['paths']
        validation_paths = primary.pop('validation_paths')
        previous = primary.pop('previous')
        changed = primary.pop('changed')
        scan.changed = changed.copy()
        with ThreadPoolExecutor(max_workers=2) as pool:
            diff = pool.submit(selected_diff, after, base, fixed, review_paths, changed=changed if not include_index else None)
            comparison = pool.submit(scope, second) if second else None
            audit, _ = audit_payload(after, 'branch', [], [], base,
                                     extra_documents=documents, ignore_modules=config, ignore_paths=validation_paths,
                                     scope_changes=primary.pop('scope_changes'),
                                     global_objects=global_objects, prepared_scan=scan, base_metadata=previous, ignored_path=ignored_path)
        audit.pop('repo')
        result = {'schema_version': 3, 'mode': 'against', 'operation': 'fact-audit',
                  'against': base, 'worktree_sha256': fingerprint(files), 'input_identity': identity,
                  **primary, 'worktree_mappings': new, 'audit': audit,
                  'diff': diff.result(),
                  'rules': rules, 'rules_sha256': fingerprint(rules), 'incomplete': []}
        if include_index:
            result['staged_diff'] = git(repo, 'diff', '--cached', '--no-ext-diff', '--no-textconv',
                                        '--no-renames', '--binary', '--').stdout
        result['context_sha256'] = fingerprint(result)
        expected = result
        if comparison:
            expected = comparison.result()
            if not rules_changed and not expected['paths'] and not expected['document_paths']:
                other, _ = audit_payload(after, 'branch', [], [], second, ignore_modules=config,
                                         ignore_paths=expected['validation_paths'], scope_changes=expected['scope_changes'],
                                         global_objects=global_objects, original_tracked=tracked, base_metadata=expected['previous'])
                expected['audit'] = other
        if after == repo and (sha(repo, 'HEAD') != clean_head or git(repo, '--no-optional-locks', 'status', '--porcelain', '-z').stdout):
            raise MDFError('工作区已变化，请重新审阅', code='invalid_review_snapshot')
        return result, expected
