"""事实页 evidence 声明、规范键与纯值投影。"""
import datetime
import hashlib
import json
import math
import posixpath
import re
from dataclasses import dataclass
from pathlib import PurePosixPath

from mdf_core.foundation.constants import SYSTEM_DOC_TYPES, USER_GUIDE_DOC_TYPE
from mdf_core.foundation.errors import MDFError
from mdf_core.foundation.yamlutil import parse_yaml, strip_inline_comment, split_flow_items

try:
    import tomllib
except ImportError:
    tomllib = None

REGION = r"[a-z0-9][a-z0-9._-]{0,63}"
MARKER = re.compile(r"^\s*(?:#|//|/\*|--|;|<!--)\s*mdf:contract:(start|end)\s+(" + REGION + r")(?:\s*(?:\*/|-->))?\s*$")
ROLES = {"system-boundary", "system-architecture"}


def error(message, code="invalid_anchor"):
    return MDFError(message, code="evidence." + code)


def canonical(value):
    return json.dumps(value, sort_keys=True, ensure_ascii=False, allow_nan=False, separators=(",", ":"))


def digest(domain, data):
    return "sha256:" + hashlib.sha256(("mdf-evidence-" + domain + "-v1\0" + data).encode()).hexdigest()


@dataclass(frozen=True)
class EvidenceAnchor:
    path: str
    kind: str
    spec: str | tuple = ""
    depth: int | None = None

    @property
    def lock_key(self):
        if self.kind == "content":
            return "content"
        spec = canonical(self.spec) if self.kind == "keys" else self.spec
        return f"{self.kind}:{spec}" + (f":{self.depth}" if self.depth else "")

    @property
    def display(self):
        return self.path if self.kind == "content" else f"{self.path}#{self.lock_key}"


def anchor(item, role):
    item = {"path": item} if isinstance(item, str) else item
    if not isinstance(item, dict) or set(item) - {"path", "region", "keys", "topology", "depth"}:
        raise error("evidence 项含未知键或不是路径声明")
    raw = item.get("path")
    if not isinstance(raw, str) or not raw.strip() or "\0" in raw:
        raise error("evidence.path 需要非空路径")
    path = posixpath.normpath(raw.strip())
    if path.startswith(("/", "../")) or path == "..":
        raise error(f"仓库外路径：{raw}", "outside_repo")
    kinds = item.keys() & {"region", "keys", "topology"}
    if len(kinds) > 1:
        raise error("region、keys、topology 必须互斥")
    kind = next(iter(kinds), "content")
    spec = item.get(kind, "")
    depth = item.get("depth")
    if "depth" in item and (kind != "topology" or spec not in ("dirs", "files") or type(depth) != int or depth < 1):
        raise error("仅目录拓扑接受正整数 depth")
    if kind == "region" and not (isinstance(spec, str) and re.fullmatch(REGION, spec)):
        raise error("region 标识无效")
    if kind == "keys":
        if (not isinstance(spec, list) or not spec or any(not isinstance(p, str) or not p.startswith("/")
                or re.search(r"~(?![01])", p) for p in spec) or len(set(spec)) != len(spec)):
            raise error("keys 需要不重复的非根 JSON Pointer")
        spec = tuple(sorted(spec))
    if kind == "topology":
        if not isinstance(role, str) or role not in ROLES:
            raise error("topology 仅限架构与边界事实页", "anchor_role")
        if spec not in ("modules", "dirs", "files") or spec == "modules" and path != ".mdf/modules.yaml":
            raise error("topology 投影或目标无效")
        reserved = (".mdf", "docs/bugs", "docs/proposals", "changes")
        if spec != "modules" and (path == "." or ".mdf" in PurePosixPath(path).parts
                                  or any(path == p or path.startswith(p + "/") or p.startswith(path + "/") for p in reserved)):
            raise error("目录拓扑不能包含 .mdf 或记录目录")
    return EvidenceAnchor(path, kind, spec, depth)


def document_role(name):
    parts = PurePosixPath(name).parts
    if len(parts) >= 3:
        if parts[:2] == ("docs", "system"):
            return SYSTEM_DOC_TYPES.get(parts[2])
        if parts[:2] == ("docs", "user-guide"):
            return USER_GUIDE_DOC_TYPE
    return None


def declarations(metadata, document=None):
    raw = metadata.get("evidence")
    if not isinstance(raw, list) or not raw:
        raise error("evidence 需要非空列表")
    items = [anchor(item, metadata.get("doc_type")) for item in raw]
    if document and any(a.kind == "topology" for a in items) and document_role(document) != metadata.get("doc_type"):
        raise error("topology 的页面路径与架构角色不符", "anchor_role")
    if len(set(items)) != len(items):
        raise error("事实页重复声明相同锚点")
    return items


def from_key(path, key):
    kind, _, spec = key.partition(":")
    item = {"path": path}
    if kind != "content":
        if kind == "keys":
            try:
                spec = json.loads(spec)
            except ValueError as exc:
                raise error("keys 规范键无效") from exc
        if kind == "topology" and ":" in spec:
            spec, depth = spec.split(":", 1)
            if not re.fullmatch("[1-9][0-9]*", depth):
                raise error("depth 无效")
            item["depth"] = int(depth)
        item[kind] = spec
    result = anchor(item, "system-architecture")
    if result.lock_key != key:
        raise error("非规范锚点键")
    return result


