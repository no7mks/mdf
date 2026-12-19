"""独立请求重放、逐层签收、目录隔离与分窗。"""
from copy import deepcopy

import pytest

from mdf_core.foundation.errors import MDFError
from mdf_core.reviewing.local_context import prepare_run, verify_run
from mdf_core.reviewing.report import validate_slot
from mdf_core.workspace.clear_commits import load
from mdf_test_support import git, mdf, payload
from support_delivery import commit
from support_hub import invoke, sha
from support_review import issue
from test_incremental_plan import started
from test_review_packets import adjudicate, answer, from_packet, read, save, stage


def packet(exe, repo, root, *opts):
    return mdf(exe, 'review-packet', '--repo', str(repo), '--output-dir', str(root), *opts)


@pytest.mark.parametrize('ledger', [True, False])
def test_against_continuous_repairs(python_exe, tmp_path, ledger):
    _, repo, _ = started(python_exe, tmp_path)
    if not ledger:
        git(repo, 'checkout', '-b', 'scratch', 'develop')
    base = sha(repo)
    for name in ('a', 'b', 'c'):
        directory = repo / 'src' / name
        directory.mkdir()
        (directory / 'value.py').write_text('value = 0\n')
    commit(repo)
    root = tmp_path / 'isolated'
    args = ('--against', base, '--max-shards', '3')
    assert packet(python_exe, repo, repo / '.mdf/tmp/isolate', *args).returncode
    payload(packet(python_exe, repo, root, *args))
    first = read(root / 'plan.json')
    assert first['request']['max_shards'] == first['plan']['max_shards'] == len(first['plan']['slots']) == 3
    assert first['isolated'] and first['context_file'] is None and first['prior_clear'] is None
    assert packet(python_exe, repo, root, '--against', base, '--max-shards', '4').returncode
    run = root
    for i in range(3):
        info = read(run / 'plan.json')
        assert info['isolated'] and info['root_request_sha256'] == first['root_request_sha256']
        if i:
            assert len(info['plan']['slots']) == 1 and 'max_shards' not in info['request']
        grant = tmp_path / 'dispatch.json'
        save(grant, dict(run_dir=str(run), delivery_slug='service-health' if ledger else 'scratch', instance='one',
                         round='first', instructions='只读', single_incremental=bool(i),
                         **{k: info[k] for k in ('left', 'head', 'plan_sha256', 'snapshot_digest')}))
        assert invoke(repo, 'dispatch', '--kind', 'code-review', '--slot', 'reviewer-1', '--payload-file', grant).returncode
        key = f'r{i+1}-r1-f1'
        for slot in info['plan']['slots']:
            body = read(run / f"shard-{slot['slot_id']}.json")
            row = answer(body)
            if slot['slot_id'] == 'r1' and i < 2:
                row['findings'] = [from_packet(body, key, 'src/a/value.py')]
            save(run / 'reports' / (slot['slot_id'] + '.json'), row)
        assert not payload(stage(python_exe, repo, run))['result']['boundary_required']
        assert not load(repo, 'code_review')
        if i == 2:
            break
        adjudicate(python_exe, repo, run, key)
        old = sha(repo)
        (repo / 'src/a/value.py').write_text(f'value = {i+1}\n')
        commit(repo)
        opts = ('--against', old, '--single-incremental')
        assert packet(python_exe, repo, run / 'next', *opts).returncode
        run = run / 'repair'
        payload(packet(python_exe, repo, run, *opts))
    verify_run(repo, run)
    result = mdf(python_exe, 'review-record', '--repo', str(repo), '--against', base, '--head', sha(repo), '--run-dir', str(root))
    assert result.returncode or not payload(result)['result']['recorded']
    assert not load(repo, 'code_review')
    parent = root / 'reports/r1.json'
    save(parent, read(parent))
    assert stage(python_exe, repo, run).returncode


