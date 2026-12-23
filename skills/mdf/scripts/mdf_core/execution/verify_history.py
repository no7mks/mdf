"""主链 branch 每次运行独立留存。仅作原始证据，不推进 clear 或替代最终复测。"""
import sys
from contextlib import contextmanager
from contextvars import ContextVar
from hashlib import file_digest
from pathlib import Path
from shutil import copyfile
from tempfile import TemporaryDirectory

from mdf_core.foundation.errors import MDFError
from mdf_core.lifecycle.delivery_state import digest, read_json, write_json
from mdf_core.workspace.gitutil import git_common_dir
from .coverage import valid_increment, matches
from .reports import _collect
from .run_logs import REPORTS, unique_dir
from .verification import incremental_result_passed


_sources = ContextVar('verify_sources', default=None)


def _fingerprint(path):
    if path.resolve() != path or not path.is_file():
        raise ValueError(f'原件路径不符 {path}')
    with path.open('rb') as stream:
        return file_digest(stream, 'sha256').hexdigest()


def _check_files(root, files):
    for name, expected in files.items():
        path = root / name
        try:
            if Path(name).is_absolute() or '..' in Path(name).parts or not path.is_relative_to(root) or _fingerprint(path) != expected:
                raise ValueError(name)
        except (ValueError, OSError) as exc:
            raise MDFError(f'恢复原件 {path}，按原请求重验', code='invalid_review_report',
                           details=dict(reason='failure_source', missing_receipt=str(path))) from exc


@contextmanager
def verify_sources(repo, delivery, frozen=None):
    root = git_common_dir(repo) / 'mdf/verify-runs' / digest(delivery)
    files = {}
    if frozen is not None:
        _check_files(root, frozen)
    token = _sources.set((files, frozen))
    try:
        yield files
    finally:
        _sources.reset(token)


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
        log = item.get('log') or (item.get('report') or {}).get('path')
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
        log = item.get('log') or (item.get('report') or {}).get('path')
        if not item['passed'] and log:
            path = folder.parent / 'failures' / (digest([log, item.get('playbook')]) + '.json')
            write_json(path, dict(run=folder.name, sha256=digest(fields)))


def _cases(files):
    cases = {}
    for path in files:
        _collect(path, cases)
    result = {}
    for name, case in cases.items():
        for test in case['tests']:
            key = (name, test['name'])
            if result.get(key, 'passed') == 'passed':
                result[key] = test['result']
    return result


def _reused(key, evidence, log):
    name, test = key
    for row in evidence.get('reused', []):
        if not isinstance(row, dict) or not row.get('reason') or row.get('report') != log:
            continue
        case = row.get('case')
        if isinstance(case, str) and case.endswith('::' + test):
            module = case.removesuffix('::' + test)
            file, *classes = module.split('::')
            if module == name or '.'.join([file.removesuffix('.py').replace('/', '.'), *classes]) == name:
                return True
    return False


def _covered(repo, item, original, folder, archived, *, replay=False):
    evidence = item['incremental']
    entry = original['entry']
    log = original.get('log') or original['report']['path']
    runs = evidence.get('runs')
    if not isinstance(runs, list) or not isinstance(evidence.get('reused', []), list):
        return False
    fresh = {}
    for index, run in enumerate(runs):
        if (not isinstance(run, dict) or not isinstance(run.get('command'), str) or not run['command'].strip()
                or type(run.get('exit_code')) is not int or 'timeout_seconds' in run or 'timeout_seconds' in (run.get('details') or {})):
            return False
        report = run.get('report')
        command = entry in ('build', 'lint')
        raw = run.get('log') if command else report.get('path') if isinstance(report, dict) else report
        if not isinstance(raw, str) or not raw or raw == log:
            return False
        source = repo / raw
        if not source.is_relative_to(repo / REPORTS) or not replay and source.resolve() != source:
            return False
        dest = archived / str(index)
        if not replay:
            dest.mkdir()
            if command:
                files = [source / 'stdout.log', source / 'stderr.log']
                if entry == 'lint':
                    files.append(source / 'summary.json')
            else:
                files = sorted(source.rglob('*.xml')) if source.is_dir() else [source]
            for n, path in enumerate(files):
                if path.resolve() != path or not path.is_file() or not command and path.suffix != '.xml':
                    return False
                copyfile(path, dest / (path.name if command else f'{n}.xml'))
        files = sorted(p for p in dest.iterdir() if p.name != 'hashes.json')
        hashes = {p.name: _fingerprint(p) for p in files}
        if replay:
            if hashes != read_json(dest / 'hashes.json'):
                return False
        else:
            write_json(dest / 'hashes.json', hashes)
        if command:
            passed = run['exit_code'] == 0 and run.get('passed') is not False
            if entry == 'lint':
                summary = read_json(dest / 'summary.json')
                passed = passed and summary == report and summary.get('all_passed') is True and summary.get('structure_passed') is True
            fresh[entry] = passed
            continue
        results = _cases(files)
        failed = any(status != 'passed' for status in results.values())
        if not results or (not failed and (run['exit_code'] != 0 or run.get('passed') is False)):
            return False
        # 逐项覆盖，后一次红测同样替换先前的通过。混合批次的绿项需有本次复用依据。
        for key, status in results.items():
            fresh[key] = status == 'passed' and (not failed or _reused(key, evidence, raw))
    if not fresh or not all(fresh.values()):
        return False
    if entry in ('build', 'lint'):
        return True
    previous = _cases((folder / log).rglob('*.xml'))
    if original.get('playbook'):
        previous = {k: v for k, v in previous.items() if k[0] == original['playbook']}
    return all(key in fresh or status == 'passed' and _reused(key, evidence, log) for key, status in previous.items())


