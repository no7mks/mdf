"""锚点语法、纯值指纹和 lock 字段的可复算向量。"""
import hashlib
import json

import pytest

from mdf_core.execution.modules import match
from mdf_core.foundation.errors import MDFError
from mdf_core.foundation.globutil import glob
from mdf_core.inspection import evidence_anchors as anchors
from mdf_core.inspection.evidence_anchors import anchor, declarations, from_key, keys_value, region_value, structured
from mdf_core.inspection.evidence_lock import HEADER, parse


@pytest.mark.parametrize("value", [
    {}, [], [""], [{"path": 2}], [{"path": "a", "keys": []}], [{"path": "a", "keys": [""]}],
    [{"path": "a", "region": "ID"}], [{"path": "a", "keys": ["/a", "/a"]}], [{"path": "a", "keys": ["/a~2b"]}],
    [{"path": "a", "region": "id", "keys": ["/a"]}], [{"path": "a", "unknown": True}], [{"path": "a", "depth": 1}],
    [{"path": "a", "topology": "files", "depth": True}], [{"path": "a", "topology": "modules"}], ["a", "./a"],
])
def test_invalid_declarations(value):
    with pytest.raises(MDFError) as problem:
        declarations({"doc_type": "system-architecture", "evidence": value})
    assert problem.value.code == "evidence.invalid_anchor"


@pytest.mark.parametrize("text", ["a: |\n  body", "a: >\n  body", "a: &x 1", "a: *x", "a: !date today", "a: {x: 1}",
                                  "a: [{x: 1}]", "a: YES", "a: no", "a: On", "a: oFF", "a: %value", "a: @x", "a: \x60x",
                                  "---\na: 1", "a: 1\n...", "a:\n\tb: 1", "a: 1\na: 2", "a:\n  b: 1\n  b: 2",
                                  "? key: value", "a: [one, [two, three]]", "a:\n  - ? key",
                                  r'a: "bad\q"', 'a: "first" "second"', "a: 1\n  a: 2",
                                  "items:\n  - name: x\n    name: y"])
def test_yaml_rejects_ambiguous_input(text):
    with pytest.raises(MDFError) as problem:
        structured(text, ".yaml")
    assert problem.value.code == "evidence.anchor_unsupported"


def test_yaml_preserves_quoted_values_and_separate_mapping_scopes():
    text = '''a: "*alias"
b: '{a: 1}'
c: "yes"
items:
  - name: x
    labels: ["*x", "{x: 1}", "on"]
  - name: y
    labels: []
'''
    assert structured(text, ".yaml") == {"a": "*alias", "b": "{a: 1}", "c": "yes",
                                         "items": [{"name": "x", "labels": ["*x", "{x: 1}", "on"]}, {"name": "y", "labels": []}]}


def test_pointers_and_temporal_tags():
    pointers = ["/arr/0", "/a~0b/~1"]
    a = anchor({"path": "f", "keys": pointers}, None)
    assert from_key("f", a.lock_key) == a
    assert a.lock_key == 'keys:["/arr/0","/a~0b/~1"]'
    values = {"a~b": {"/": None}, "arr": ["x"]}
    keys_value(values, pointers)
    for invalid in ("/arr/00", "/missing", "/arr/-"):
        with pytest.raises(MDFError) as problem:
            keys_value(values, [invalid])
        assert problem.value.code == "evidence.anchor_missing"
    for literal, tag in (("2026-01-02", "date"), ("03:04:05", "time"), ("2026-01-02T03:04:05", "datetime")):
        tagged = '{"$toml_' + tag + '":"' + literal + '"}'
        def expected(label):
            return "sha256:" + hashlib.sha256(('mdf-evidence-keys-v1\0{"/d":' + label + "}").encode()).hexdigest()
        assert keys_value(structured("d = " + literal, ".toml"), ["/d"]) == expected(tagged)
        assert keys_value({"d": json.loads(tagged)}, ["/d"]) == expected(tagged.replace("$", "$$"))


@pytest.mark.parametrize("text,suffix", [('{"x": NaN}', ".json"), ('{"x": Infinity}', ".json"), ("x=1", ".toml")])
def test_unsupported_structured_formats(monkeypatch, text, suffix):
    monkeypatch.setattr(anchors, "tomllib", None)
    with pytest.raises(MDFError) as problem:
        structured(text, suffix)
    assert problem.value.code == "evidence.anchor_unsupported"


def test_comment_markers_are_entire_lines_and_language_independent():
    text = '"""\r\n// mdf:contract:start x\r\nbody\r\n<!-- mdf:contract:end x -->\r\n"""'
    expected = "sha256:" + hashlib.sha256(b"mdf-evidence-region-v1\0x\0body\n").hexdigest()
    assert region_value(text, "x") == expected
    for broken, code in [('s = "# mdf:contract:start x"', "anchor_missing"), (text + "\n" + text, "invalid_anchor"),
                         (text.replace("body\r\n", ""), "invalid_anchor"), (text.replace(":end", ":start"), "invalid_anchor")]:
        with pytest.raises(MDFError) as problem:
            region_value(broken, "x")
        assert problem.value.code == "evidence." + code


def test_contract_globs_have_no_basename_fallback():
    assert match("nested/a.proto", "*.proto")
    assert not glob("nested/a.proto", "*.proto")
    for path in ("a.proto", "nested/a.proto", "nested/inner/a.proto"):
        assert glob(path, "**/*.proto")
    assert glob("api/v1/defs/x", "api/**/defs/*")


def test_five_field_contract_and_canonical_anchor_key():
    row = dict(document="docs/system/interfaces/api.md", evidence="src/a", document_oid="a" * 40, evidence_oid="b" * 40)
    def decode(row):
        return parse((json.dumps(HEADER) + "\n" + json.dumps(row)).encode())
    with pytest.raises(MDFError, match="重新复核生成"):
        decode(row)
    row.pop("evidence_oid")
    row.update(anchor="region:x", fingerprint="sha256:" + "c" * 64)
    assert len(decode(row)) == 1
    for changes in ({"anchor": "keys:[ ]"}, {"fingerprint": "d" * 40}, {"anchor": "topology:files:01"}, {"anchor": "content"}):
        with pytest.raises(MDFError):
            decode({**row, **changes})


def test_keys_keep_mapping_below_inline_comment():
    before = structured("auth: # configuration\n  ttl: 1", ".yaml")
    after = structured("auth: # configuration\n  ttl: 2", ".yaml")
    assert before == {"auth": {"ttl": 1}}
    assert keys_value(before, ["/auth"]) != keys_value(after, ["/auth"])


@pytest.mark.parametrize("text", ["items:\n  - a: # comment\n    b: 1", "items:\n  - a:\n      x: 1"])
def test_reject_nested_or_empty_first_key_of_list_mapping(text):
    with pytest.raises(MDFError) as problem:
        structured(text, ".yaml")
    assert problem.value.code == "evidence.anchor_unsupported"