def test_dirty_three_layers_and_attestation(python_exe, tmp_path):
    _, repo, _ = started(python_exe, tmp_path)
    path = repo / 'src/service.py'
    original = path.read_bytes()
    path.write_text('staged\n')
    git(repo, 'add', 'src/service.py')
    path.write_bytes(original)
    (repo / 'external.py').write_text('helper\n')
    (repo / 'src/empty.py').touch()
    (repo / 'src/link').symlink_to('service.py')
    (repo / 'src/binary.py').write_bytes(b'\0binary')
    root = tmp_path / 'run'
    payload(packet(python_exe, repo, root))
    saved = read(root / 'plan.json')
    ctx, _ = prepare_run(repo, root, saved['request'], saved=saved)
    slot, = saved['plan']['slots']
    layers = ctx['versions']['src/service.py']
    assert [e['layer'] for e in layers] == ['staged', 'unstaged']
    assert layers[0]['before'] == layers[1]['after']
    body = read(root / 'shard-r1.json')
    row = answer(body)
    row['findings'] = [issue(ctx, 'r1-r1-f1', 'external.py', cause='src/service.py')]
    validate_slot(ctx, slot, row)
    i = slot['paths'].index('src/service.py')
    for fault in ('duplicate', 'omitted', 'unreviewed', 'missing_layer', 'empty', 'layer', 'line', 'anchor', 'metadata'):
        bad = deepcopy(row)
        checked = bad['reviewed'][i]
        if fault == 'duplicate':
            bad['reviewed'].append(checked)
        elif fault == 'omitted':
            bad['reviewed'].pop()
        elif fault == 'unreviewed':
            bad['unreviewed'] = [dict(item=i+1, comparisons=[1], reason='未完成')]
        elif fault == 'missing_layer':
            checked['layer_checks'].pop()
        elif fault == 'empty':
            checked['layer_checks'][0]['evidence'] = ' '
        elif fault == 'layer':
            bad['findings'][0]['layer'] = 'clean'
        elif fault == 'line':
            bad['findings'][0]['line'] = 2
        elif fault == 'anchor':
            bad['findings'][0]['anchors'] = []
        else:
            bad['reviewed'][slot['paths'].index('src/empty.py')]['layer_checks'][0]['location']['attributes'] = ''
        with pytest.raises(MDFError):
            validate_slot(ctx, slot, bad)
    save(root / 'reports/r1.json', row)
    payload(stage(python_exe, repo, root))
    versions = read(root / 'versions.json')
    del versions['versions']['external.py']
    save(root / 'versions.json', versions)
    assert stage(python_exe, repo, root).returncode
    git(repo, 'rm', '-f', 'src/service.py')
    path.write_bytes(original)
    other = tmp_path / 'other'
    payload(packet(python_exe, repo, other))
    layers = read(other / 'versions.json')['versions']['src/service.py']
    assert [e['layer'] for e in layers] == ['staged', 'untracked']
    assert layers[0]['review_mode'] == 'deleted_from_left' and layers[1]['review_mode'] == 'content'
    (repo / 'late.py').write_text('drift')
    assert stage(python_exe, repo, other).returncode


def test_manifest_pages_and_directory_binding(python_exe, tmp_path):
    _, repo, _ = started(python_exe, tmp_path)
    for i in range(550):
        (repo / 'src' / (str(i) + '中文' * 21 + '.py')).write_text('pass\n')
    commit(repo)
    roots = (tmp_path / 'short', tmp_path / ('长' * 50) / 'run')
    plans, bodies = [], []
    for root in roots:
        payload(packet(python_exe, repo, root))
        plans.append(read(root / 'plan.json'))
        body = read(root / 'shard-r1.json')
        bodies.append(body)
        assert 'items' not in body['slot'] and body['item_count'] == 550
        sequence = []
        for page in body['item_pages']:
            file = root / ("index-" + page['sha256'] + ".json")
            assert file.stat().st_size <= 131072
            sequence.extend(read(file)['items'])
        assert sequence == plans[-1]['plan']['slots'][0]['items']
    assert plans[0]['plan_sha256'] == plans[1]['plan_sha256']
    assert bodies[0]['packet_sha256'] != bodies[1]['packet_sha256']
    prepare_run(repo, roots[0], plans[0]['request'], saved=plans[0])
    file = next(roots[0].glob('index-*.json'))
    file.unlink()
    with pytest.raises(MDFError):
        prepare_run(repo, roots[0], plans[0]['request'], saved=plans[0])


