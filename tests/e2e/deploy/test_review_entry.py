"""用安装后的 Skill 和 CLI 验证只读路由，不启动 IDE 或模型。"""
import hashlib
import json

from launcher_support import invoke, payload, upstream
from mdf_core.reviewing.dispatch import native
from mdf_core.reviewing.packet_files import bind_boundary
from mdf_core.reviewing.report import empty_boundary, schema
from mdf_test_support import git
from support_delivery import commit, local_repo
from support_review import checked, passing, shard
from test_core_cache import head, upgrade


def test_offline_cursor_entry_and_native_receipts(tmp_path, python_exe):
    home, source, repo = tmp_path / 'home', upstream(tmp_path), local_repo(tmp_path)
    pin = head(source)
    payload(upgrade(home, source, repo, pin))
    entry = repo / '.agents/skills/mdf/mdf_entry.py'
    launched = invoke(home, [python_exe, '-B', str(entry)], cwd=repo)
    core = repo / '.mdf/cache/mdf-core' / pin
    assert launched.returncode == 0 and launched.stdout.strip() == str(core)
    skill = (core / 'SKILL.md').read_text()
    assert '/mdf' in skill and 'references/code-review.md' in skill
    intent = (core / 'references/code-review.md').read_text()
    assert '/mdf code-review' in intent and '--read-only' in intent and '--max-shards 3' in intent
    commit(repo)
    base = head(repo)
    for name in ('a', 'b', 'c'):
        folder = repo / 'src' / name
        folder.mkdir()
        (folder / 'service.py').write_text('value = 1\n')
    commit(repo)
    tip = head(repo)
    before = git(repo, 'show-ref').stdout

    def cli(*args):
        return invoke(home, [python_exe, '-B', str(core / 'scripts/mdf.py'), *map(str, args)], cwd=tmp_path)

    context = ('review-context', '--repo', repo, '--against', base)
    for bad in (['0'], ['-1'], [''], ['1.5'], ['true'], ['9' * 30], [], ['1', '--max-shards', '3']):
        assert cli(*context, '--max-shards', *bad).returncode
    for flag in ('--read-only', '--output', '--backend', '--max-reviewers'):
        assert cli(*context, flag, '3').returncode
    for limit in (1, 3):
        root = tmp_path / f'run-{limit}'
        path = tmp_path / f'context-{limit}.json'
        options = [] if limit == 1 else ['--max-shards', str(limit)]
        payload(cli(*context, *options, '--output-file', path))
        ctx = json.loads(path.read_text())
        assert ctx['head'] == tip and ctx['max_shards'] == limit
        command = ('review-packet', '--repo', repo, '--output-dir', root)
        assert cli(*command, '--context-file', path, '--max-shards', str(limit)).returncode
        payload(cli(*command, '--context-file', path))
        assert len(ctx['review_plan']['slots']) == limit
        report = passing(ctx)
        rows = []
        for i in range(1, limit + 1):
            file = root / f'shard-r{i}.json'
            verify_dispatch(file, 'reviewer')
            row = shard(json.loads(file.read_text()), against=True)
            if limit == 3 and i == 1:
                row['handoff_digest']['boundary_hints'] = ['src/a/service.py:1']
            (root / f'reports/r{i}.json').write_text(json.dumps(row))
            rows.append(row)
        report['shard_reports'] = rows
        result = payload(cli(*command, '--stage', 'boundary'))['result']
        assert result['boundary_required'] == (limit == 3)
        if limit == 3:
            file = root / 'boundary-packet.json'
            verify_dispatch(file, 'boundary_review')
            page = json.loads(file.read_text())
            raw = dict(empty_boundary(ctx), executed=True, checks=[checked(e, ctx['versions']) for e in page['boundaries']])
            bound, number = bind_boundary(ctx, page, raw, 1)
            assert number == 1 and bound == dict(raw, packet_sha256=page['packet_sha256'])
            (root / 'reports/boundary.json').write_text(json.dumps(bound))
            report['boundary_review'] = raw
        assert payload(cli(*context, '--max-shards', str(limit)))['result'] == ctx
        output = tmp_path / 'report.json'
        output.write_text(json.dumps(report))
        check = ('review-report-check', '--context-file', path, '--report-file', output)
        result = payload(cli(*check))['result']
        assert result['valid'] and result['decision'] == 'pass'
        assert cli(*check, '--max-shards', str(limit)).returncode
        for bad in (dict(max_shards=2), dict(head=base), dict(shard_reports=[]), dict(context_sha256='bad')):
            output.write_text(json.dumps(dict(report, **bad)))
            assert cli(*check).returncode
    assert git(repo, 'show-ref').stdout == before and not git(repo, 'status', '--porcelain').stdout


def verify_dispatch(file, role):
    rendered = native(file)
    inline = json.dumps(schema(against=True, part=role), ensure_ascii=False)
    assert rendered['instructions'].endswith(inline) and rendered['packet_bytes'] == file.stat().st_size
    assert rendered['instructions_bytes'] == len(rendered['instructions'].encode())
    assert rendered['schema_bytes'] == len(inline.encode()) and rendered['schema_sha256'] == hashlib.sha256(inline.encode()).hexdigest()
    assert 'previous_findings' not in inline and 'adjudications' not in inline
