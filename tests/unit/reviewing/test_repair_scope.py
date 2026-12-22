"""repair 补入过滤与变化行证据门。"""
from mdf_core.reviewing.capacity import measure_changes
from mdf_core.reviewing.repair_scope import added_resolved_ok, change_index, cited_lines, _hunk_lines
from mdf_test_support import git
from support_delivery import commit, local_repo


def test_hunk_lines_track_replace_delete_and_add():
    patch = (
        'diff --git a/a.txt b/a.txt\n'
        '--- a/a.txt\n'
        '+++ b/a.txt\n'
        '@@ -1,3 +1,3 @@\n'
        ' keep\n'
        '-old\n'
        '+new\n'
        ' tail\n'
    )
    added, deleted = _hunk_lines(patch)
    assert added == {2} and deleted == {2}


def test_hunk_lines_keep_plus_and_minus_content_inside_hunk():
    patch = (
        'diff --git a/a.txt b/a.txt\n'
        '--- a/a.txt\n'
        '+++ b/a.txt\n'
        '@@ -1,2 +1,2 @@\n'
        ' keep\n'
        '---counter\n'
        '+++counter\n'
    )
    added, deleted = _hunk_lines(patch)
    assert added == {2} and deleted == {2}


def test_cited_lines_accept_range_start_and_special_path():
    path = 'scripts/process-tests/[id].test.mjs'
    assert cited_lines(f'{path}:2-4 fixed', path) == [2]
    assert cited_lines('other.test.mjs:2', path) == []


def test_added_resolved_requires_in_scope_changed_line():
    lines = {
        'a.test.mjs': dict(added=[2], deleted=[2], textless=False, left_count=3, head_count=3),
        'src/build.py': dict(added=[1], deleted=[1], textless=False, left_count=1, head_count=1),
    }
    reviewed = ('a.test.mjs', 'src/build.py')
    assert added_resolved_ok('a.test.mjs:2', 'a.test.mjs', reviewed, lines)
    assert not added_resolved_ok('a.test.mjs:1', 'a.test.mjs', reviewed, lines)
    assert not added_resolved_ok('a.test.mjs:999', 'a.test.mjs', reviewed, lines)
    assert not added_resolved_ok('other.test.mjs:2', 'a.test.mjs', reviewed, lines)
    assert added_resolved_ok('src/build.py:1', 'a.test.mjs', reviewed, lines)


def test_textless_resolved_requires_other_changed_lines():
    lines = {
        'blob.bin': dict(added=[], deleted=[], textless=True, left_count=0, head_count=0),
        'src/build.py': dict(added=[1], deleted=[1], textless=False, left_count=2, head_count=2),
    }
    reviewed = ('blob.bin', 'src/build.py')
    assert not added_resolved_ok('blob.bin:999', 'blob.bin', reviewed, lines)
    assert not added_resolved_ok('src/build.py:999', 'blob.bin', reviewed, lines)
    assert not added_resolved_ok('src/build.py:2', 'blob.bin', reviewed, lines)
    assert added_resolved_ok('src/build.py:1', 'blob.bin', reviewed, lines)


def test_change_index_reads_non_utf8_binary(tmp_path):
    repo = local_repo(tmp_path)
    path = repo / 'blob.bin'
    path.write_bytes(b'\xff\xfe\x00v1')
    commit(repo)
    left = git(repo, 'rev-parse', 'HEAD').stdout.strip()
    path.write_bytes(b'\xff\xfe\x00v2')
    commit(repo)
    head = git(repo, 'rev-parse', 'HEAD').stdout.strip()
    rows, patches, _ = measure_changes(repo, left, head, ['blob.bin'])
    index = change_index(repo, left, head, rows, patches)
    assert rows['blob.bin']['is_binary'] and index['blob.bin']['textless']
