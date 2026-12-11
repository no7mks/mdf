"""版本说明页只由固定模板填充，并覆盖本版 CHANGELOG。"""
from mdf_test_support import *  # noqa: F403


EXCERPT = """## [1.2.1] - 2026-07-30

### Added

- **导出**：支持导出 <报表> & 图表 [pr#12](<https://example.invalid/pull/12>)
  - ⚠️ **升级注意**：先停止写入

### Fixed

- **[运维] 窗口**：夜间发布
"""


def material():
    return {
        "project": "示例",
        "audience": "业务",
        "title": "本版说明",
        "subtitle": "给业务读者",
        "summary": "覆盖全部条目。",
        "groups": [{
            "id": "release",
            "label": "变更",
            "cards": [
                {
                    "title": "导出",
                    "analogy": "像打印清单",
                    "before": "不能导出",
                    "after": "可以导出",
                    "tip": "先停写",
                    "hot": True,
                    "entries": ["Added#1"],
                },
                {
                    "title": "窗口",
                    "analogy": "像夜间施工",
                    "before": "白天发布",
                    "after": "夜间发布",
                    "tip": "避开业务高峰",
                    "hot": False,
                    "entries": ["Fixed#1"],
                },
            ],
        }],
        "prerequisites": [{"label": "账号 <A>", "detail": "启用 A & B"}],
        "excluded": [{"title": "任务 <C>", "reason": "依赖 D & E"}],
        "checklist": [
            {"title": "核对导出 <结果>", "priority": priority, "steps": "选择 A & B", "expect": '显示 "完成"'}
            for priority in ("P0", "P1", "P2")
        ],
        "glossary": [{"term": "导出", "definition": "把结果存成文件"}],
    }


def page(data=None, excerpt=EXCERPT):
    load_core_module()
    from mdf_core.documents.release_notes import render_release_page
    return render_release_page(material() if data is None else data, excerpt, version="1.2.1", date="2026-07-30", previous="1.2.0")


def test_page_covers_entries_and_escapes_text():
    html = page()
    assert html == page()
    assert "{{MDF_" not in html
    assert 'data-category="release"' in html
    assert 'data-hot="true"' in html
    assert 'data-hot="false"' in html
    assert 'data-infra="false"' in html
    assert 'data-infra="true"' in html
    assert "data-search=" in html
    assert 'data-entry="Added#1"' in html
    assert 'data-entry="Fixed#1"' in html
    assert "支持导出 &lt;报表&gt; &amp; 图表" in html
    assert "<报表>" not in html
    assert 'href="https://example.invalid/pull/12"' in html
    assert "pr#12" in html
    assert "class=\"tech-drawer\"" in html
    assert "覆盖全部 2 条原版更新" in html
    assert "核对导出" in html
    assert "把结果存成文件" in html
    assert "<link" not in html
    assert "@import" not in html


@pytest.mark.parametrize(("field", "content"), [
    ("prerequisites", ["账号 &lt;A&gt;", "启用 A &amp; B"]),
    ("excluded", ["任务 &lt;C&gt;", "依赖 D &amp; E"]),
])
def test_optional_section_and_navigation_follow_material(field, content):
    data = material()
    present = page(data)
    section, link = f'id="{field}"', f'href="#{field}"'
    assert section in present and link in present
    assert all(text in present for text in content)
    for empty in ([], None):
        if empty is None:
            del data[field]
        else:
            data[field] = empty
        rendered = page(data)
        assert section not in rendered and link not in rendered
        other = "excluded" if field == "prerequisites" else "prerequisites"
        assert f'id="{other}"' in rendered and f'href="#{other}"' in rendered


def test_structured_checklist_renders_controls_and_escaped_fields():
    data = material()
    data["project"] = '''A" & \\ </script>'''
    rendered = page(data)
    assert rendered.split("<script>")[1] == page().split("<script>")[1]
    assert 'data-project="A&quot; &amp; \\ &lt;/script&gt;" data-version="1.2.1"' in rendered
    for index, badge in enumerate(("danger", "warn", "neutral")):
        assert f'data-qa-id="QA-0{index + 1}" data-priority="P{index}" data-status="pending"' in rendered
        assert f'class="badge badge-{badge}">P{index}</span>' in rendered
    for value in ("核对导出 &lt;结果&gt;", "选择 A &amp; B", "显示 &quot;完成&quot;",
                  ">待验</button>", ">通过</button>", ">不通过</button>", ">跳过</button>", 'class="qa-note"'):
        assert rendered.count(value) == 3
    assert "已完成 0 / 3 项 · 通过 0 · 不通过 0 · 跳过 0" in rendered
    data["checklist"] = []
    empty = page(data)
    assert "已完成 0 / 0 项" in empty and "<p>本版无</p>" in empty and 'class="qa-item"' not in empty


@pytest.mark.parametrize("marker", ['id="btn-theme"', 'id="btn-export-md"'])
def test_audit_requires_sidebar_actions(marker):
    load_core_module()
    from mdf_core.documents.release_notes import audit_page, parse_entries
    from mdf_core.foundation.errors import MDFError
    rendered = page()
    assert marker in rendered
    with pytest.raises(MDFError) as caught:
        audit_page(rendered.replace(marker, ""), parse_entries(EXCERPT))
    assert caught.value.code == "release_notes_audit" and marker in caught.value.details["problems"]


