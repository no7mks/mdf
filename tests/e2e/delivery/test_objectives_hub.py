"""Hub 的签收读取实际角色提交，修订后由 owner 确认设计。"""
from pathlib import Path

import pytest

from mdf_core.lifecycle.delivery_state import fingerprints, locate
from mdf_test_support import git, mdf, official_objectives, payload
from support_delivery import commit
from support_hub import auth, delivery, hub, ids, invoke, report, route, sha


@pytest.mark.parametrize("role,kind", [("qa", "write-tests"), ("dev", "implement")])
@pytest.mark.parametrize("case", ["official", "star", "similar", "example", "open", "duplicate", "parallel"])
def test_only_single_slot_requires_exact_committed_step(tmp_path, monkeypatch, role, kind, case):
    count = 2 if case == "parallel" else 1
    owner, root = delivery(tmp_path, devs=count if role == "dev" else 1, flags=("--qa", str(count if role == "qa" else 1)))
    path = root / "objectives.md"
    text = official_objectives(tmp_path, "feature").read_text().replace("- [ ] design", "- [x] design")
    original = next(line for line in text.splitlines() if line.startswith("- [ ] " + kind))
    candidate = {
        "star": "* [ ] " + kind + " （说明）",
        "similar": "- [ ] " + kind + ("/foo" if role == "qa" else " extra"),
        "example": "```md\n- [ ] " + kind + "\n```",
        "duplicate": original + "\n* [ ] " + kind,
    }.get(case, original)
    path.write_text(text.replace(original, candidate))
    (root / "gates/design.json").unlink()
    commit(owner)
    task = route(owner, "--no-external", kind=kind, slot=role + ("-1" if count == 2 else ""))
    target = Path(task["local"]["target"])
    merge = hub(target, "prepare", *auth(task))
    git(target, "merge", "--no-ff", "-m", "chore: 合入共同设计", merge["merge"])
    hub(target, "prepared", *auth(task))
    output = target / path.relative_to(owner)
    if case not in ("open", "parallel"):
        output.write_text(output.read_text().replace(candidate, candidate.replace("[ ]", "[X]", 1)))
    (target / "artifact.txt").write_text("本路产出\n")
    commit(target)
    assert report(target, task, monkeypatch, output=sha(owner)).returncode
    payload(report(target, task, monkeypatch, output=sha(target)))
    if case == "open":
        path.write_text(path.read_text().replace(original, original.replace("[ ]", "[x]")))
        commit(owner)
    if case in ("official", "star", "parallel"):
        assert hub(owner, "release", *ids(task))["outcome"] == "accepted"
    else:
        failed = invoke(owner, "release", *ids(task))
        expected = "invalid_objectives" if case == "duplicate" else "missing_objectives"
        assert failed.returncode and expected in failed.stderr, failed
        assert hub(owner, "status")["active"][task["task_id"]]["status"] == "done_pending_accept"


def test_baseline_revision_has_one_review_then_owner_reticks(python_exe, tmp_path, monkeypatch):
    owner, root = delivery(tmp_path)
    path = root / "objectives.md"
    text = path.read_text().replace("- [x] design", "* [X] design （仅主 Agent）")
    path.write_text(text)
    commit(owner)
    task = route(owner, kind="baseline", slot="baseline", confirmed_design="修订方案")
    (root / "design.md").write_text("# 已确认设计\n\n修订方案\n")
    path.write_text(text.replace("[X]", "[ ]"))
    commit(owner)
    tip = sha(owner)
    assert git(owner, "rev-parse", "HEAD^").stdout.strip() == task["design_commit"]
    payload(report(owner, task, monkeypatch, output=tip))
    assert hub(owner, "release", *ids(task))["outcome"] == "accepted"
    review = route(owner, kind="design-review", slot="design-review", confirmed_design="修订方案")
    assert review["design_commit"] == tip and review["write_set"] == []
    payload(report(owner, review, monkeypatch))
    assert hub(owner, "release", *ids(review))["outcome"] == "accepted"
    assert sha(owner) == tip and "* [ ] design" in path.read_text()
    path.write_text(text)
    commit(owner)
    assert payload(mdf(python_exe, "delivery", "route", "--repo", str(owner)))["result"]["next"] == "write-tests"


def test_fingerprint_ignores_all_marks_but_not_strategy_or_labels(python_exe, tmp_path):
    owner, root = delivery(tmp_path)
    path = root / "objectives.md"
    path.write_text("- [ ] 区外\n" + path.read_text().replace("- [x] design", "* [ ] design"))

    def design():
        _, data = locate(owner)
        return fingerprints(owner, root, data)["design"]

    first = design()
    opened = path.read_text()
    path.write_text(opened.replace("[ ]", "[X]"))
    assert design() == first
    path.write_text(opened.replace("区外", "新说明"))
    assert design() != first
    path.write_text(opened)
    payload(mdf(python_exe, "delivery", "roster", "--repo", str(owner), "--dev-strategy", "partition"))
    assert design() != first
    assert "stale_gate" in mdf(python_exe, "delivery", "check", "--repo", str(owner), "--stage", "design").stderr
