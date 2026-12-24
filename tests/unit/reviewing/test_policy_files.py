"""固定模块和审查规则的 Git 对象读取。"""
import subprocess

import pytest

from mdf_core.execution.modules import source_modules
from mdf_core.foundation.errors import MDFError
from mdf_core.reviewing.context import blob
from mdf_core.reviewing.fact_rules import manifest_at_tree
from mdf_core.workspace import gitutil
from mdf_test_support import git
from support_delivery import commit, local_repo


def test_policy_reads_preserve_mode_and_view(tmp_path, monkeypatch):
    repo = local_repo(tmp_path)
    gitutil.require_git_root(repo)
    agents = repo / 'AGENTS.md'
    agents.write_bytes('甲\r\n乙\r\n'.encode())
    agents.chmod(0o755)
    commit(repo)
    head = git(repo, 'rev-parse', 'HEAD').stdout.strip()
    raw = git(repo, 'show', head + ':.mdf/modules.yaml').stdout
    old = git(repo, 'rev-parse', head + ':AGENTS.md').stdout.strip()
    module = git(repo, 'rev-parse', head + ':.mdf/modules.yaml').stdout.strip()
    with gitutil.review_object_reads():
        assert blob(repo, head, 'AGENTS.md') == '甲\n乙\n'
        assert source_modules(repo, head)[1] == raw
    git(repo, 'replace', old, module)
    with gitutil.review_object_reads():
        assert blob(repo, head, 'AGENTS.md') == raw
        with monkeypatch.context() as patch:
            patch.setenv('GIT_NO_REPLACE_OBJECTS', '1')
            assert blob(repo, head, 'AGENTS.md') == '甲\n乙\n'
        assert blob(repo, head, 'AGENTS.md') == raw
    git(repo, 'replace', '-d', old)
    git(repo, 'replace', module, old)
    assert source_modules(repo, head)[1] == raw
    agents.unlink()
    agents.symlink_to('.mdf/modules.yaml')
    commit(repo)
    linked = git(repo, 'rev-parse', 'HEAD').stdout.strip()
    with pytest.raises(MDFError, match='普通文件'):
        blob(repo, linked, 'AGENTS.md')
    agents.unlink()
    commit(repo)
    missing = git(repo, 'rev-parse', 'HEAD').stdout.strip()
    assert blob(repo, missing, 'AGENTS.md', required=False) is None
    with pytest.raises(MDFError, match='固定提交缺少'):
        blob(repo, missing, 'AGENTS.md')
    monkeypatch.setattr(gitutil, '_supports_objectmode', lambda *_: False)
    assert blob(repo, head, 'AGENTS.md') == '甲\n乙\n'
    assert source_modules(repo, head)[1] == raw


