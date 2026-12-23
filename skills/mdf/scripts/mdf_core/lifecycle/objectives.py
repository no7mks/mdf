"""只解析 objectives 的可见步骤。偏移均指向传入的原文，包含原始换行。"""
import re

from mdf_core.foundation.errors import MDFError
from mdf_core.foundation.waiting import run_probe
from mdf_core.workspace.merge_policy import git

VERIFY = {"verify branch", "verify smoke", "verify smart"}
_TASK = re.compile(r"[-*][ \t]+\[([ xX])\][ \t]+([^ \t].*?)[ \t]*$")
_NOTE = re.compile(r"([^（）]+)（([^（）]+)）")
_FENCE = re.compile(r" {0,3}(`{3,}|~{3,})(.*)")
_HEADING = re.compile(r" {0,3}#{1,2}(?:[ \t]|$)")
_TITLE = re.compile(r"## 步骤[ \t]*")


def _visible(text):
    fence = None
    comment = False
    for number, row in enumerate(re.finditer(r"[^\n]*(?:\n|$)", text), 1):
        start, offset = row.span()
        line = row[0].removesuffix("\n").removesuffix("\r")
        if fence:
            if fence.fullmatch(line):
                fence = None
            continue
        if not comment:
            if re.match(r" {0,3}>|(?: {4}|\t)", line):
                continue
            opener = _FENCE.fullmatch(line)
            if opener and (opener[1][0] == "~" or "`" not in opener[2]):
                fence = re.compile(r" {0,3}" + opener[1][0] + "{%d,}[ \t]*" % len(opener[1]))
                continue
        hidden = comment
        if comment or "<!--" in line:
            # 行内代码中的注释示例不开启跨行注释。
            pos = 0
            opening = None
            while pos < len(line):
                if comment:
                    end = line.find("-->", pos)
                    if end < 0:
                        break
                    comment = False
                    pos = end + 3
                else:
                    token = re.search(r"(`+).*?\1|<!--", line[pos:])
                    if not token:
                        break
                    if token[0] == "<!--":
                        comment = True
                        opening = pos + token.start()
                    pos += token.end()
            if comment and opening is not None and line.startswith(("-", "*")):
                # 注释里的字不能补齐名称或尾注。整行替换也须留下注释起点。
                line = line[:opening]
                offset = start + opening
        if not hidden:
            yield number, start, offset, line


def _fail(reason, lines=(), code="invalid_objectives"):
    where = "，行 " + "、".join(map(str, lines)) if lines else ""
    raise MDFError(f"objectives.md{where}：{reason}", code=code)


def _item(row):
    number, start, end, line = row
    match = _TASK.fullmatch(line)
    if match:
        label = match[2]
        note = _NOTE.fullmatch(label)
        name = note[1].rstrip(" \t") if note and note[2].strip(" \t") else label
        return dict(name=name, label=label, checked=match[1] != " ", line=number,
                    start=start, end=end, mark=start + match.start(1))


def parse_fragment(body):
    """仅接受调用者明确提供的步骤正文。"""
    return [item for row in _visible(body) if (item := _item(row))]


def parse_items(text):
    """完整文件须有唯一显式区。单步查询仅检查所需名称的歧义。"""
    headings = []
    active = False
    items = []
    for row in _visible(text):
        line = row[3]
        if _TITLE.fullmatch(line):
            headings.append(row[0])
            active = True
        elif _HEADING.match(line):
            active = False
        elif active and (item := _item(row)):
            items.append(item)
    if len(headings) != 1:
        _fail("重复 ## 步骤" if headings else "缺少 ## 步骤", headings)
    if not items:
        _fail("## 步骤 内没有有效任务", headings)
    return items


def unique(items, name, *, required=True, code="invalid_objectives"):
    matches = [item for item in items if item["name"] == name]
    if len(matches) > 1:
        _fail(f"{name} 重复", [item["line"] for item in matches])
    if not matches and required:
        _fail(f"缺少 {name} 项", code=code)
    return matches[0] if matches else None


def design_item(items):
    return unique(items, "design", code="missing_design_item")


def verify_item(items):
    matches = [item for item in items if item["name"] in VERIFY]
    if len(matches) > 1:
        _fail("Verify 步骤重复：" + "、".join(i["name"] for i in matches), [i["line"] for i in matches])
    return matches[0] if matches else None


def unambiguous(items):
    verify_item(items)
    seen = set()
    for item in items:
        name = item["name"]
        if name in seen:
            unique(items, name)
        seen.add(name)
    return items


