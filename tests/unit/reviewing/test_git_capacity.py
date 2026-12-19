"""真实 Git 分层计数与 patch 反例。"""
from pathlib import Path

import pytest

from mdf_core.foundation.errors import MDFError
from mdf_core.reviewing.capacity import measure_changes
from mdf_core.reviewing.local_context import shard_packet
from mdf_core.reviewing.prepare import local
from mdf_core.reviewing.scope import dirty_selected_diff, selected_diff
from mdf_test_support import git
from support_delivery import local_repo, commit


def test_dirty_mixed_layers_and_metadata(tmp_path):
    repo = local_repo(tmp_path)
    left = git(repo, 'rev-parse', 'HEAD').stdout.strip()
    path = repo / 'src/service.py'
    path.write_text('staged = True\n')
    git(repo, 'add', 'src/service.py')
    path.write_bytes(b'\x00binary')
    (repo / 'src/empty.py').touch()
    (repo / 'src/link').symlink_to('service.py')
    git(repo, 'config', 'diff.noprefix', 'true')
    rows, patches, _ = measure_changes(repo, left, left, ['src/service.py', 'src/empty.py', 'src/link'], True)
    mixed = rows['src/service.py']
    assert mixed['added'] == 1 and mixed['deleted'] == 2 and mixed['is_binary']
    assert mixed['before']['oid'] != mixed['after']['oid'] and mixed['after']['size'] == 7
    assert patches['src/service.py'].count('diff --git ') == 2 and mixed['diff_bytes'] == len(patches['src/service.py'].encode())
    assert rows['src/link']['after']['mode'] == '120000'
    assert rows['src/empty.py']['added'] == 0 and 'new file mode' in patches['src/empty.py']
    git(repo, 'rm', '-f', 'src/service.py')
    path.write_text('rebuilt = True\n')
    patch = dirty_selected_diff(repo, left, ['src/service.py'])
    assert 'deleted file mode' in patch and '+rebuilt' in patch and 'src/link' not in patch
    ctx = local(repo, left, single=True)
    packet = shard_packet(repo, ctx, ctx['review_plan']['slots'][0])
    assert any(m['path'] == 'src/empty.py' for m in packet['measurement']['files'])


def test_directory_swap_mode_move_and_large_pathspec(tmp_path):
    repo = local_repo(tmp_path)
    path = repo / 'src/x'
    path.write_text('OLD\n')
    commit(repo)
    left = git(repo, 'rev-parse', 'HEAD').stdout.strip()
    path.unlink()
    path.mkdir()
    (path / 'y').write_text('NEW\n')
    (repo / 'src/service.py').chmod(0o755)
    commit(repo)
    git(repo, 'config', 'diff.noprefix', 'true')
    for a, b in ((left, 'HEAD'), ('HEAD', left)):
        assert 'NEW' not in selected_diff(repo, a, b, ['src/x'])
        assert 'OLD' not in selected_diff(repo, a, b, ['src/x/y'])
        many = [f'src/{"z"*180}{i}' for i in range(1400)]
        assert selected_diff(repo, a, b, many + ['src/x']) == selected_diff(repo, a, b, ['src/x'])
    rows, patches, _ = measure_changes(repo, left, 'HEAD', ['src/service.py'])
    assert 'old mode' in patches['src/service.py'] and rows['src/service.py']['added'] == 0
    (path / 'y').rename(repo / 'src/moved')
    assert local(repo, 'HEAD', single=True)['review_plan']['exact_moves'] == {'src/x/y': 'src/moved'}


def test_fixed_measurement_and_200_binary_files(tmp_path):
    repo = local_repo(tmp_path)
    base = git(repo, 'rev-parse', 'HEAD').stdout.strip()
    for i in range(200):
        (repo / f'src/data{i}').write_bytes(b'\x00' + str(i).encode())
    commit(repo)
    ctx = local(repo, base)
    slot, = ctx['review_plan']['slots']
    assert len(slot['binary']) == 200 and slot['text_files'] == 0
    assert all(item['after']['oid'] and item['after']['size'] >= 2 for entry in slot['items'] for item in entry['comparisons'])
    assert len(shard_packet(repo, ctx, slot)['slot']['paths']) == 200
    (repo / 'src/add.py').write_text('v=0\n')
    commit(repo)
    source = git(repo, 'rev-parse', 'HEAD').stdout.strip()
    git(repo, 'checkout', '--detach', base)
    ctx = local(repo, base, ref=source)
    packet = shard_packet(repo, ctx, ctx['review_plan']['slots'][0])
    measurement = packet['measurement']
    assert measurement['source_ref'] == measurement['policy_ref'] == source
    assert measurement['packages'][0]['value'] == 2 and measurement['files'][0]['path'] == 'src/add.py'


def test_conflict_index_rejected(tmp_path):
    repo = local_repo(tmp_path)
    git(repo, 'checkout', '-b', 'topic')
    path = repo / 'src/service.py'
    path.write_text('topic\n')
    commit(repo)
    git(repo, 'checkout', 'master')
    path.write_text('base\n')
    commit(repo)
    from mdf_core.reviewing.worktree import git as probe
    assert probe(repo, 'merge', '--no-ff', 'topic', check=False).returncode
    with pytest.raises(MDFError, match='冲突 index'):
        local(repo, 'HEAD', single=True)