def test_policy_read_cannot_hide_lost_or_truncated_objects(tmp_path, monkeypatch):
    repo = local_repo(tmp_path)
    gitutil.require_git_root(repo)
    head = git(repo, 'rev-parse', 'HEAD').stdout.strip()
    oid = git(repo, 'rev-parse', head + ':.mdf/manifest.yaml').stdout.strip()
    path = repo / '.git/objects' / oid[:2] / oid[2:]
    with gitutil.review_object_reads():
        expected = manifest_at_tree(repo, head, required=True)
        saved = path.rename(tmp_path / 'save')
        try:
            with gitutil.review_object_reads(fresh=True), pytest.raises(MDFError, match='无法读取'):
                manifest_at_tree(repo, head, required=False)
        finally:
            saved.rename(path)
    assert manifest_at_tree(repo, head, required=True) == expected
    tree = git(repo, 'rev-parse', head + ':.mdf').stdout.strip()
    tree_path = repo / '.git/objects' / tree[:2] / tree[2:]
    for obj, code in ((tree_path, 'command_failed'), (path, 'invalid_rules')):
        saved = obj.rename(tmp_path / 'original')
        try:
            data = saved.read_bytes()
            obj.write_bytes(data[:len(data) // 2])
            with pytest.raises(MDFError) as failed:
                manifest_at_tree(repo, head, required=False)
            assert failed.value.code == code
            if obj == tree_path:
                assert tree in str(failed.value) and str(obj.relative_to(repo)) in str(failed.value)
            else:
                assert str(failed.value) == f'无法读取 {head}:.mdf/manifest.yaml'
        finally:
            saved.replace(obj)
        assert manifest_at_tree(repo, head, required=True) == expected

    run = gitutil.run_probe
    calls = []

    def truncated(args, **kwargs):
        if 'cat-file' in args:
            calls.append(args)
            return subprocess.CompletedProcess(args, 0, b'100644 blob 5\nabc\n', b'')
        return run(args, **kwargs)

    with monkeypatch.context() as patch:
        patch.setattr(gitutil, '_supports_objectmode', lambda *_: True)
        patch.setattr(gitutil, 'run_probe', truncated)
        with pytest.raises(MDFError, match='输出不完整'):
            source_modules(repo, head)
    assert len(calls) == 1
    assert source_modules(repo, head)[1]


def test_review_policy_blobs_recheck_modes_and_replacements_per_pass(tmp_path, monkeypatch):
    from mdf_core.reviewing.context import effective_rules
    from mdf_core.reviewing.evidence import EvidenceSession

    repo = local_repo(tmp_path)
    gitutil.require_git_root(repo)
    agents = repo / 'AGENTS.md'
    agents.write_text('rules\n')
    commit(repo)
    a = git(repo, 'rev-parse', 'HEAD').stdout.strip()
    agents.chmod(0o755)
    (repo / 'other').write_text('change')
    commit(repo)
    b = git(repo, 'rev-parse', 'HEAD').stdout.strip()
    old = git(repo, 'rev-parse', a + ':AGENTS.md').stdout.strip()
    module = git(repo, 'rev-parse', b + ':.mdf/modules.yaml').stdout.strip()
    raw = git(repo, 'show', b + ':.mdf/modules.yaml').stdout
    monkeypatch.setattr(gitutil, '_supports_objectmode', lambda *_: False)
    calls = []
    original = gitutil.run_probe

    def observe(args, **kwargs):
        calls.append(args)
        return original(args, **kwargs)

    monkeypatch.setattr(gitutil, 'run_probe', observe)
    for phase, expected in [('A', 'rules\n'), ('B', raw)]:
        if phase == 'B':
            git(repo, 'replace', old, module)
        calls.clear()
        with EvidenceSession(repo, phase=phase):
            for ref in (a, b):
                rules, _ = effective_rules(repo, ref, ref)
                assert rules['agents'] == expected and rules['modules'] == raw
                assert manifest_at_tree(repo, ref, required=True)
        for path in ('AGENTS.md', '.mdf/modules.yaml'):
            assert sum('show' in cmd and cmd[-1].endswith(':' + path) for cmd in calls) == 1
            assert all(any('ls-tree' in cmd and ref in cmd and any(arg.endswith(path) for arg in cmd) for cmd in calls) for ref in (a, b))


def test_review_commit_resolution_keeps_clear_live_and_views_separate(tmp_path, monkeypatch):
    repo = local_repo(tmp_path)
    head = git(repo, 'rev-parse', 'HEAD').stdout.strip()
    verify = ['rev-parse', '--verify']
    fixed = ['git', *verify, head + '^{commit}']
    raw = ['git', '--no-replace-objects', *verify, head + '^{commit}']
    clear = [*raw[:-1], '--quiet', raw[-1]]
    calls = []
    original = gitutil.run_probe

    def observe(args, **kwargs):
        calls.append(args)
        return original(args, **kwargs)

    monkeypatch.setattr(gitutil, 'run_probe', observe)
    with gitutil.review_object_reads(fresh=True):
        for args in (clear, raw, fixed, clear):
            assert gitutil.run(args, cwd=repo).stdout.strip() == head
        with gitutil.review_object_reads(fresh=True):
            assert gitutil.run(raw, cwd=repo).stdout.strip() == head
    assert calls == [clear, fixed, clear, raw]


def test_review_policy_confirms_missing_agents_after_complete_line(tmp_path, monkeypatch):
    from mdf_core.reviewing.context import effective_rules
    from mdf_core.reviewing.evidence import EvidenceSession

    repo = local_repo(tmp_path)
    gitutil.require_git_root(repo)
    agents = repo / 'AGENTS.md'
    agents.write_text('rules\n')
    commit(repo)
    head = git(repo, 'rev-parse', 'HEAD').stdout.strip()
    agents.unlink()
    commit(repo)
    absent = git(repo, 'rev-parse', 'HEAD').stdout.strip()
    monkeypatch.setattr(gitutil, '_supports_objectmode', lambda *_: False)
    original = gitutil.run_probe
    truncated = []

    def first_line(args, **kwargs):
        result = original(args, **kwargs)
        if 'ls-tree' in args and ':(literal)AGENTS.md' in args and ':(literal).mdf/manifest.yaml' in args:
            rows = result.stdout.splitlines(keepends=True)
            assert rows[0].endswith('\t.mdf/manifest.yaml\n')
            if len(rows) == 2:
                truncated.append(rows[1])
                result.stdout = rows[0]
        return result

    with monkeypatch.context() as patch:
        patch.setattr(gitutil, 'run_probe', first_line)
        with EvidenceSession(repo), pytest.raises(MDFError) as failure:
            effective_rules(repo, head, head)
        assert len(truncated) == 1 and truncated[0].endswith('\tAGENTS.md\n')
        assert failure.value.code == 'command_failed' and f'{head}:AGENTS.md' in str(failure.value)
        with EvidenceSession(repo):
            assert effective_rules(repo, absent, absent)[0]['agents'] is None
    with EvidenceSession(repo):
        assert effective_rules(repo, head, head)[0]['agents'] == 'rules\n'


def test_record_batches_are_independent_and_preserve_native_views(tmp_path, monkeypatch):
    from mdf_core.reviewing.context import effective_rules
    from mdf_core.reviewing.evidence import EvidenceSession
    from mdf_core.reviewing.replay import _record_objects

    repo = local_repo(tmp_path)
    gitutil.require_git_root(repo)
    (repo / 'AGENTS.md').write_text('rules\n')
    commit(repo)
    head = git(repo, 'rev-parse', 'HEAD').stdout.strip()
    old = git(repo, 'rev-parse', head + ':AGENTS.md').stdout.strip()
    module = git(repo, 'rev-parse', head + ':.mdf/modules.yaml').stdout.strip()
    raw = git(repo, 'show', head + ':.mdf/modules.yaml').stdout
    data = dict(start_commit=head, slug='example')
    original = gitutil.run_probe
    probes, batches, singles = [], [], []

    def observe(args, **kwargs):
        result = original(args, **kwargs)
        if gitutil._REVIEW_BATCH in args:
            assert kwargs['cwd'] == repo
            if not kwargs['input']:
                probes.append(not result.returncode and not result.stdout and not result.stderr)
            else:
                batches.append('--no-replace-objects' in args)
        elif 'show' in args or 'ls-tree' in args or 'cat-file' in args:
            singles.append(args)
        return result

    monkeypatch.setattr(gitutil, 'run_probe', observe)
    for phase, expected in [('A', 'rules\n'), ('B', raw)]:
        if phase == 'B':
            git(repo, 'replace', old, module)
        batches.clear()
        singles.clear()
        with EvidenceSession(repo, phase=phase):
            assert _record_objects(repo, data, None, head, head, head) is None
            rules, _ = effective_rules(repo, head, head)
            assert rules['agents'] == expected and rules['modules'] == raw
            assert manifest_at_tree(repo, head, required=True)
        if probes[-1]:
            assert batches == [False, True] and not singles
        else:
            assert not batches and singles
    assert len(probes) == 2
    agents = repo / 'AGENTS.md'
    agents.unlink()
    commit(repo)
    absent = git(repo, 'rev-parse', 'HEAD').stdout.strip()
    with EvidenceSession(repo):
        assert _record_objects(repo, data, None, head, absent, absent) is None
        assert effective_rules(repo, absent, absent)[0]['agents'] is None


def test_record_batch_discards_incomplete_or_failed_prefetch(tmp_path, monkeypatch):
    from mdf_core.reviewing.context import effective_rules
    from mdf_core.reviewing.evidence import EvidenceSession
    from mdf_core.reviewing.replay import _record_objects

    repo = local_repo(tmp_path)
    gitutil.require_git_root(repo)
    agents = repo / 'AGENTS.md'
    agents.write_text('real\n')
    commit(repo)
    head = git(repo, 'rev-parse', 'HEAD').stdout.strip()
    agents.unlink()
    commit(repo)
    absent = git(repo, 'rev-parse', 'HEAD').stdout.strip()
    data = dict(start_commit=head, slug='example')
    original = gitutil.run_probe
    monkeypatch.setattr(gitutil, '_supports_objectmode', lambda exe, cwd=None: cwd == repo)
    commit_frame = f'0|{head}|commit|1|\nx\n'.encode()
    bad = commit_frame + f'1|{head}|blob|3|100644\nbad\n'.encode()
    last = f'2|{head}|blob|4|100644\nfake\n'.encode()

    def inject(args, **kwargs):
        if gitutil._REVIEW_BATCH in args:
            kwargs['stdout'].write(output)
            return subprocess.CompletedProcess(args, rc, None, stderr)
        return original(args, **kwargs)

    monkeypatch.setattr(gitutil, 'run_probe', inject)
    for output, rc, stderr in ((commit_frame[:-1], 0, b''), (bad, 0, b''), (bad + last[:-1], 0, b''), (bad + last.replace(b'2|', b'1|', 1), 0, b''),
                               (bad + last, 1, b'failed'), (bad + last, 0, b'warning'), (bad + b'absent missing\n', 0, b'')):
        with EvidenceSession(repo):
            _record_objects(repo, data, None, head, head, head)
            assert effective_rules(repo, head, head)[0]['agents'] == 'real\n'
    with EvidenceSession(repo):
        _record_objects(repo, data, None, head, absent, absent)
        assert effective_rules(repo, absent, absent)[0]['agents'] is None
    obj = git(repo, 'rev-parse', head + ':AGENTS.md').stdout.strip()
    path = repo / '.git/objects' / obj[:2] / obj[2:]
    moved = path.rename(tmp_path / 'saved')
    try:
        with EvidenceSession(repo), pytest.raises(MDFError) as failure:
            _record_objects(repo, data, None, head, head, head)
            effective_rules(repo, head, head)
        assert failure.value.code == 'command_failed'
    finally:
        moved.rename(path)
