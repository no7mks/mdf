"""把已提交的版本说明材料填进固定 HTML 模板。"""
import html
import json
import re
from pathlib import Path

from html.parser import HTMLParser

from mdf_core.foundation.constants import CHANGELOG_CATEGORIES
from mdf_core.foundation.errors import MDFError
from mdf_core.foundation.paths import tool_root

REF_RE = re.compile(r"\[(pr#\d+|mr!\d+)\]\((?:<)?(https?://[^)\s>]+)(?:>)?\)")
SLOT_RE = re.compile(r"\{\{MDF_([A-Z0-9_]+)\}\}")
MARKER_RE = re.compile(r"\{\{MDF_[A-Z0-9_]+\}\}")
GROUP_ID_RE = re.compile(r"^[a-z][a-z0-9-]{0,31}$")
RESERVED_GROUP_IDS = {"all", "hot"}
HEADING_RE = re.compile(r"^###\s+([A-Za-z]+)\s*$")
TOP_RE = re.compile(r"^- ")
COMMENT_RE = re.compile(r"^\s*<!--.*?-->\s*$")
DATE_RE = re.compile(r"^##\s+\[?[^\s\]]+\]?\s+-\s+(\S+)")
MATERIAL_KEYS = {"project", "audience", "title", "subtitle", "summary", "groups", "prerequisites", "excluded", "checklist", "glossary"}
GROUP_KEYS = {"id", "label", "cards"}
CARD_KEYS = {"title", "analogy", "before", "after", "tip", "hot", "entries"}
PREREQ_KEYS = {"label", "detail"}
EXCLUDED_KEYS = {"title", "reason"}
CHECK_KEYS = {"title", "priority", "steps", "expect"}
CHECK_PRIORITIES = {"P0", "P1", "P2"}
TERM_KEYS = {"term", "definition"}


def parse_entries(excerpt: str) -> list[dict]:
    """按本版 CHANGELOG 的一级条目编号。无法归入条目的内容直接失败。"""
    entries = []
    problems = []
    counts: dict[str, int] = {}
    category = None
    current: list[str] | None = None

    def flush():
        nonlocal current
        if category is None or current is None:
            current = None
            return
        text = "\n".join(current).strip()
        current = None
        if not text:
            return
        counts[category] = counts.get(category, 0) + 1
        entries.append({
            "id": f"{category}#{counts[category]}",
            "category": category,
            "text": text,
            "infra": text.lstrip().startswith("**[运维]") or text.lstrip().startswith("[运维]"),
            "refs": REF_RE.findall(text),
        })

    def reject(line: str):
        problems.append("无法归入条目：" + line.strip()[:40])

    for line in excerpt.splitlines()[1:]:
        if not line.strip() or COMMENT_RE.match(line):
            if current is not None:
                current.append(line)
            continue
        heading = HEADING_RE.match(line)
        if heading:
            flush()
            name = heading.group(1)
            if name not in CHANGELOG_CATEGORIES:
                reject(line)
                category = None
            else:
                category = name
            continue
        if TOP_RE.match(line) and category is not None:
            flush()
            current = [line[2:]]
            continue
        if current is not None and (line.startswith(" ") or line.startswith("\t")):
            current.append(line)
            continue
        reject(line)
    flush()
    if problems:
        raise MDFError("CHANGELOG 本版含有无法归入条目的内容", code="release_notes_invalid", details={"problems": problems})
    return entries


def _marker(name: str, edge: str) -> str:
    return f"<!-- {{{{MDF_{name}_{edge}}}}} -->"


def _span(text: str, name: str) -> tuple[int, int, str]:
    begin = _marker(name, "BEGIN")
    end = _marker(name, "END")
    start = text.find(begin)
    stop = text.find(end, start if start >= 0 else 0)
    if start < 0 or stop < 0:
        raise MDFError(f"版本说明模板缺少 {name} 片段", code="release_notes_audit")
    inner = text[start + len(begin):stop].strip("\n")
    return start, stop + len(end), inner