def prerequisite(items, name):
    item = unique(items, name)
    earlier = unambiguous(items[:items.index(item)])
    pending = [i["name"] for i in earlier if not i["checked"]]
    if pending:
        raise MDFError(f"{name} 前置未完成", code="stage_prerequisite", details={"pending": pending})
    return item


def mark(text, item, checked=True):
    """只改该行勾符。已符合目标时连大写 X 也保留。"""
    if item["checked"] == checked:
        return text
    offset = item["mark"]
    return text[:offset] + ("x" if checked else " ") + text[offset + 1:]


def read_text(path):
    try:
        if not path.is_file():
            raise MDFError(f"{path} 缺失或不是普通文件", code="invalid_objectives")
        return path.read_bytes().decode("utf-8")
    except (OSError, UnicodeError) as exc:
        raise MDFError(f"无法读取 {path}", code="invalid_objectives") from exc


def git_text(repo, spec, *, checkout=False):
    """从固定对象读取原始字节，恢复工作区时让 Git 按该路径的 checkout 规则转换。"""
    command = ["cat-file", "--filters", spec] if checkout else ["show", spec]
    result = run_probe(["git", *command], cwd=repo, capture_output=True)
    if result.returncode:
        raise MDFError(f"无法读取 {spec}", code="command_failed")
    return result.stdout.decode("utf-8")


def _blob(repo, relative, text):
    """按 git add 的路径规则计算期望 blob，不写 index 或对象库。"""
    result = run_probe(["git", "hash-object", "--stdin", f"--path={relative}"], cwd=repo,
                       input=text.encode("utf-8"), capture_output=True)
    if result.returncode:
        raise MDFError(f"无法核对 {relative} 的 Git 内容", code="command_failed")
    return result.stdout.decode("ascii").strip()


def retry_index(repo, relative, original, desired):
    head, staged = git(repo, "rev-parse", f"HEAD:{relative}", f":{relative}").stdout.splitlines()
    return head == _blob(repo, relative, original) and (staged == head or staged == _blob(repo, relative, desired))


def recorded(repo, relative, desired, ref="HEAD"):
    actual = git(repo, "rev-parse", f"{ref}:{relative}", f":{relative}").stdout.splitlines()
    return read_text(repo / relative) == desired and actual == [_blob(repo, relative, desired)] * 2


def write_change(path, original, desired):
    current = read_text(path)
    if current == desired:
        return
    if current != original:
        _fail("清单在写入前变化")
    path.write_bytes(desired.encode("utf-8"))
    if read_text(path) != desired:
        _fail("清单写入结果不符")


def check_commit(repo, relative, desired):
    if not recorded(repo, relative, desired):
        _fail("清单提交与预期不符")


def replace_lines(text, items, replacement=""):
    """在首个被替换的原行放入新清单，保留其间的说明与示例。"""
    result = []
    left = 0
    for item in items:
        result.extend((text[left:item["start"]], replacement))
        replacement = ""
        left = item["end"]
    return "".join(result) + text[left:]


def start_steps(text, publish):
    items = parse_items(text)
    obsolete = [i for i in items if i["name"] == "close-out"]
    if obsolete:
        text = replace_lines(text, obsolete)
        items = parse_items(text)
    tail = ["catch-up", "consolidate"]
    if publish:
        tail.append("publish")
    names = [item["name"] for item in items]
    newline = "\r\n" if "\r\n" in text else "\n"
    for name in tail:
        if name in names:
            continue
        following = next((i for i in items if i["name"] in tail[tail.index(name) + 1:]), None)
        pos = following["start"] if following else items[-1]["end"]
        prefix = "" if text[:pos].endswith("\n") else newline
        note = "（创建并推送 final tag）" if name == "publish" else ""
        text = text[:pos] + prefix + f"- [ ] {name}{note}" + newline + text[pos:]
        items = parse_items(text)
    steps = [i["name"] for i in unambiguous(items)]
    if steps[-1] != tail[-1] or [s for s in steps if s in {*tail, "publish"}] != tail:
        _fail("清单须依次以 " + "、".join(tail) + " 结束", [i["line"] for i in items if i["name"] in tail])
    return text


def require_release_order(text):
    """只核对已列出的发布步骤，不推断跳过状态或改变联调的勾选时机。"""
    order = ("确认工作线与范围", "integrate", "design", "完成预发布工作", "owner 开发", "converge",
             "lint", "code-review", "verify branch", "fact audit", "catch-up", "consolidate", "publish")
    steps = [i for i in parse_items(text) if i["name"] in order]
    for previous, current in zip(steps, steps[1:]):
        if order.index(previous["name"]) > order.index(current["name"]):
            _fail(f"发布步骤 {current['name']} 须在 {previous['name']} 之前", [previous["line"], current["line"]])
