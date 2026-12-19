"""审查模型提示和实际 stdin 的字节预算。"""
import hashlib
import json

from mdf_core.foundation.errors import MDFError
from .capacity import serialized

SILENCE = ('调用工具前、中、后不发进度文字。仅最后输出一个合法 JSON object。只读，自主选择工具与批次逐项取证，'
           '不得运行测试、改写文件或读取其他报告。必审内容无法核实时如实报告未完成。')
OWNER = SILENCE + '你是 CI Owner。逐 ID 裁定，证据不足或需要复现时 needs-review，不批准或合并 PR。'


def reviewer(slot, number, *, index_dir=None, against=False):
    identity = "slot_id" if against else "id 与 slot_id"
    prompt = (SILENCE + '按 packet.rules、冻结版本与有序清单独立审查。索引按全局序号完整读取。'
            '只返回 reviewer。回显 packet_sha256 和 list_sha256。逐项报告 reviewed.layer_checks 或 unreviewed，'
            '另交 boundary_checks。保留重开项 ID 和级别。'
            'boundary_hints 仅列冻结范围内可静态查证的跨片线索，确定缺陷直接报告。'
            f'{identity} 为 {slot}，新 finding 从 r{number}-{slot}-f1 开始。')
    if index_dir is not None:
        prompt += f' 只读索引目录为 {index_dir}。'
    return prompt


def boundary(page, number, *, index_dir=None):
    prompt = (SILENCE + '按 packet.rules 独立核查接口、数据流、错误传播、共享状态和旧项。逐 ID 交 checks。'
              '每个 finding 的 anchors 只用本页边或分配的旧项 ID，填 boundary_id、path=""、comparison=0。'
              '每条检查的 locations 须含边的定位和 finding_ids 引用的每个本页发现的实际路径。'
              '交互组定位本组成员，无路径 merge 引用完整 commit。'
              'reopened 须在 findings 重交原 ID、原级别和完整证据。未触及的旧项须定位实际修复。'
              '逐项核对 handoff，范围外未知写入 evidence，必审义务未核实填 incomplete。'
              '只交 boundary_review，不带 packet_sha256、page_index。'
              f'第 {page["page_index"]}/{page["total_pages"]} 页，新 finding 从 r{page["round_number"]}-boundary-f{number} 开始。')
    if index_dir is not None and any('block' in e.get('interaction', {}) for e in page['boundaries']):
        prompt += f' 本页交互组及对端按摘要读取 {index_dir}/index-<digest>.json。'
    return prompt


def budget(body, limit, reserve):
    size = serialized(body)
    if size + reserve > limit:
        raise MDFError('实际派发输入超限', code='review_capacity',
                       details=dict(actual=size, reserve=reserve, limit=limit, excess=size + reserve - limit))


def native(path, number=1):
    """只读 against 子会话的任务正文。宿主另填派工头和 opening。"""
    from .capacity import MAX_BOUNDARY_BYTES, MAX_PACKET_BYTES
    from .report import require, schema
    from .reviewer_cli import read_json
    from mdf_core.lifecycle.delivery_state import digest

    packet = read_json(path)
    signature = packet.get('packet_sha256')
    require(signature == digest({k: v for k, v in packet.items() if k != 'packet_sha256'}), '原生派发包摘要不符')
    if 'slot' in packet:
        part = 'reviewer'
        budget(packet, MAX_PACKET_BYTES, 0)
        task = reviewer(packet['slot']['slot_id'], packet['round_number'], against=True,
                        index_dir=path.parent if 'item_pages' in packet else None)
    else:
        part = 'boundary_review'
        budget(packet, MAX_BOUNDARY_BYTES, 0)
        task = boundary(packet, number, index_dir=path.parent)
    definition = schema(against=True, part=part)
    inline = json.dumps(definition, ensure_ascii=False)
    raw = inline.encode('utf-8')
    text = (f'{task}\n只读本次材料 {path}，核对 packet_sha256={signature}，不得读取兄弟槽或其他页。'
            '只交无外壳单一对象，不加前后缀、围栏或重复键。数组无内容时填 []。'
            '逐层核对 comparison、layer、side、object_id。文本用实际正行号和空 attributes，'
            '元数据用 line=1 和实际属性变化。'
            f'必填根键 {", ".join(definition["required"])}。完整输出 schema 如下。\n{inline}')
    return dict(instructions=text, packet_sha256=signature, packet_bytes=serialized(packet),
                instructions_bytes=len(text.encode()), schema_bytes=len(raw), schema_sha256=hashlib.sha256(raw).hexdigest())
