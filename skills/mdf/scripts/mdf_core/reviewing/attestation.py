"""核验逐层签收、定位和同一份报告内的检查关联。"""
from mdf_core.lifecycle.delivery_state import digest
from .report import require, anchored
from .versions import readable


def location(ctx, point):
    path, i = point['path'], point['comparison']
    versions = ctx['versions'].get(path, [])
    require(0 < i <= len(versions), '定位不在冻结清单')
    layer = versions[i - 1]
    side = layer[point['side']]
    if layer['review_mode'] == 'required_zero' and not layer['before'] and not layer['after']:
        require(point['location_kind'] == 'metadata' and point['line'] == 1 and point['object_id'] == ctx['review_plan']['head']
                and point['layer'] == layer['layer'] and point['attributes'] == attributes(layer), '缺失路径须定位冻结历史')
        return
    require(side and point['layer'] == layer['layer'] and point['object_id'] == side['oid'], '层或对象身份不符')
    if point['location_kind'] == 'text':
        require(readable(side) and 1 <= point['line'] <= side['lines'] and layer['review_mode'] != 'metadata_only', '文本行超出范围')
        require(not point['attributes'], '文本定位须留空 attributes')
    else:
        require(point['line'] == 1 and (not readable(side) or layer['review_mode'] == 'metadata_only'), '文本不能用元数据定位')
        require(point['attributes'] == attributes(layer), '元数据属性不符')


def attributes(layer):
    def describe(side):
        return f"{side['mode']} {side['oid']} {side['size']}" if side else 'absent'
    return describe(layer['before']) + ' -> ' + describe(layer['after'])


def coverage(ctx, slot, row):
    from .local_context import shard_packet
    items = slot['items']
    require([i['path'] for i in items] == slot['paths'] and digest(items) == row['list_sha256'] == slot['list_sha256'], '清单摘要错误')
    packet = ctx.get('packets', {}).get(slot['slot_id']) or shard_packet(None, dict(ctx), slot)
    require(row['packet_sha256'] == packet['packet_sha256'], '回执与派发不符')
    keys = [entry['item'] for entry in row['reviewed'] + row['unreviewed']]
    require(sorted(keys) == list(range(1, len(items) + 1)), '已审和未审必须互斥且完整')
    for entry in row['reviewed']:
        item = items[entry['item'] - 1]
        expected = {layer['comparison']: layer for layer in item['comparisons']}
        require(sorted(c['comparison'] for c in entry['layer_checks']) == sorted(expected), '逐层核对遗漏或重复')
        for check in entry['layer_checks']:
            layer = expected[check['comparison']]
            require(check['review_mode'] == layer['review_mode'] and check['evidence'].strip(), '缺少逐层依据或审查模式错误')
            location(ctx, check['location'])
            require(check['location']['path'] == item['path'] and check['location']['comparison'] == layer['comparison'], '逐层定位与本项不符')
    for entry in row['unreviewed']:
        missing = entry['comparisons']
        require(missing and entry['reason'].strip() and len(set(missing)) == len(missing)
                and max(missing) <= len(items[entry['item'] - 1]['comparisons']), '未审说明不完整')


def cause(ctx, row, finding, slot):
    if slot == 'boundary':
        own = {}
        ids = {c['boundary_id'] for c in row['checks']} | {old['id'] for old in row.get('previous_findings', [])}
    else:
        own = {item['path']: item['comparisons'] for s in ctx['review_plan']['slots'] if s['slot_id'] == slot for item in s['items']}
        ids = {c['boundary_id'] for c in row['boundary_checks']}
    anchors = finding['anchors']
    require(finding['path'] in own or anchors, '片外发现缺少本槽因果锚点')
    for anchor in anchors:
        if anchor['path']:
            require(slot != 'boundary', '2B 只允许本页边或旧项 ID，path 必须为空且 comparison=0')
            require(not anchor['boundary_id'] and 0 < anchor['comparison'] <= len(own.get(anchor['path'], [])), '因果路径不属于本槽')
        else:
            require(anchor['comparison'] == 0 and anchor['boundary_id'] in ids, '因果边不属于本槽')


def edge_paths(edge):
    kind = edge.get('kind')
    if kind == 'cross_shard_move':
        return {edge['source'], edge['target']}
    if kind == 'shared_overlap':
        return {edge['source']}
    if kind in {'contract_change', 'module_dependency'}:
        paths = {edge.get('source_path'), edge.get('target_path')}
        if kind == 'contract_change':
            paths.add(edge['contract'])
        return paths - {None, '', '.mdf/modules.yaml'}
    return set()


def checks(ctx, row, actual, expected):
    require(sorted(c['boundary_id'] for c in actual) == sorted(expected), '边界 checks 缺项或重复')
    found = {f['id']: f for f in row['findings']}
    edges = {e['boundary_id']: e for e in ctx['review_plan']['boundaries']}
    for check in actual:
        key, ids = check['boundary_id'], check['finding_ids']
        require(bool(ids) == (check['result'] == 'finding') and len(set(ids)) == len(ids), '边界 finding_ids 错误')
        edge = edges.get(key, {})
        points = check['locations']
        require(check['evidence'].strip() and (points or 'interaction' in edge or ('kind' not in edge and anchored(check['evidence']))), '边界证据缺少定位')
        for point in points:
            location(ctx, point)
        targets = {p['path'] for p in points}
        related = edge_paths(edge)
        if edge.get('kind') in ('contract_change', 'shared_overlap', 'cross_shard_move', 'module_dependency'):
            require(targets & related, '边界定位与分配无关')
            if edge['kind'] == 'contract_change' and edge['contract'] in ctx['versions']:
                require(edge['contract'] in targets, '契约检查必须核对准确的契约路径')
        for ref in ids:
            require(ref in found, '边界发现不属于本回执')
            finding = found[ref]
            require(finding['path'] in targets, '检查与发现缺少关联：locations 未包含所引 finding 的路径')
            require(finding['path'] in related or any(a['boundary_id'] == key for a in finding['anchors']), '检查与发现缺少关联')
