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
    page = work / "changes/1.3.0/release-notes.html"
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
    assert not (work / "changes/1.3.0/release-notes.html").exists()
    assert git(work, "status", "--porcelain").stdout == ""
    assert git(work, "rev-parse", "HEAD").stdout.strip() == head


def test_existing_tag_is_not_rewritten(python_exe, tmp_path, monkeypatch):
    _, _, work, _ = prepared_release(python_exe, tmp_path, monkeypatch)
    git(work, "tag", "v1.3.0")
    head = git(work, "rev-parse", "HEAD").stdout.strip()
    payload(mdf(python_exe, "consolidate", "--repo", str(work), "--incremental"))
    assert not (work / "changes/1.3.0/release-notes.html").exists()
    assert git(work, "rev-parse", "HEAD").stdout.strip() == head


def test_hotfix_renders_only_when_material_exists(python_exe, tmp_path):
    _, _, work, change = prepare_hotfix(python_exe, tmp_path)
    consolidate_hotfix(python_exe, work, change)
    page = work / "changes/1.2.1/release-notes.html"
    payload(mdf(python_exe, "consolidate", "--repo", str(work), "--incremental"))
    assert not page.exists()
    material = {
        "project": "示例项目", "audience": "运维", "title": "维护线修复", "subtitle": "超时",
        "summary": "覆盖本版条目。",
        "groups": [{"id": "release", "label": "修复", "cards": [{
            "title": "超时", "analogy": "像排队过久。", "before": "会超时。", "after": "按时返回。",
            "tip": "观察夜间任务。", "hot": False, "entries": ["Fixed#1"],
        }]}],
    }
    (work / "changes/1.2.1/release-notes.json").write_text(
        json.dumps(material, ensure_ascii=False, indent=2) + "\n", encoding="utf-8")
    commit(work)
    accept(python_exe, work)
    payload(mdf(python_exe, "consolidate", "--repo", str(work), "--incremental"))
    assert "修复维护线超时" in page.read_text(encoding="utf-8")
    assert 'data-entry="Fixed#1"' in page.read_text(encoding="utf-8")
