"""repair 补入过滤与变化行证据门。"""
from mdf_core.reviewing.repair_scope import added_resolved_ok, cited_lines, _hunk_lines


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