def _drop(text: str, name: str) -> str:
    start, stop, _inner = _span(text, name)
    return text[:start] + text[stop:]


def _expand(text: str, name: str, rows: list, fill) -> str:
    start, stop, inner = _span(text, name)
    body = "\n".join(fill(inner, row) for row in rows)
    return text[:start] + body + text[stop:]


def _put(text: str, values: dict[str, str]) -> str:
    def replace(match):
        key = match.group(1)
        if key not in values:
            raise MDFError(f"版本说明模板槽 {key} 没有值", code="release_notes_audit")
        return values[key]
    return SLOT_RE.sub(replace, text)


def _esc(value) -> str:
    return html.escape(str(value), quote=True)


def _problem(problems: list[str], message: str):
    problems.append(message)


def _text(value, label: str, problems: list[str]) -> str:
    if not isinstance(value, str) or not value.strip():
        _problem(problems, f"{label} 必须是非空字符串")
        return ""
    if "{{MDF_" in value:
        _problem(problems, f"{label} 含有模板槽")
        return ""
    return value.strip()


def _object(value, allowed: set[str], label: str, problems: list[str]) -> bool:
    if not isinstance(value, dict):
        _problem(problems, f"{label} 必须是对象")
        return False
    extra = sorted(set(value) - allowed)
    if extra:
        _problem(problems, f"{label} 含未知字段 {', '.join(extra)}")
        return False
    return True


def _text_rows(data: dict, name: str, keys: set[str], problems: list[str]) -> list[dict]:
    values = data.get(name, [])
    if not isinstance(values, list):
        _problem(problems, f"{name} 必须是列表")
        return []
    rows = []
    for index, value in enumerate(values, start=1):
        label = f"{name}[{index}]"
        if not _object(value, keys, label, problems):
            continue
        row = {key: _text(value.get(key), f"{label}.{key}", problems) for key in sorted(keys)}
        if name == "checklist":
            priority = value.get("priority")
            if not isinstance(priority, str) or priority not in CHECK_PRIORITIES:
                _problem(problems, f"{label}.priority 必须是 P0、P1 或 P2")
        rows.append(row)
    return rows


