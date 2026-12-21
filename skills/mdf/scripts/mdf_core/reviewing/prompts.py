"""从唯一协议原文提取固定段，填实直接派工或 Hub 的只读约束。"""
from pathlib import Path
import re

REFERENCES = Path(__file__).resolve().parents[3] / 'references'


def section(name, title):
    text = (REFERENCES / name).read_text(encoding='utf-8')
    value = text.split(title + '\n\n', 1)[1].split('\n#', 1)[0].strip()
    if title.endswith(('opening', '轮次指令')):
        return re.sub(r'(?<!\n)\n(?!\n)', '', value)
    return value


def protocol(title):
    return section('reviewer-protocol.md', '## ' + title)


def opening(kind):
    design = kind == 'design-review'
    first = section('design.md', '#### Design Review opening') if design else protocol('Code Review opening')
    return first + '\n' + protocol('轮次指令')


def header(task, decision):
    template = (REFERENCES / 'dispatch-header.md').read_text().split('```text\n', 1)[1].split('\n```', 1)[0]
    local = task['local']
    fields = dict(slot=task['slot'], access='readonly', MDF_ROOT=local['MDF_ROOT'], git_common_dir=local['git_common_dir'],
                  owner_path=local['owner'], owner_branch=local['owner_branch'], target_path=local['target'], target_branch=local['branch'],
                  design_commit=task['design_commit'], base_commit=task['left'] or 'none', review_head=task['head'], **decision)
    return re.sub(r'(\w+)=<[^>]+>', lambda m: m[1] + '=' + str(fields[m[1]]), template)


def instructions(task, body, decision=None):
    if decision is None:
        decision = dict.fromkeys(('orchestration', 'until', 'yolo', 'stage_remaining', 'slot_quota', 'known_dead_ends'), '见本 attempt 的 payload.decision')
    parts = [header(task, decision), opening(task['kind'])]
    return '\n'.join([*parts, body])


def remaining_rules(text):
    return text.split('## Code Review opening', 1)[0] + '## 执行边界' + text.split('## 执行边界', 1)[1]


def boundary_prompt(number, start):
    return (opening('code-review-boundary')
            + f'\n只返回本页 JSON。仅按本页边、摘要和旧项引用使用 git diff 和 git show。新 finding 从 r{number}-boundary-f{start} 开始。')


def reviewer_prompt(number, key):
    return (f'按 stdin 的 packet.rules 执行。只返回 reviewer JSON，含 exported_changes、boundary_hints、findings。id 与 slot_id 均为 {key}，'
            f'新 finding 从 r{number}-{key}-f1 开始。')