def _failure(index, delivery, log, playbook):
    ref = read_json(index)
    folder = index.parent.parent / ref['run']
    if folder.parent != index.parent.parent or folder.resolve() != folder:
        raise ValueError('失败来源目录漂移')
    meta = read_json(folder / 'run.json')
    checksum = meta.pop('sha256')
    report = read_json(folder / 'verification-report.json')
    if not (meta['identity'] == delivery and digest(meta) == checksum == ref['sha256'] and digest(report) == meta['report_sha256']):
        raise ValueError('失败来源摘要漂移')
    original, = [row for row in report['results'] if row['passed'] is False and row.get('playbook') == playbook
                 and (row.get('log') or (row.get('report') or {}).get('path')) == log]
    for name, expected in meta['originals'].items():
        if name.startswith(log + '/'):
            path = folder / name
            if _fingerprint(path) != expected:
                raise ValueError(f'原件不符 {path}')
    return original, folder


def _verified_increment(repo, item, original, folder):
    if not incremental_result_passed(item) or item.get('id') != original['id']:
        return False
    first = item['incremental']['original']
    if first.get('passed', False) is not False or first['command'] != original['command']:
        return False
    for key in ('log', 'exit_code', 'report', 'error', 'details'):
        if digest(first.get(key)) != digest(original.get(key)) or digest(item.get(key)) != digest(original.get(key)):
            return False
    targets = original.get('coverage_targets')
    if targets and not (first.get('coverage') == original.get('coverage') and matches(item.get('coverage'), targets) and valid_increment(item, targets)):
        return False
    # 首次核对时保全选测 JUnit，重试和历史回放不依赖会过期的 runner 目录。
    saved = folder / ('incremental-' + digest(item))
    if saved.exists():
        return _covered(repo, item, original, folder, saved, replay=True)
    if _sources.get() and _sources.get()[1] is not None:
        return False
    with TemporaryDirectory(dir=folder) as temp:
        stage = Path(temp)
        if not _covered(repo, item, original, folder, stage):
            return False
        stage.replace(saved)
    return True


def contradicts_failure(repo, delivery, report):
    root = git_common_dir(repo) / 'mdf/verify-runs' / digest(delivery) / 'failures'
    for item in report.get('results', []):
        if not isinstance(item, dict) or not (item.get('passed') or report.get('all_passed')):
            continue
        seen = set()
        for source in (item, item.get('details')):
            if not isinstance(source, dict):
                continue
            native = source.get('report')
            refs = (source.get('log'), native.get('path') if isinstance(native, dict) else None)
            for log in refs:
                if not isinstance(log, str) or not log or log in seen:
                    continue
                seen.add(log)
                index = root / (digest([log, item.get('playbook')]) + '.json')
                if not index.is_file():
                    continue
                capture = _sources.get()
                if capture and capture[1] is not None and index.relative_to(root.parent).as_posix() not in capture[1]:
                    continue
                try:
                    original, folder = _failure(index, delivery, log, item.get('playbook'))
                except (KeyError, TypeError, ValueError, OSError, MDFError) as exc:
                    raise MDFError(f'恢复失败索引及保全原件 {index}', code='invalid_review_report', details={'missing_receipt': str(index)}) from exc
                try:
                    if not _verified_increment(repo, item, original, folder):
                        return True
                    if capture:
                        saved = folder / ('incremental-' + digest(item))
                        paths = [index, folder / 'run.json', folder / 'verification-report.json',
                                 *(p for p in saved.rglob('*') if p.is_file())]
                        capture[0].update({p.relative_to(root.parent).as_posix(): _fingerprint(p) for p in paths})
                except (KeyError, TypeError, ValueError, OSError, MDFError):
                    return True
    return False