def assemble(data, entries: list[dict], *, audit_coverage=False) -> dict:
    """校验业务材料，并算出卡片属性与页眉计数。"""
    problems: list[str] = []
    if not entries:
        _problem(problems, "CHANGELOG 本版没有可展示条目")
    for entry in entries:
        if "{{MDF_" in entry["text"]:
            _problem(problems, f"{entry['id']} 含有模板槽")
    if not isinstance(data, dict):
        raise MDFError("release-notes.json 必须是对象", code="release_notes_invalid")
    extra = sorted(set(data) - MATERIAL_KEYS)
    if extra:
        _problem(problems, f"含未知字段 {', '.join(extra)}")
    by_id = {entry["id"]: entry for entry in entries}
    used: set[str] = set()
    groups = []
    seen_groups: set[str] = set()
    raw_groups = data.get("groups")
    if not isinstance(raw_groups, list) or not raw_groups:
        _problem(problems, "groups 必须是非空列表")
        raw_groups = []
    for index, raw_group in enumerate(raw_groups, start=1):
        label = f"groups[{index}]"
        if not _object(raw_group, GROUP_KEYS, label, problems):
            continue
        group_id = _text(raw_group.get("id"), f"{label}.id", problems)
        if group_id and not GROUP_ID_RE.fullmatch(group_id):
            _problem(problems, f"{label}.id 必须是小写短横线")
        if group_id in RESERVED_GROUP_IDS:
            _problem(problems, f"{label}.id 不能使用保留名 all 或 hot")
        if group_id in seen_groups:
            _problem(problems, f"{label}.id 重复")
        seen_groups.add(group_id)
        group_label = _text(raw_group.get("label"), f"{label}.label", problems)
        raw_cards = raw_group.get("cards")
        cards = []
        if not isinstance(raw_cards, list) or not raw_cards:
            _problem(problems, f"{label}.cards 必须是非空列表")
            raw_cards = []
        for card_index, raw_card in enumerate(raw_cards, start=1):
            card_label = f"{label}.cards[{card_index}]"
            if not _object(raw_card, CARD_KEYS, card_label, problems):
                continue
            refs = raw_card.get("entries")
            picked = []
            if not isinstance(refs, list) or not refs:
                _problem(problems, f"{card_label}.entries 必须是非空列表")
                refs = []
            for ref in refs:
                if not isinstance(ref, str) or ref not in by_id:
                    _problem(problems, f"{card_label} 引用了未知条目 {ref}")
                elif ref in used:
                    _problem(problems, f"条目 {ref} 被重复引用")
                else:
                    used.add(ref)
                    picked.append(by_id[ref])
            hot = raw_card.get("hot")
            if type(hot) is not bool:
                _problem(problems, f"{card_label}.hot 必须是布尔值")
                hot = False
            fields = {
                key: _text(raw_card.get(key), f"{card_label}.{key}", problems)
                for key in ("title", "analogy", "before", "after", "tip")
            }
            search = " ".join(" ".join([
                *fields.values(),
                *(entry["text"] for entry in picked),
                *(label for entry in picked for label, _url in entry["refs"]),
            ]).lower().split())
            cards.append({
                **fields,
                "category": group_id,
                "hot": hot,
                "infra": bool(picked) and all(entry["infra"] for entry in picked),
                "search": search,
                "entries": picked,
            })
        groups.append({"id": group_id, "label": group_label, "cards": cards})
    missing = [entry["id"] for entry in entries if entry["id"] not in used]
    if missing and audit_coverage:
        raise MDFError("发布页面漏覆盖 CHANGELOG 条目", code="release_notes_audit", details={"missing": missing})
    if missing:
        _problem(problems, "未覆盖条目 " + ", ".join(missing))
    project = _text(data.get("project"), "project", problems)
    audience = _text(data.get("audience"), "audience", problems)
    title = _text(data.get("title"), "title", problems)
    subtitle = _text(data.get("subtitle"), "subtitle", problems)
    summary = _text(data.get("summary"), "summary", problems)
    prerequisites = _text_rows(data, "prerequisites", PREREQ_KEYS, problems)
    excluded = _text_rows(data, "excluded", EXCLUDED_KEYS, problems)
    checklist = _text_rows(data, "checklist", CHECK_KEYS, problems)
    glossary = _text_rows(data, "glossary", TERM_KEYS, problems)
    if problems:
        raise MDFError("版本说明材料与 CHANGELOG 不一致", code="release_notes_invalid", details={"problems": problems})
    return _page_model(project, audience, title, subtitle, summary, groups, entries,
                       prerequisites=prerequisites, excluded=excluded, checklist=checklist, glossary=glossary)


def _page_model(project, audience, title, subtitle, summary, groups, entries, *, prerequisites, excluded, checklist, glossary):
    cards = [card for group in groups for card in group["cards"]]
    return {
        "project": project,
        "audience": audience,
        "title": title,
        "subtitle": subtitle,
        "summary": summary,
        "groups": groups,
        "prerequisites": prerequisites,
        "excluded": excluded,
        "checklist": checklist,
        "glossary": glossary,
        "kpis": [
            {"label": "原版条目", "value": str(len(entries))},
            {"label": "业务卡片", "value": str(len(cards))},
            {"label": "重点必看", "value": str(sum(card["hot"] for card in cards))},
            {"label": "纯运维", "value": str(sum(card["infra"] for card in cards))},
        ],
        "tabs": [
            {"id": group["id"], "label": group["label"], "count": str(len(group["cards"]))}
            for group in groups
        ],
        "entries": entries,
    }


