"""完整 objectives、受信步骤片段与原文位置。"""
from itertools import product

import pytest

from mdf_core.foundation.errors import MDFError
from mdf_core.lifecycle.objectives import design_item, mark, parse_fragment, parse_items, start_steps, unambiguous, unique


@pytest.mark.parametrize("bullet,state,note", tuple(product("-*", " xX", ("", " \t（由 `$mdf code-review` 自勾；报告见 code-review.md）"))))
def test_exact_positions_with_crlf(bullet, state, note):
    line = f"{bullet}\t [{state}]\t code-review{note}\t \r\n"
    before = line + "<!--\r\n## 步骤\r\n-->\r\n## 步骤 \t\r\n### 小节\r\n"
    after = "## 准备\r\n" + line
    text = before + line + after
    item, = parse_items(text)
    assert item["label"] == "code-review" + note and item["name"] == "code-review"
    assert item["checked"] == (state != " ") and item["line"] == 7
    assert text[item["start"]:item["end"]] == line
    for checked in (True, False):
        actual = mark(text, item, checked)
        new_mark = (state if state != " " else "x") if checked else " "
        assert actual == before + line.replace(f"[{state}]", f"[{new_mark}]") + after
        assert parse_items(actual)[0]["checked"] == checked


@pytest.mark.parametrize("label", [
    "code-review extra", "code-review-2", "Code-Review", "code-review (说明)", "code-review（说明",
    "code-review（说明）后缀", "code-review（两）（段）", "code-review（）", "code-review（ ）",
    "design-review", "design/建议", "write-tests/foo", "implement extra", "verify  branch",
])
def test_labels_are_not_prefixes(label):
    item, = parse_items("## 步骤\n- [x] " + label)
    assert item["name"] == label


def test_visible_top_level_items_only():
    examples = (
        "> - [x] design\n  - [x] design\n`- [x] design`\n"
        "~~~~md\n## 步骤\n- [x] design\n~~~\n# 目标\n~~~~\n"
        "```md\n## 截断\n- [x] design\n```\n"
        "<!--\n## 步骤\n- [x] design\n-->\n+ [x] design\n1. [x] design\n"
        "- [✓] design\n- [x]\ndesign\n-\n[x] design\n- [x]  \t\n"
    )
    body = examples + "### H3\n* [ ] design（正式）\n"
    assert not design_item(parse_fragment(body))["checked"]
    with pytest.raises(MDFError, match="缺少 ## 步骤"):
        parse_items(body)
    text = examples + "## 步骤\n" + body + "# 验收\n- [x] design\n"
    assert [i["name"] for i in parse_items(text)] == ["design"]


@pytest.mark.parametrize("body", ["", "## 步骤\n说明\n", "## 步骤\n- [x] lint\n## 步骤\n- [x] lint\n"])
def test_invalid_section_is_never_a_completed_list(body):
    with pytest.raises(MDFError, match="objectives.md"):
        parse_items(body)
    with pytest.raises(MDFError, match="objectives.md"):
        start_steps(body, False)


def test_targeted_lookup_and_full_route_differ_on_unrelated_duplicate():
    items = parse_items("## 步骤\n- [x] lint\n* [X] code-review（通过）\n* [ ] lint （说明）")
    assert unique(items, "code-review")["checked"]
    with pytest.raises(MDFError, match="2、4.*lint"):
        unambiguous(items)


def test_construct_tail_without_erasing_existing_work():
    first = "# 范围\n- [ ] close-out\n## 步骤\n- [ ] 额外  工作\n"
    tail = "* [X] consolidate \t（收口）\n* [ ] publish（发布）\n## 说明\n- [ ] close-out\n"
    text = first + "* [X] close-out （清理）\n" + tail
    assert start_steps(text, True) == first + "- [ ] catch-up\n" + tail
    with pytest.raises(MDFError, match="catch-up"):
        start_steps(first + "- [x] consolidate\n- [ ] catch-up\n", False)


def test_comment_cannot_close_annotation_or_expose_hidden_tasks():
    body = "## 步骤\n- [x] code-review（说明 <!-- 示例）\n* [x] design\n-->\n- [ ] lint\n"
    items = parse_items(body)
    assert not unique(items, "code-review", required=False)
    assert not unique(items, "design", required=False)
    literal = "## 步骤\n- [x] code-review（说明 `<!--`）\n* [ ] design\n"
    assert [i["name"] for i in parse_items(literal)] == ["code-review", "design"]


def test_pick_keeps_inline_comment_block_intact():
    from mdf_core.lifecycle.fix_pick import pick_objectives

    example = "<!--\r\n* [x] 示例\r\n## 步骤\r\n-->\r\n"
    source = "## 步骤\r\n- [ ] 修复 " + example + "- [X] lint\r\n## 准备\r\n说明\r\n"
    picked = pick_objectives(source)
    assert example in picked and picked.endswith("## 准备\r\n说明\r\n")
    assert [i["name"] for i in parse_items(picked)] == [
        "确认目标与约束", "pick", "lint", "code-review", "verify branch", "fact audit", "catch-up", "consolidate",
    ]