@pytest.mark.parametrize('count', [1, 2, 3])
def test_replicas_check_contract_and_repair_only_accepted_consumer(python_exe, tmp_path, count):
    from test_incremental_plan import lib_module
    from test_review_packets import adjudicate, record
    from support_review import point
    from test_review_integration import respond
    _, repo, ledger = started(python_exe, tmp_path, extra_module=lib_module('default'))
    config = repo / '.mdf/modules.yaml'
    config.write_text(config.read_text().replace('    ignore:', '    contracts: ["api.proto"]\n    ignore:', 1))
    (repo / 'lib').mkdir()
    for file in ('handler', 'unrelated'):
        (repo / f'lib/{file}.py').write_text('old\n')
    (repo / 'api.proto').write_text('old\n')
    commit(repo)
    data = read(ledger / 'delivery.json')
    data['roster'].update(reviewers=count, review_strategy='replicate')
    data['start_commit'] = sha(repo)
    save(ledger / 'delivery.json', data)
    (repo / 'api.proto').write_text('new\n')
    (repo / 'src/service.py').write_text('new\n')
    commit(repo)
    run = tmp_path / 'full'
    payload(packet(python_exe, repo, run))
    saved = read(run / 'plan.json')
    ctx, _ = prepare_run(repo, run, saved['request'], saved=saved)
    assert saved['plan']['mode'] == 'standard' and len(saved['plan']['slots']) == count
    consumer = 'lib/handler.py'
    key = 'r1-r1-f1'
    for i in range(1, count + 1):
        body = read(run / f'shard-r{i}.json')
        row = answer(body, hint=True)
        edge, = body['boundaries']
        check, = row['boundary_checks']
        if i == 1:
            finding = issue(ctx, key, consumer, edge=edge['boundary_id'])
            row['findings'] = [finding]
            check.update(result='finding', finding_ids=[key])
            check['locations'].append(point(consumer, ctx['versions'][consumer][0]))
            for bad in ([], ['r1-r2-f1'], ['fabricated']):
                check['finding_ids'] = bad
                with pytest.raises(MDFError):
                    validate_slot(ctx, saved['plan']['slots'][0], row)
            check['finding_ids'] = [key]
        save(run / f'reports/r{i}.json', row)
    assert not payload(stage(python_exe, repo, run))['result']['boundary_required']
    assert packet(python_exe, repo, run, '--stage', 'adjudicate', '--accept', 'fake').returncode
    adjudicate(python_exe, repo, run, key)
    parent = sha(repo)
    (repo / consumer).write_text('repaired\n')
    commit(repo)
    repair = run / 'repair'
    payload(packet(python_exe, repo, repair, '--against', parent, '--single-incremental'))
    reply = answer(read(repair / 'shard-r1.json'))
    assert not reply['boundary_checks'] and reply['previous_findings'][0]['id'] == key
    save(repair / 'reports/r1.json', reply)
    assert payload(stage(python_exe, repo, repair))['result']['boundary_required']
    page = read(repair / 'boundary-packet.json')
    assert page['expected_boundary_ids'] == [edge['boundary_id']]
    save(repair / 'reports/boundary.json', respond(page))
    assert payload(record(python_exe, repo, run))['result']['recorded']


@pytest.mark.parametrize('kind', ['module_dependency', 'cross_shard_move'])
@pytest.mark.parametrize('bound', [True, False])
def test_verified_other_endpoint_only(python_exe, tmp_path, kind, bound):
    from test_incremental_plan import lib_module
    from support_review import point
    from test_review_packets import boundary
    _, repo, ledger = started(python_exe, tmp_path, extra_module=lib_module('default'))
    data = read(ledger / 'delivery.json')
    data['roster'].update(reviewers=2, review_strategy='partition')
    save(ledger / 'delivery.json', data)
    (repo / 'lib').mkdir()
    if kind == 'cross_shard_move':
        (repo / 'src/service.py').rename(repo / 'lib/call.py')
    else:
        (repo / 'src/service.py').write_text('service = 1\n')
        (repo / 'lib/call.py').write_text('call = 1\n')
    commit(repo)
    run = tmp_path / 'parent'
    payload(packet(python_exe, repo, run))
    saved = read(run / 'plan.json')
    ctx, _ = prepare_run(repo, run, saved['request'], saved=saved)
    for key in ('r1', 'r2'):
        save(run / f'reports/{key}.json', answer(read(run / f'shard-{key}.json')))
    payload(stage(python_exe, repo, run))
    page = read(run / 'boundary-packet.json')
    row = boundary(page)
    edge = next(e for e in page['boundaries'] if e['kind'] == kind)
    check = next(c for c in row['checks'] if c['boundary_id'] == edge['boundary_id'])
    here, other = 'lib/call.py', 'src/service.py'
    finding = issue(ctx, 'r1-boundary-f1', here, edge=edge['boundary_id'])
    row['findings'] = [finding]
    locations = [point(path, ctx['versions'][path][0]) for path in ([here, other] if bound else [here])]
    check.update(result='finding', finding_ids=[finding['id']], evidence='lib/call.py:1 src/service.py:1', locations=locations)
    save(run / 'reports/boundary.json', row)
    adjudicate(python_exe, repo, run, finding['id'])
    (repo / other).write_text('repaired = True\n')
    commit(repo)
    attempted = packet(python_exe, repo, run / 'repair', '--against', saved['head'], '--single-incremental')
    if bound:
        payload(attempted)
    else:
        assert attempted.returncode and not (run / 'repair').exists()