def _fill_ref(inner: str, ref: tuple[str, str]) -> str:
    label, url = ref
    return _put(inner, {"REF_URL": _esc(url), "REF_LABEL": _esc(label)})


def _fill_entry(inner: str, entry: dict) -> str:
    block = _expand(inner, "REF", entry["refs"], _fill_ref)
    return _put(block, {
        "ENTRY_ID": _esc(entry["id"]),
        "ENTRY_CATEGORY": _esc(entry["category"]),
        "ENTRY_TEXT": _esc(entry["text"]),
    })


def _fill_card(inner: str, card: dict) -> str:
    inner = _expand(inner, "BUSINESS", [card] if "analogy" in card else [], lambda body, row: _put(body, {
        "CARD_" + key.upper(): _esc(row[key]) for key in ("analogy", "before", "after", "tip")
    }))
    block = _expand(inner, "ENTRY", card["entries"], _fill_entry)
    return _put(block, {
        "CARD_CATEGORY": _esc(card["category"]),
        "CARD_HOT": "true" if card["hot"] else "false",
        "CARD_INFRA": "true" if card["infra"] else "false",
        "CARD_SEARCH": _esc(card["search"]),
        "CARD_TITLE": _esc(card["title"]),
        "ENTRY_COUNT": str(len(card["entries"])),
    })


def _fill_group(inner: str, group: dict) -> str:
    block = _expand(inner, "CARD", group["cards"], _fill_card)
    return _put(block, {"THEME_ID": _esc(group["id"]), "THEME_LABEL": _esc(group["label"])})


def _fill_scalar(inner: str, values: dict[str, str]) -> str:
    return _put(inner, values)


def _optional(page: str, name: str, rows: list, fill) -> str:
    empty = f"{name}_EMPTY"
    if rows:
        return _expand(_drop(page, empty), name, rows, fill)
    return _expand(_drop(page, name), empty, [None], lambda inner, _row: inner)


def _optional_section(page: str, name: str, rows: list) -> str:
    section, nav = f"{name}_SECTION", f"{name}_NAV"
    if not rows:
        return _drop(_drop(page, section), nav)
    page = _expand(page, nav, [None], lambda inner, _: inner)
    page = _expand(page, section, [None], lambda inner, _: inner)
    return _expand(page, name, rows, lambda inner, row: _put(inner, {
        f"{name}_{key.upper()}": _esc(value) for key, value in row.items()
    }))


def _fill_check(inner: str, indexed: tuple[int, dict]) -> str:
    index, row = indexed
    classes = {"P0": "badge-danger", "P1": "badge-warn", "P2": "badge-neutral"}
    return _put(inner, {
        "CHECK_ID": _esc(f"QA-{index:02d}"),
        "CHECK_PRIORITY_CLASS": _esc(classes[row["priority"]]),
        **{f"CHECK_{key.upper()}": _esc(value) for key, value in row.items()},
    })


