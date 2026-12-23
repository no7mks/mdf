"""同一只读历史层的两次验父，以及重新选父时的现场复核。"""
import json
import os
import shutil

from mdf_core.lifecycle import target_integration
from mdf_core.reviewing import history, local_context, rechecks
from mdf_test_support import payload
from test_review_integration import complete, consolidate, finish_pages, incoming, integrate, packet, prepare, verify


def test_history_rechecks_receipts_and_git_before_binding(python_exe, tmp_path, monkeypatch):
    exe = python_exe
    other, repo, full = prepare(exe, tmp_path, 1)
    incoming(other, 1, 1, suffix='first')
    _, opts = integrate(exe, repo, tmp_path)
    run = full / 'next'
    payload(packet(exe, repo, run, *opts))
    finish_pages(exe, repo, run)
    payload(verify(exe, repo, run))
    consolidate(repo)
    assert payload(complete(exe, repo))['completed']
    incoming(other, 1, 1, suffix='second')
    _, opts = integrate(exe, repo, tmp_path)
    state = target_integration.state_path(repo, 'feature/service-health')
    pending = state.read_bytes()
    nxt = run / 'next'
    receipt = full / 'reports/r1.json'
    stamp = receipt.stat()
    attrs = other / '.git/info/attributes'
    attrs.parent.mkdir(exist_ok=True)
    original = history.verify_parent

    def dispatch():
        return packet(exe, repo, nxt, *opts)

    for mode, message in [('mtime', '完整交付指针已失效'), ('git', '审查计划或快照漂移')]:
        visits = []

        def change_after_first(repo, parent, *args, **kwargs):
            result = original(repo, parent, *args, **kwargs)
            if parent == full:
                visits.append(parent)
                if len(visits) == 1:
                    if mode == 'mtime':
                        os.utime(receipt, ns=(stamp.st_atime_ns, stamp.st_mtime_ns + 1000000))
                    else:
                        attrs.write_text('src/own.py -diff\n')
            return result

        with monkeypatch.context() as patch:
            patch.setattr(history, 'verify_parent', change_after_first)
            denied = dispatch()
        error = json.loads(denied.stderr)
        assert visits and denied.returncode and error['error'] == 'invalid_review_report' and message in error['message']
        assert not nxt.exists() and state.read_bytes() == pending
        if mode == 'mtime':
            os.utime(receipt, ns=(stamp.st_atime_ns, stamp.st_mtime_ns))
        else:
            attrs.unlink()

    # 同一父层再次选父时，实际选中另一份可读证据也不能替代已冻结的锚点。
    select = rechecks.last_parent
    freeze = rechecks.freeze_parent
    alternate = tmp_path / 'alternate'
    shutil.copytree(full, alternate, ignore=shutil.ignore_patterns('next'))
    verify_run = local_context.verify_run
    for mode in ('selection', 'moved', 'proof', 'authorization', 'multiple'):
        injections = []
        rebuilt = []

        def track(repo, root, **kwargs):
            result = verify_run(repo, root, **kwargs)
            rebuilt.append(root)
            return result


        def change_selection(repo, data, pointer, **kwargs):
            chosen = select(repo, data, pointer, **kwargs)
            if not kwargs.get('archived') and not injections:
                injections.append(chosen)
                if mode == 'moved':
                    return dict(chosen, root=str(alternate), last=str(alternate))
                if mode == 'selection':
                    return dict(chosen, last_plan_sha256='0' * 64)
                if mode in ('authorization', 'multiple'):
                    if mode == 'multiple':
                        attrs.write_text('src/own.py -diff\n')
                    return dict(chosen, instance='other')
            return chosen

        def change_proof(repo, data, left, **kwargs):
            result = freeze(repo, data, left, **kwargs)
            if injections and mode == 'proof':
                return dict(result, material_proofs=[{'head': left}])
            return result

        with monkeypatch.context() as patch:
            patch.setattr(local_context, 'verify_run', track)
            patch.setattr(rechecks, 'last_parent', change_selection)
            patch.setattr(rechecks, 'freeze_parent', change_proof)
            denied = dispatch()
        assert injections and denied.returncode
        error = json.loads(denied.stderr)
        assert error['error'] == 'invalid_review_report'
        if mode == 'multiple':
            assert any(text in error['message'] for text in ('完整交付指针已失效', '审查计划或快照漂移'))
        else:
            assert ('合流父证据已变化或丢失' if mode in ('proof', 'moved') else '完整交付指针已失效') in error['message']
        assert not nxt.exists() and state.read_bytes() == pending
        if mode == 'moved':
            assert alternate in rebuilt and full in rebuilt[rebuilt.index(alternate) + 1:]
        if mode == 'multiple':
            attrs.unlink()

    result = payload(dispatch())['result']
    assert json.loads(state.read_text())['review_binding']['plan_sha256'] == result['plan_sha256']
    assert payload(dispatch())['result'] == result
