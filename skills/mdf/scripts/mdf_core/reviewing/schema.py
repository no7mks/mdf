"""报告 schema 使用的 JSON Schema 子集校验；仅依赖标准库。"""
import json
import re

from mdf_core.foundation.errors import MDFError

_PLAIN = re.compile(r"[A-Za-z_][A-Za-z0-9_]*")


def child(path, key):
    if isinstance(key, str) and _PLAIN.fullmatch(key):
        return f"{path}.{key}"
    return f"{path}[{json.dumps(key, ensure_ascii=False)}]"


def fail(path, message):
    raise MDFError(f"{path} {message}", code="invalid_review_report", details={"path": path})


def check(value, schema, root=None, path="$"):
    root = schema if root is None else root
    if "$ref" in schema:
        node = root
        for key in schema["$ref"].removeprefix("#/").split("/"):
            node = node[key]
        return check(value, node, root, path)
    kind = schema.get("type")
    if kind == ['integer', 'null']:
        if value is None:
            return
        kind = 'integer'
    valid = {"object": isinstance(value, dict), "array": isinstance(value, list),
             "string": isinstance(value, str), "integer": type(value) is int,
             "boolean": type(value) is bool}.get(kind, True)
    if not valid:
        fail(path, f"必须为 {kind}")
    if "enum" in schema and value not in schema["enum"]:
        fail(path, "不在允许值内")
    if kind == "integer" and (value < schema.get("minimum", value) or value > schema.get("maximum", value)):
        fail(path, "超出允许范围")
    if kind == "object":
        fields = schema.get("properties", {})
        missing = [key for key in schema.get("required", []) if key not in value]
        if missing:
            fail(child(path, missing[0]), "缺失")
        extra = [key for key in value if key not in fields] if schema.get("additionalProperties") is False else []
        if extra:
            fail(child(path, extra[0]), "为额外字段")
        for key, item in value.items():
            if key in fields:
                check(item, fields[key], root, child(path, key))
    if kind == "array":
        for index, item in enumerate(value):
            check(item, schema["items"], root, f"{path}[{index}]")