def render_page(model: dict) -> str:
    """用模板片段重复填充，再替换页眉槽位。"""
    entries = model["entries"]
    cards = [card for group in model["groups"] for card in group["cards"]]
    page = (tool_root() / "assets" / "templates" / "release-notes.html").read_text(encoding="utf-8")
    page = _expand(page, "KPI", model["kpis"], lambda inner, row: _fill_scalar(inner, {
        "KPI_LABEL": _esc(row["label"]), "KPI_VALUE": _esc(row["value"])}))
    page = _expand(page, "TAB", model["tabs"], lambda inner, row: _fill_scalar(inner, {
        "THEME_ID": _esc(row["id"]), "THEME_LABEL": _esc(row["label"]), "THEME_COUNT": _esc(row["count"])}))
    page = _expand(page, "GROUP", model["groups"], _fill_group)
    page = _optional_section(page, "PREREQ", model["prerequisites"])
    page = _optional_section(page, "EXCLUDED", model["excluded"])
    page = _optional(page, "CHECK", list(enumerate(model["checklist"], start=1)), _fill_check)
    page = _optional(page, "TERM", model["glossary"], lambda inner, row: _fill_scalar(inner, {
        "TERM": _esc(row["term"]), "TERM_DEFINITION": _esc(row["definition"])}))
    page = _put(page, {
        "PAGE_TITLE": _esc(f"{model['project']} {model['version']} 版本说明"),
        "PROJECT": _esc(model["project"]),
        "VERSION": _esc(model["version"]),
        "DATE": _esc(model["date"]),
        "PREVIOUS": _esc(model["previous"]),
        "AUDIENCE": _esc(model["audience"]),
        "HEADING": _esc(model["title"]),
        "SUBTITLE": _esc(model["subtitle"]),
        "SUMMARY": _esc(model["summary"]),
        "CARD_TOTAL": str(len(cards)),
        "HOT_TOTAL": str(sum(card["hot"] for card in cards)),
        "ENTRY_TOTAL": str(len(entries)),
        "CHECK_TOTAL": str(len(model["checklist"])),
    })
    if MARKER_RE.search(page):
        raise MDFError("版本说明页面残留模板槽", code="release_notes_audit")
    audit_page(page, entries)
    if not page.endswith("\n"):
        page += "\n"
    return page


class _Audit(HTMLParser):
    def __init__(self):
        super().__init__(convert_charrefs=True)
        self.cards = []
        self.card = None
        self.depth = 0
        self.buffer = None
        self.entry_id = ""
        self.style = False
        self.style_text = []
        self.bad = []

    def handle_starttag(self, tag, attrs):
        attr = dict(attrs)
        classes = set(attr.get("class", "").split())
        if tag in {"link", "iframe", "object", "embed", "base"}:
            self.bad.append(tag)
        if tag == "script" and attr.get("src"):
            self.bad.append("script")
        if tag in {"img", "audio", "video", "source"} and attr.get("src"):
            self.bad.append(tag)
        if tag == "style":
            self.style = True
        href = attr.get("href", "")
        if tag == "a" and href and not href.startswith(("https://", "http://", "#")):
            self.bad.append("local-link")
        if tag == "a" and href.startswith(("https://", "http://")) and "ref" not in classes:
            self.bad.append("bare-link")
        if tag == "article" and "card-item" in classes:
            self.depth += 1
            self.card = {
                "category": attr.get("data-category", ""),
                "hot": attr.get("data-hot", ""),
                "infra": attr.get("data-infra", ""),
                "search": attr.get("data-search", ""),
                "drawers": 0,
                "entries": [],
            }
            self.cards.append(self.card)
        if self.card is not None and tag == "details" and "tech-drawer" in classes:
            self.card["drawers"] += 1
        if tag == "li" and attr.get("data-entry"):
            self.entry_id = attr["data-entry"]
        if tag == "pre" and "entry-text" in classes:
            self.buffer = []

    def handle_endtag(self, tag):
        if tag == "style":
            self.style = False
        if tag == "pre" and self.buffer is not None:
            if self.card is not None:
                self.card["entries"].append((self.entry_id, "".join(self.buffer)))
            self.buffer = None
        if tag == "article" and self.depth:
            self.depth -= 1
            if self.depth == 0:
                self.card = None

    def handle_data(self, data):
        if self.style:
            self.style_text.append(data)
        if self.buffer is not None:
            self.buffer.append(data)