def test_dirty_head_ref_and_symlink_repo_root(tmp_path):
    from mdf_core.hub.envelope import snapshot
    repo = local_repo(tmp_path)
    alias = tmp_path / 'alias'
    alias.symlink_to(repo, target_is_directory=True)
    name = 'src/service.py'
    (repo / name).write_text('modified = True\n')
    oid = git(repo, 'hash-object', name).stdout.strip()
    for root in (repo, alias):
        rows, _, _ = measure_changes(root, 'HEAD', 'HEAD', [name], dirty=True)
        assert rows[name]['after']['oid'] == oid
    assert snapshot(alias) == snapshot(repo)


def test_local_shard_reserves_hub_wrapper(tmp_path):
    from mdf_core.hub.envelope import HUB_WRAPPER_BYTES, snapshot
    from mdf_core.reviewing.capacity import MAX_PACKET_BYTES, serialized
    repo = local_repo(tmp_path)
    ctx = local(repo, 'HEAD', single=True, force=True)
    ctx['snapshot_digest'] = snapshot(repo)
    slot, = ctx['review_plan']['slots']
    ctx['rules']['project'] = ''
    ctx['hub_overhead'] = {'r1': 8192}
    limit = MAX_PACKET_BYTES - 8192
    ctx['rules']['project'] = 'x' * (limit - serialized(shard_packet(repo, ctx, slot)))
    assert serialized(shard_packet(repo, ctx, slot)) == limit
    ctx['rules']['project'] += 'x'
    with pytest.raises(MDFError, match='超限'):
        shard_packet(repo, ctx, slot)


def test_review_measurement_reads_only_slot_blobs_in_one_batch(tmp_path, monkeypatch):
    import measure_code
    import subprocess
    repo = local_repo(tmp_path)
    paths = ['src/first.py', 'src/second.py', 'src/含 空格.py']
    for name in paths:
        (repo / name).write_bytes(b'a = 1\r\nb = 2\n')
    (repo / paths[-1]).write_bytes(b'c = 3')
    (repo / 'src/hidden.py').write_text('hidden = 1\n')
    commit(repo)
    ref = git(repo, 'rev-parse', 'HEAD').stdout.strip()
    expected = {git(repo, 'rev-parse', f'{ref}:{name}').stdout.strip() for name in paths}
    (repo / paths[0]).write_text('dirty = True\n')
    calls = []
    original = subprocess.run

    def observe(cmd, **kwargs):
        if 'cat-file' in cmd:
            calls.append((cmd[-2:], kwargs['input'].decode().splitlines()))
        return original(cmd, **kwargs)

    monkeypatch.setattr(subprocess, 'run', observe)
    report = measure_code.measure(repo, paths, ref=ref, policy_ref=ref, review=True)
    assert calls == [(['cat-file', '--batch'], sorted(expected))] and len(expected) == 2
    assert {r['path']: r['value'] for r in report['files']} == dict(zip(paths, [2, 2, 1]))


def test_clean_deletion_metadata_and_cross_shard_cause(tmp_path):
    from mdf_core.reviewing.context import context
    from mdf_core.reviewing.report import validate
    from support_review import issue, passing
    repo = local_repo(tmp_path)
    for path in ('src/remove.py', 'src/helper.py', 'src/mode.py'):
        (repo / path).write_text('value = 1\n')
    commit(repo)
    base = git(repo, 'rev-parse', 'HEAD').stdout.strip()
    (repo / 'src/remove.py').unlink()
    (repo / 'src/mode.py').chmod(0o755)
    (repo / 'src/bin.py').write_bytes(b'\x00data')
    (repo / 'src/link').symlink_to('helper.py')
    (repo / 'src/empty.py').touch()
    (repo / 'src/other').mkdir()
    (repo / 'src/other/call.py').write_text('call()\n')
    git(repo, 'add', '--all')
    git(repo, 'update-index', '--add', '--cacheinfo', f'160000,{base},src/nested')
    git(repo, 'commit', '-m', 'test: 核对各种类型')
    (repo / 'src/nested').mkdir()
    ctx = context(repo, against=base, max_shards=2)
    report = passing(ctx)
    first, second = ctx['review_plan']['slots']
    assert second['paths'] == ['src/other/call.py']
    assert ctx['versions']['src/remove.py'][0]['review_mode'] == 'deleted_from_left'
    findings = report['shard_reports'][0]['findings']
    for i, path in enumerate(first['paths'], 1):
        item = issue(ctx, f'r1-r1-f{i}', path, priority=2)
        if path == 'src/remove.py':
            assert item['side'] == 'before' and item['location_kind'] == 'text'
        else:
            assert item['location_kind'] == 'metadata' and item['attributes'] and item['line'] == 1
        findings.append(item)
    for i, path in enumerate(('src/helper.py', 'src/other/call.py'), 10):
        findings.append(issue(ctx, f'r1-r1-f{i}', path, cause='src/remove.py', priority=2))
    report['findings'] = findings
    assert validate(ctx, report)['valid']
    for bad in (dict(line=2), dict(attributes=''), dict(layer='untracked'), dict(location_kind='text')):
        with pytest.raises(MDFError):
            validate(ctx, dict(report, shard_reports=[dict(report['shard_reports'][0], findings=[dict(findings[0], **bad)]),
                                                      report['shard_reports'][1]], findings=[dict(findings[0], **bad)]))