@pytest.mark.parametrize("field", ["prerequisites", "excluded", "checklist"])
@pytest.mark.parametrize("error", ["not_list", "string_item", "missing", "extra", "marker", "blank"])
def test_invalid_structured_material(field, error):
    load_core_module()
    from mdf_core.foundation.errors import MDFError
    data = material()
    row = data[field][0]
    key = next(iter(row))
    if error == "not_list":
        data[field] = row
    elif error == "string_item":
        data[field] = ["核对导出"]
    elif error == "missing":
        del row[key]
    elif error == "extra":
        row["unexpected"] = "多余字段"
    else:
        row[key] = "{{MDF_TITLE}}" if error == "marker" else " "
    with pytest.raises(MDFError) as caught:
        page(data)
    assert caught.value.code == "release_notes_invalid"
    assert any(field in message for message in caught.value.details["problems"])


@pytest.mark.parametrize("priority", ["P3", " P0 ", [], None])
def test_invalid_checklist_priority(priority):
    load_core_module()
    from mdf_core.foundation.errors import MDFError
    data = material()
    data["checklist"][0]["priority"] = priority
    with pytest.raises(MDFError) as caught:
        page(data)
    assert caught.value.code == "release_notes_invalid"


def test_missing_entry_is_rejected():
    load_core_module()
    from mdf_core.foundation.errors import MDFError
    data = {
        "project": "示例", "audience": "业务", "title": "标题", "subtitle": "副标题",
        "summary": "摘要",
        "groups": [{"id": "release", "label": "变更", "cards": [{
            "title": "只覆盖一条", "analogy": "类比", "before": "前", "after": "后",
            "tip": "提醒", "hot": False, "entries": ["Added#1"],
        }]}],
    }
    with pytest.raises(MDFError) as caught:
        page(data)
    assert caught.value.code == "release_notes_invalid"
    assert any("Fixed#1" in item for item in caught.value.details["problems"])


def test_tampered_external_asset_fails_audit():
    load_core_module()
    from mdf_core.documents.release_notes import audit_page, parse_entries
    from mdf_core.foundation.errors import MDFError
    html = page().replace("</head>", "<link rel=\"stylesheet\" href=\"https://cdn.example/a.css\"></head>", 1)
    with pytest.raises(MDFError) as caught:
        audit_page(html, parse_entries(EXCERPT))
    assert caught.value.code == "release_notes_audit"


@pytest.mark.parametrize("excerpt", [
    EXCERPT.replace("- **[运维]", "* **[运维]"),
    EXCERPT.replace("### Fixed", "### Other"),
    EXCERPT.replace("### Added\n\n", "### Added\n\n这段不属于条目。\n\n"),
])
def test_unrecognized_changelog_lines_are_rejected(excerpt):
    load_core_module()
    from mdf_core.foundation.errors import MDFError
    with pytest.raises(MDFError) as caught:
        page(excerpt=excerpt)
    assert caught.value.code == "release_notes_invalid"


def test_group_id_cannot_reuse_builtin_filters():
    load_core_module()
    from mdf_core.foundation.errors import MDFError
    data = {
        "project": "示例", "audience": "业务", "title": "标题", "subtitle": "副标题",
        "summary": "摘要",
        "groups": [{"id": "hot", "label": "重点分组", "cards": [
            {
                "title": "导出", "analogy": "类比", "before": "前", "after": "后",
                "tip": "提醒", "hot": True, "entries": ["Added#1"],
            },
            {
                "title": "窗口", "analogy": "类比", "before": "前", "after": "后",
                "tip": "提醒", "hot": False, "entries": ["Fixed#1"],
            },
        ]}],
    }
    with pytest.raises(MDFError) as caught:
        page(data)
    assert caught.value.code == "release_notes_invalid"
    assert any("hot" in item for item in caught.value.details["problems"])


def test_audit_rejects_coverage_and_text_drift():
    load_core_module()
    from mdf_core.documents.release_notes import audit_page, parse_entries
    from mdf_core.foundation.errors import MDFError
    html = page()
    entries = parse_entries(EXCERPT)
    drifted = [dict(entry) for entry in entries]
    drifted[0] = {**drifted[0], "text": drifted[0]["text"] + "丢失"}
    with pytest.raises(MDFError) as caught:
        audit_page(html, drifted)
    assert "entry-text" in caught.value.details["problems"]
    with pytest.raises(MDFError) as caught:
        audit_page(html, entries[:-1])
    assert "coverage" in caught.value.details["problems"]


def test_release_lock_requires_material_until_the_tag_exists(tmp_path):
    load_core_module()
    from mdf_core.documents.release_notes import prepare_release_notes
    from mdf_core.foundation.errors import MDFError
    repo = tmp_path / "repo"
    repo.mkdir()
    git(repo, "init")
    with pytest.raises(MDFError) as caught:
        prepare_release_notes(repo, "1.2.1", required=True)
    assert caught.value.code == "release_notes_required"
    (repo / "CHANGELOG.md").write_text("## [1.2.1] - 2026-07-30\n\n### Fixed\n", encoding="utf-8")
    with pytest.raises(MDFError) as caught:
        prepare_release_notes(repo, "1.2.1", required=False)
    assert caught.value.code == "empty_release_notes"
    git(repo, "commit", "--allow-empty", "-m", "init")
    git(repo, "tag", "v1.2.1")
    assert prepare_release_notes(repo, "1.2.1", required=True) is None