def audit_page(page: str, entries: list[dict]):
    """核对卡片 DOM、原文覆盖和零外链。"""
    from mdf_core.documents.html_documents import visible_text
    visible_text(page)
    parser = _Audit()
    parser.feed(page)
    problems = list(parser.bad)
    css = "".join(parser.style_text)
    if "@import" in css or "url(" in css:
        problems.append("style-import")
    found = []
    for card in parser.cards:
        if card["hot"] not in {"true", "false"} or card["infra"] not in {"true", "false"}:
            problems.append("card-flag")
        if not card["category"] or not card["search"] or card["drawers"] != 1:
            problems.append("card-dom")
        found.extend(card["entries"])
    by_id = {entry["id"]: entry["text"] for entry in entries}
    if sorted(item[0] for item in found) != sorted(by_id):
        problems.append("coverage")
    elif any(text != by_id.get(entry_id) for entry_id, text in found):
        problems.append("entry-text")
    for marker in ("id=\"search\"", "id=\"hide-infra\"", "id=\"toggle-tech\"", "id=\"empty\"",
                   "id=\"checklist\"", "id=\"glossary\"", "data-filter=\"all\"", "data-filter=\"hot\"",
                   "id=\"btn-theme\"", "id=\"btn-export-md\""):
        if marker not in page:
            problems.append(marker)
    if f"覆盖全部 {len(entries)} 条原版更新" not in page:
        problems.append("footer")
    if problems:
        raise MDFError("版本说明页面未通过自检", code="release_notes_audit", details={"problems": problems})


def render_release_page(data, excerpt: str, *, version: str, date: str, previous: str, audit_coverage=False) -> str:
    entries = parse_entries(excerpt)
    model = assemble(data, entries, audit_coverage=audit_coverage)
    model.update(version=version, date=date, previous=previous)
    return render_page(model)


def _hotfix_model(excerpt: str) -> dict:
    # 首轮由 release_notes 写入 CHANGELOG，后续以本版定稿为准。
    entries = parse_entries(excerpt)
    if not entries:
        raise MDFError("hotfix 缺少可展示的 CHANGELOG 条目", code="empty_release_notes")
    cards = [{
        "title": entry["text"].splitlines()[0], "category": "hotfix", "hot": False,
        "infra": entry["infra"], "search": entry["text"].lower(), "entries": [entry],
    } for entry in entries]
    groups = [{"id": "hotfix", "label": "本版变更", "cards": cards}]
    return _page_model("Hotfix", "用户与运维人员", "热修复说明", f"本版共 {len(entries)} 条变更",
                       "展开技术原文可查看完整条目和相关链接。", groups, entries,
                       prerequisites=[], excluded=[], checklist=[], glossary=[])


def _published(repo: Path, version: str) -> bool:
    from mdf_core.workspace.merge_policy import git
    return git(repo, "rev-parse", "--verify", "--quiet", f"refs/tags/v{version}", check=False).returncode == 0


def prepare_release_notes(repo: Path, version: str, *, required: bool):
    """生成页面文本。已有发布 tag 时返回 None。"""
    if _published(repo, version):
        return None
    path = repo / "changes" / version / "release-notes.json"
    has_material = path.is_file()
    if required and not has_material:
        raise MDFError("release 锁定轮需要 changes/<version>/release-notes.json", code="release_notes_required")
    from mdf_core.foundation.yamlutil import read_frontmatter
    from mdf_core.lifecycle.closeout_render import changelog_excerpt
    excerpt = changelog_excerpt((repo / "CHANGELOG.md").read_text(encoding="utf-8"), version)
    meta, _body = read_frontmatter(repo / "changes" / version / "CHANGE.md")
    previous = meta.get("previous_version")
    if not isinstance(previous, str) or not previous.strip() or previous == "none":
        previous = "无"
    date_match = DATE_RE.match(excerpt)
    date = date_match.group(1) if date_match else ""
    if has_material:
        try:
            data = json.loads(path.read_text(encoding="utf-8"))
        except json.JSONDecodeError as exc:
            raise MDFError("release-notes.json 不是合法 JSON", code="release_notes_invalid") from exc
        page = render_release_page(data, excerpt, version=version, date=date, previous=previous,
                                   audit_coverage=(path.parent / "commit-notes.json").is_file())
    else:
        model = _hotfix_model(excerpt)
        model.update(version=version, date=date, previous=previous)
        page = render_page(model)
    return f"changes/{version}/release-notes-{version}.html", page
