"""主链 branch 每次运行独立留存。仅作原始证据，不推进 clear 或替代最终复测。"""
import sys
from hashlib import file_digest
from shutil import copyfile

from mdf_core.foundation.errors import MDFError
from mdf_core.lifecycle.delivery_state import digest, read_json, write_json
from mdf_core.workspace.gitutil import git_common_dir
from .run_logs import REPORTS, unique_dir


def begin(repo, report, head, clean):
    try:
        return _begin(repo, report, head, clean)
    except (MDFError, OSError) as exc:
        print(f'无法保全本轮输入，沿原 Verify 请求保留原件并核对缺项：{exc}', file=sys.stderr)


def _begin(repo, report, head, clean):
    from mdf_core.reviewing.attempt import identity
    from mdf_core.hub.envelope import snapshot
    ledger = report.parent / 'delivery.json'
    if not ledger.is_file() or ledger.is_symlink():
        return None
    data = read_json(ledger)
    if not {'branch', 'slug', 'start_commit'} <= data.keys():
        return None
    delivery = identity(repo, data)
    root = git_common_dir(repo) / 'mdf/verify-runs' / digest(delivery)
    if root.resolve() != root:
        raise MDFError('保全目录不可经 symlink')
    root.mkdir(parents=True, exist_ok=True)
    folder = unique_dir(root, head)
    return folder, dict(identity=delivery, head=head, clean=clean, snapshot_digest=head if clean else snapshot(repo))


def preserve(repo, run, result):
    if not run:
        return
    try:
        _save(repo, *run, result)
    except (OSError, MDFError) as exc:
        print(f'无法保全本轮报告，保留日志并核对原请求缺项：{exc}', file=sys.stderr)


def _save(repo, folder, fields, result):
    originals = {}
    for item in result['results']:
        log = item.get('log')
        if not log:
            continue
        directory = repo / log
        if directory.resolve() != directory or directory.parent != repo / REPORTS:
            continue
        for source in sorted(directory.rglob('*')):
            if source.is_symlink() or not source.is_file() or source.resolve() != source:
                continue
            name = source.relative_to(repo).as_posix()
            target = folder / name
            target.parent.mkdir(parents=True, exist_ok=True)
            copyfile(source, target)
            with target.open('rb') as stream:
                originals[name] = file_digest(stream, 'sha256').hexdigest()
    write_json(folder / 'verification-report.json', result)
    fields.update(originals=originals, report_sha256=digest(result), all_passed=result['all_passed'],
                  exit_code=0 if result['all_passed'] or result.get('pending') else 1)
    write_json(folder / 'run.json', dict(fields, sha256=digest(fields)))
    # 各入口均有独立运行目录。仅索引实跑失败，缺少原始结果不能反推通过。
    for item in result['results']:
        if not item['passed'] and item.get('log'):
            path = folder.parent / 'failures' / (digest(item['log']) + '.json')
            write_json(path, dict(run=folder.name, sha256=digest(fields)))


def contradicts_failure(repo, delivery, report):
    root = git_common_dir(repo) / 'mdf/verify-runs' / digest(delivery) / 'failures'
    for item in report.get('results', []):
        if isinstance(item, dict) and item.get('log') and (item.get('passed') or report.get('all_passed')):
            if (root / (digest(item['log']) + '.json')).is_file():
                return True
    return False
