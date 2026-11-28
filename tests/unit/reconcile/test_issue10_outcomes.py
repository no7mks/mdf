"""版本 outcome 复用 canonical 对象，区分 fixed 与 rejected closed。"""
import pytest

from support_reconcile import repository
from mdf_core.foundation.errors import MDFError
from mdf_core.reconciliation.evidence import require_object_outcomes


@pytest.mark.parametrize("field,status,version_key", [("proposals", "released", "released_in"),
                                                     ("fixed", "closed", "fixed_in"), ("closed", "rejected", None)])
@pytest.mark.parametrize("archived", [False, True])
def test_valid_terminal_outcome_and_archive(tmp_path, field, status, version_key, archived):
    repo = repository(tmp_path)
    proposal = field == "proposals"
    path = repo / ("docs/proposals/prp-0001-service-health.md" if proposal else "docs/bugs/bug-CD34-unreleased-timeout.md")
    text = path.read_text().replace("status: ready" if proposal else "status: open", f"status: {status}")
    text = text.replace(f"status: {status}", f"status: {status}\n{version_key}: 1.3.0" if version_key else f"status: {status}\nreject-reason: wont-fix")
    path.write_text(text)
    if archived:
        target = path.parent / "archive/1.3" / path.name
        target.parent.mkdir(parents=True)
        path.rename(target)
    require_object_outcomes(repo, {"version": "1.3.0", field: ["prp-0001" if proposal else "bug-CD34"]})


@pytest.mark.parametrize("field", ["proposals", "fixed", "closed"])
def test_wrong_version_or_duplicate_never_passes(tmp_path, field):
    repo = repository(tmp_path)
    proposal = field == "proposals"
    path = repo / ("docs/proposals/prp-0001-service-health.md" if proposal else "docs/bugs/bug-CD34-unreleased-timeout.md")
    replacement = "status: released\nreleased_in: 1.2.0" if proposal else (
        "status: closed\nfixed_in: 1.2.0" if field == "fixed" else "status: rejected\nreject-reason: duplicate")
    path.write_text(path.read_text().replace("status: ready" if proposal else "status: open", replacement))
    with pytest.raises(MDFError):
        require_object_outcomes(repo, {"version": "1.3.0", field: ["prp-0001" if proposal else "bug-CD34"]})
