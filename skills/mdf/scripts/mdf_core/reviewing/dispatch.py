"""审查模型提示和实际 stdin 的字节预算。"""
from mdf_core.foundation.errors import MDFError
from .capacity import serialized

SILENCE = ('调用工具前、中、后不发进度文字。仅最后输出一个合法 JSON object。只读，自主选择工具与批次逐项取证，'
           '不得运行测试、改写文件或读取其他报告。遇拒绝、截断或缺证如实报告未完成。')
OWNER = SILENCE + '你是 CI Owner。逐 ID 裁定，证据不足或需要复现时 needs-review，不批准或合并 PR。'


def reviewer(slot, number, *, index_dir=None):
    prompt = (SILENCE + '按 packet.rules、冻结版本与有序清单独立审查。索引按全局序号完整读取。'
            '只返回 reviewer。回显 packet_sha256 和 list_sha256。逐项报告 reviewed.layer_checks 或 unreviewed，'
            '另交 boundary_checks。保留重开项 ID 和级别。'
            f'id 与 slot_id 为 {slot}，新 finding 从 r{number}-{slot}-f1 开始。')
    if index_dir is not None:
        prompt += f' 只读索引目录为 {index_dir}。'
    return prompt


def boundary(page, number):
    return (SILENCE + '独立核查接口、数据流、错误传播、共享状态和旧项。按每个 boundary_id 返回 checks。'
            '每项核对 locations、evidence 和 finding_ids，只关联同份报告的实际发现。未触及的旧项须定位真实修复。'
            f'第 {page["page_index"]}/{page["total_pages"]} 页，新 finding 从 r{page["round_number"]}-boundary-f{number} 开始。')


def overhead(prompt, backend):
    return len(prompt.encode()) + 2 if backend == 'cursor' else 0


def budget(body, limit, reserve):
    size = serialized(body)
    if size + reserve > limit:
        raise MDFError('实际派发输入超限', code='review_capacity',
                       details=dict(actual=size, reserve=reserve, limit=limit, excess=size + reserve - limit))
