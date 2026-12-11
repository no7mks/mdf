"""release 锁定轮用已提交材料生成版本说明页。"""
import json

from mdf_test_support import *  # noqa: F403
from support_delivery import commit
from support_github_flow import error_of
from support_release_flow import prepared_release
from test_support_consolidate import consolidate_hotfix, prepare_hotfix


def accept(python_exe, work):
    sync = payload(mdf(python_exe, "catch-up", "--repo", str(work)))
    payload(mdf(python_exe, "catch-up", "--repo", str(work), "--complete",
                "--reviewed-head", sync["head"], "--summary", "材料变更已验收"))


def test_lock_round_renders_release_notes_from_the_template(python_exe, tmp_path, monkeypatch):
    _, _, work, _ = prepared_release(python_exe, tmp_path, monkeypatch)
    page = work / "changes/1.3.0/release-notes-1.3.0.html"
    assert (work / "changes/1.3.0/release-notes.json").is_file()
    assert not page.exists()
    payload(mdf(python_exe, "consolidate", "--repo", str(work), "--incremental"))
    text = page.read_text(encoding="utf-8")
    assert "交付可验证的服务健康能力" in text
    assert 'data-category="release"' in text
    assert "tech-drawer" in text
    assert "{{MDF_" not in text
    head = git(work, "rev-parse", "HEAD").stdout.strip()
    payload(mdf(python_exe, "consolidate", "--repo", str(work), "--incremental"))
    assert git(work, "rev-parse", "HEAD").stdout.strip() == head
    assert page.read_text(encoding="utf-8") == text


@pytest.mark.parametrize("mutate", ["missing", "invalid"])
def test_lock_round_keeps_the_tree_clean_when_material_is_unusable(python_exe, tmp_path, monkeypatch, mutate):
    _, _, work, _ = prepared_release(python_exe, tmp_path, monkeypatch)
    path = work / "changes/1.3.0/release-notes.json"
    if mutate == "missing":
        path.unlink()
    else:
        path.write_text("[]\n", encoding="utf-8")
    commit(work)
    accept(python_exe, work)
    head = git(work, "rev-parse", "HEAD").stdout.strip()
    failed = error_of(mdf(python_exe, "consolidate", "--repo", str(work), "--incremental"))
    assert failed["error"] == ("release_notes_required" if mutate == "missing" else "release_notes_invalid")
    assert not (work / "changes/1.3.0/release-notes-1.3.0.html").exists()
    assert git(work, "status", "--porcelain").stdout == ""
    assert git(work, "rev-parse", "HEAD").stdout.strip() == head


def test_existing_tag_is_not_rewritten(python_exe, tmp_path, monkeypatch):
    _, _, work, _ = prepared_release(python_exe, tmp_path, monkeypatch)
    git(work, "tag", "v1.3.0")
    head = git(work, "rev-parse", "HEAD").stdout.strip()
    payload(mdf(python_exe, "consolidate", "--repo", str(work), "--incremental"))
    assert not (work / "changes/1.3.0/release-notes-1.3.0.html").exists()
    assert git(work, "rev-parse", "HEAD").stdout.strip() == head


def test_hotfix_renders_two_notes_then_uses_business_material(python_exe, tmp_path):
    _, _, work, change = prepare_hotfix(python_exe, tmp_path)
    change["release_notes"]["Fixed"].append("修复重复通知")
    consolidate_hotfix(python_exe, work, change)
    page = work / "changes/1.2.1/release-notes-1.2.1.html"
    text = page.read_text(encoding="utf-8")
    assert "修复维护线超时" in text and "修复重复通知" in text
    assert 'data-entry="Fixed#2"' in text and "类比：" not in text
    assert 'href="#prerequisites"' not in text and 'href="#excluded"' not in text
    assert "已完成 0 / 0 项" in text
    assert not page.with_name("release-notes.json").exists()
    payload(mdf(python_exe, "consolidate", "--repo", str(work), "--incremental"))
    assert page.read_text(encoding="utf-8") == text
    material = {
        "project": "示例项目", "audience": "运维", "title": "维护线修复", "subtitle": "超时",
        "summary": "覆盖本版条目。",
        "prerequisites": [{"label": "时间窗口", "detail": "夜间流量低于阈值"}],
        "excluded": [{"title": "旧告警", "reason": "由值班人员处理"}],
        "checklist": [{"title": "检查通知", "priority": "P1", "steps": "触发一次超时", "expect": "仅收到一条通知"}],
        "groups": [{"id": "release", "label": "修复", "cards": [{
            "title": "超时", "analogy": "像排队过久。", "before": "会超时。", "after": "按时返回。",
            "tip": "观察夜间任务。", "hot": False, "entries": ["Fixed#1", "Fixed#2"],
        }]}],
    }
    (work / "changes/1.2.1/release-notes.json").write_text(
        json.dumps(material, ensure_ascii=False, indent=2) + "\n", encoding="utf-8")
    commit(work)
    accept(python_exe, work)
    payload(mdf(python_exe, "consolidate", "--repo", str(work), "--incremental"))
    text = page.read_text(encoding="utf-8")
    assert "修复维护线超时" in text and 'data-entry="Fixed#1"' in text and "观察夜间任务。" in text
    assert 'href="#prerequisites"' in text and "夜间流量低于阈值" in text
    assert 'href="#excluded"' in text and "由值班人员处理" in text
    assert 'data-qa-id="QA-01" data-priority="P1"' in text and "仅收到一条通知" in text
    assert "{{MDF_" not in text