def test_dirty_link_and_snapshot_substitution(python_exe, tmp_path):
    _, repo, _ = started(python_exe, tmp_path)
    outside = tmp_path / 'external.py'
    outside.write_text('not_in_scope = True\n')
    (repo / 'linked.py').symlink_to(outside)
    (repo / 'src/service.py').write_text('print(1)\n')
    root = tmp_path / 'run'
    payload(packet(python_exe, repo, root))
    saved = read(root / 'plan.json')
    ctx, _ = prepare_run(repo, root, saved['request'], saved=saved)
    slot, = saved['plan']['slots']
    row = answer(read(root / 'shard-r1.json'))
    finding = issue(ctx, 'r1-r1-f1', 'linked.py', cause='src/service.py')
    assert finding['location_kind'] == 'metadata'
    row['findings'] = [dict(finding, location_kind='text', attributes='')]
    with pytest.raises(MDFError, match='文本行'):
        validate_slot(ctx, slot, row)
    row['findings'] = [finding]
    save(root / 'reports/r1.json', row)
    payload(stage(python_exe, repo, root))
    snapshot = root / 'versions.json'
    backup = tmp_path / 'backup.json'
    snapshot.rename(backup)
    snapshot.symlink_to(backup)
    assert stage(python_exe, repo, root).returncode
    assert outside.read_text() == 'not_in_scope = True\n'


def test_dirty_binary_attribute_both_layers(python_exe, tmp_path):
    _, repo, _ = started(python_exe, tmp_path)
    (repo / '.gitattributes').write_text('src/service.py -diff\n')
    (repo / 'src/service.py').write_text('staged\n')
    git(repo, 'add', '.gitattributes', 'src/service.py')
    (repo / 'src/service.py').write_text('worktree\n')
    root = tmp_path / 'run'
    payload(packet(python_exe, repo, root))
    layers = read(root / 'versions.json')['versions']['src/service.py']
    assert [c['review_mode'] for c in layers] == ['metadata_only', 'metadata_only']


def test_actual_largest_claim_above_minimum(python_exe, tmp_path, monkeypatch):
    from mdf_core.hub.envelope import assemble
    from mdf_core.hub.routing import largest_claim, render_envelope
    from mdf_core.hub.store import MAX_ID_LENGTH
    from mdf_core.reviewing.capacity import MAX_PACKET_BYTES, serialized
    from support_hub import replicated, hub, ids, report
    parent = tmp_path
    for _ in range(4):
        parent /= '"' * 135
    parent.mkdir(parents=True)
    repo = replicated(parent)
    run = parent / 'run'
    payload(packet(python_exe, repo, run))
    saved = read(run / 'plan.json')
    ctx, _ = prepare_run(repo, run, saved['request'], saved=saved)
    reserve = ctx['hub_overhead']['r1']
    assert reserve > 8192
    for delta, label in ((1, 'excess'), (-1, 'below'), (0, 'exact')):
        data = dict(delivery_slug='service-health', round=label, instructions='核对', run_dir=str(run),
                    **{k: saved[k] for k in ('left', 'head', 'plan_sha256', 'snapshot_digest')})
        assembled = deepcopy(data)
        task = assemble(repo, 'code-review', 'reviewer-1', assembled)
        task.update(task_id='0' * 32, attempt=1)
        measured = serialized(largest_claim(render_envelope(task, assembled)))
        data['instructions'] += 'x' * (MAX_PACKET_BYTES + delta - measured)
        file = tmp_path / 'payload.json'
        save(file, data)
        args = ('dispatch', '--kind', 'code-review', '--slot', 'reviewer-1', '--external', 'all', '--payload-file', file)
        if delta > 0:
            assert 'review_capacity' in invoke(repo, *args).stderr
            continue
        sent = hub(repo, *args)['task']
        worker = 'x' * MAX_ID_LENGTH
        grant = hub(repo, 'claim', '--role', 'reviewer', '--worker-id', worker)
        assert serialized(grant) == MAX_PACKET_BYTES + delta
        print(reserve, delta, serialized(grant))
        task = dict(sent, worker_id=worker)
        rejected = report(repo, task, monkeypatch, body='{"id": 1, "id": 2}')
        assert 'invalid_review_report' in rejected.stderr and 'Traceback' not in rejected.stderr
        payload(report(repo, task, monkeypatch, status='failed'))
        hub(repo, 'release', *ids(sent))
