"""自定义 suite 表与测试目录保持一致。"""
from _support import REPO_ROOT


def directories(level):
    return {p.name for p in level.iterdir()
            if p.is_dir() and p.name != '__pycache__' and not p.name.startswith('.')
            and any(test.is_file() for test in p.glob('test_*.py'))}


def test_directories_require_test_files(tmp_path):
    (tmp_path / 'empty').mkdir()
    (tmp_path / 'removed/__pycache__').mkdir(parents=True)
    (tmp_path / 'nested/test_folder.py').mkdir(parents=True)
    (tmp_path / 'active').mkdir()
    (tmp_path / 'active/test_example.py').touch()
    assert directories(tmp_path) == {'active'}


def test_named_suite_directories_match_conventions():
    text = (REPO_ROOT / 'docs/system/testing/conventions.md').read_text(encoding='utf-8')
    section = text.split('## 项目自定义 suite（named suite）\n', 1)[1].split('\n##', 1)[0]
    table = [line for line in section.splitlines() if line.startswith('|')]
    assert table[0].startswith('| suite | 含 `tests/unit/<suite>` |')
    suites = {}
    for row in table[2:]:
        name, unit = (cell.strip() for cell in row.split('|')[1:3])
        assert name not in suites and unit in {'是', '否'}, row
        suites[name] = unit

    assert set(suites) == directories(REPO_ROOT / 'tests/e2e')
    assert {name for name, unit in suites.items() if unit == '是'} == directories(REPO_ROOT / 'tests/unit')
