"""固定提交的测试说明判定，覆盖有效命令、兼任输入和无法证明的变更。"""
import pytest

from mdf_core.foundation.yamlutil import parse_yaml
from mdf_core.lifecycle.incremental_plan import build_plan
from mdf_core.reviewing.rule_review import ordinary_changes
from mdf_core.reviewing.testing_inputs import input_changes
from mdf_test_support import git
from support_delivery import commit, local_repo

PAGE = 'docs/system/testing/billing.md'
BOOK = 'tests/playbooks/check.md'
META = 'command: fallback\ncommands: [one, two]\nparallel: false\n'


def save(repo, header, body='目的与用例', ending='\n'):
    (repo / PAGE).write_bytes(f'---\n{header}---\n{body}\n'.replace('\n', ending).encode())
    commit(repo)
    return git(repo, 'rev-parse', 'HEAD').stdout.strip()


def setup(tmp_path, header=META, *, named=True):
    repo = local_repo(tmp_path)
    modules = repo / '.mdf/modules.yaml'
    if named:
        modules.write_text(modules.read_text().replace('named: []', 'named: [billing]'))
    return repo, save(repo, header)


def actions(repo, base, head, config):
    result = build_plan(repo, None, {'branch': 'feature/demo'}, base, explicit_head=head, ref_oids={})
    assert result['fact']['facts'] == [PAGE]
    assert result['verify']['action'] == ('smart' if config else 'skip')
    assert result['review']['action'] == ('focused' if config else 'skip')
    assert result['review']['paths'] == result['verify']['paths'] == ([PAGE] if config else [])
    return result['review']


@pytest.mark.parametrize('header,config', [
    (META + 'evidence:\n  - path: src/a.py\n  - path: src/b.py\n', False),
    (META.replace('fallback', 'ignored'), False),
    (META.replace('one, two', 'two, one'), True),
    (META.replace('false', 'true'), True),
    ('commands: []\n', True),
    (META + 'parallel: false\n', True),
    (META + 'evidence:\n  - path: a\n    path: b\n', True),
    (META + 'broken\n', True),
])
def test_named_inputs_from_commits_only(tmp_path, header, config):
    repo, base = setup(tmp_path)
    head = save(repo, header, '变更说明', '\r\n')
    (repo / PAGE).write_text('工作区不作为证据')
    actions(repo, base, head, config)
    assert parse_yaml('parallel: true\nparallel: false') == {'parallel': False}


@pytest.mark.parametrize('bad', [b'\xff', b'\x00', b'no frontmatter', 'link', 'executable'])
def test_invalid_pages_are_not_material(tmp_path, bad):
    repo, base = setup(tmp_path)
    doc = repo / PAGE
    if bad == 'link':
        doc.unlink()
        doc.symlink_to('conventions.md')
    elif bad == 'executable':
        doc.chmod(0o755)
    else:
        doc.write_bytes(bad)
    commit(repo)
    head = git(repo, 'rev-parse', 'HEAD').stdout.strip()
    assert input_changes(repo, ordinary_changes(repo, base, head)) == [(base, head, PAGE)]


@pytest.mark.parametrize('field', ['sourceset', 'contracts', 'extra_inputs', 'tests', 'rule', 'owner'])
def test_both_endpoints_protect_other_inputs(tmp_path, field):
    repo, _ = setup(tmp_path)
    modules = repo / '.mdf/modules.yaml'
    raw = modules.read_text()
    if field == 'rule':
        manifest = repo / '.mdf/manifest.yaml'
        manifest.write_text(manifest.read_text() + f'rules:\n  code-review: {PAGE}\n')
    elif field == 'owner':
        modules.write_text(raw.replace('named: [billing]', 'named: []'))
    elif field in ('tests', 'sourceset'):
        modules.write_text(raw.replace(f'{field}:\n', f'{field}:\n' + ('        ' if field == 'tests' else '      ') + f'- {PAGE}\n', 1))
    else:
        modules.write_text(raw.replace('    ignore: []', f'    {field}: [{PAGE}]\n    ignore: []'))
    base = save(repo, META, '更新')
    head = git(repo, 'rev-parse', 'HEAD^').stdout.strip()
    assert input_changes(repo, ordinary_changes(repo, head, base)) == [(head, base, PAGE)]
    if field != 'rule':
        modules.write_text(raw)
    tip = save(repo, META, '再次更新')
    assert input_changes(repo, ordinary_changes(repo, base, tip)) == [(base, tip, PAGE)]


def test_playbook_members_and_availability(tmp_path):
    repo, _ = setup(tmp_path, 'title: billing\n')
    book = repo / BOOK
    book.parent.mkdir(parents=True, exist_ok=True)
    book.write_text('---\nsuites: [billing]\n---\n## S01 检查账单\n')
    base = save(repo, 'title: billing\n', '有手册')
    head = save(repo, 'title: billing\n', '正文')
    actions(repo, base, head, False)
    book.write_text('---\nsuites: [release]\n---\n## S01 检查账单\n')
    tip = save(repo, 'title: billing\n', '移除手册')
    assert input_changes(repo, ordinary_changes(repo, head, tip)) == [(head, tip, PAGE)]


def test_restore_is_reviewed_even_with_zero_net_diff(tmp_path):
    repo, base = setup(tmp_path)
    changed = save(repo, 'command: fallback\n')
    head = save(repo, META)
    review = actions(repo, base, head, True)
    assert {row['head'] for row in review['testing_changes']} == {changed, head}


def test_unregistered_page_does_not_need_a_command(tmp_path):
    repo, base = setup(tmp_path, 'title: billing\n', named=False)
    actions(repo, base, save(repo, 'title: billing\n', '正文'), False)