def region_value(text, name):
    lines = text.replace("\r\n", "\n").split("\n")
    markers = [(i, m[1]) for i, line in enumerate(lines) if (m := MARKER.fullmatch(line)) and m[2] == name]
    if not markers:
        raise error(f"region 标记不存在：{name}", "anchor_missing")
    if [kind for _, kind in markers] != ["start", "end"]:
        raise error(f"region 标记不成对：{name}")
    body = "".join(line + "\n" for line in lines[markers[0][0] + 1:markers[1][0]])
    if not body.strip():
        raise error(f"region 为空：{name}")
    return digest("region", name + "\0" + body)


def strict_yaml(text):
    """在 subset parser 之前拒绝不能无损表示的标量与重复映射键。"""
    def reject():
        raise ValueError("超出 MDF YAML 子集，请改用 JSON/TOML 或 region")

    def scalar(value, *, in_flow=False):
        if not value:
            return
        if value[0] == '"':
            json.loads(value)
            return
        if value[0] == "'":
            if not re.fullmatch("'[^']*'", value):
                reject()
            return
        if value[0] == "[":
            if in_flow or not value.endswith("]"):
                reject()
            inside = value[1:-1].strip()
            for part in split_flow_items(inside) if inside else ():
                if not part.strip():
                    reject()
                scalar(part.strip(), in_flow=True)
        elif (value[0] in "|>&*!{%@\x60" or value.startswith(("? ", "- ")) or ": " in value
              or value.lower() in {"yes", "no", "on", "off"}):
            reject()

    scopes = {}
    cleaned = []
    levels = []
    allow_child = True
    for raw in text.splitlines():
        line = strip_inline_comment(raw.strip())
        if not line or line.startswith("#"):
            continue
        indent = len(raw) - len(raw.lstrip())
        if "\t" in raw[:indent] or line in {"---", "..."} or line.startswith(("--- ", "... ", "? ", "%")):
            reject()
        if levels and indent > levels[-1] and not allow_child:
            reject()
        if levels and indent < levels[-1] and indent not in levels:
            reject()
        levels = [level for level in levels if level < indent] + [indent]
        allow_child = False
        cleaned.append(" " * indent + line)
        scopes = {level: keys for level, keys in scopes.items() if level <= indent}
        if line.startswith("- "):
            line = line[2:].strip()
            if not re.match(r"^[A-Za-z_][A-Za-z0-9_-]*\s*:", line):
                scalar(line)
                continue
            # subset parser 只为列表项本身建立 mapping，不能给其空首键建立子树。
            if not line.partition(":")[2].strip():
                reject()
            indent += 2
            levels.append(indent)
        key, separator, value = line.partition(":")
        key = key.strip()
        if not separator or not key or key[0] in "\"'?{[&*!%@" or key in scopes.setdefault(indent, set()):
            reject()
        scopes[indent].add(key)
        allow_child = not value.strip()
        scalar(value.strip())
    return parse_yaml("\n".join(cleaned))


def encode_value(value):
    for typ in (datetime.datetime, datetime.date, datetime.time):
        if isinstance(value, typ):
            return {"$toml_" + typ.__name__: value.isoformat()}
    if isinstance(value, dict):
        return {("$" + k if k.startswith("$") else k): encode_value(v) for k, v in value.items()}
    if isinstance(value, list):
        return [encode_value(item) for item in value]
    return value


def structured(text, suffix):
    def nonfinite(value):
        raise ValueError(value)
    def finite(value):
        parsed = float(value)
        if not math.isfinite(parsed):
            raise ValueError(value)
        return parsed

    try:
        if suffix == ".json":
            return json.loads(text, parse_constant=nonfinite, parse_float=finite)
        if suffix in {".yaml", ".yml"}:
            return strict_yaml(text)
        if suffix == ".toml" and tomllib:
            return tomllib.loads(text)
        raise ValueError("格式或 Python 版本不支持")
    except (ValueError, MDFError, RecursionError) as exc:
        raise error(f"无法提取 keys，请使用 JSON/TOML 或 region：{exc}", "anchor_unsupported") from exc


def keys_value(data, pointers):
    projection = {}
    for pointer in pointers:
        node = data
        for part in pointer[1:].split("/"):
            key = part.replace("~1", "/").replace("~0", "~")
            if isinstance(node, dict) and key in node:
                node = node[key]
            elif isinstance(node, list) and re.fullmatch("0|[1-9][0-9]*", key) and len(key) <= len(str(len(node))) and int(key) < len(node):
                node = node[int(key)]
            else:
                raise error(f"pointer 不存在：{pointer}", "anchor_missing")
        projection[pointer] = encode_value(node)
    try:
        return digest("keys", canonical(projection))
    except (ValueError, UnicodeError, RecursionError) as exc:
        raise error("keys 无法规范编码", "anchor_unsupported") from exc
