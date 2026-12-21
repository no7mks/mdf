"""#74 逐端多重集和校准公式。"""
import json
from pathlib import Path
from subprocess import CompletedProcess

import pytest


@pytest.fixture
def results(monkeypatch):
    monkeypatch.syspath_prepend(str(Path(__file__).resolve().parents[3] / "internal"))
    import strict_results
    return strict_results


def test_compare_keeps_missing_paths_warnings_and_duplicate_deltas(tmp_path, results):
    def read(paths):
        findings = [dict(id=f"MDF-{i:04d}", code="check", message="保留空格 ", severity="warning", **path) for i, path in enumerate(paths, 1)]
        data = dict(ok=True, operation="validate", level="strict", repo=str(tmp_path.resolve()), finding_count=len(findings), findings=findings)
        return results.parse(tmp_path, CompletedProcess([], 0, json.dumps(data)))

    base = read([{}, {"path": "old"}])
    target = read([{"path": "old"}, {}, {}])
    assert target - base == {("check", None, "保留空格 ", "warning"): 1}
    assert target != read([{}, {}])
    with pytest.raises(AssertionError):
        read([{"path": ""}])


def test_calibration_uses_pair_noise_and_second_largest(results):
    def rows(x, y):
        return [[dict(wall=a, total=8, individual=5), dict(wall=b, total=8, individual=5)] for a, b in zip(x, y)]

    steady = [1.0] * 20
    samples = rows(steady, steady)
    frozen = results.evaluate(samples, True)
    assert not frozen["failures"] and frozen["wall"]["median"]["epsilon"] == 0.05
    pairs = rows([1.0] * 18 + [1.2, 3.0], [1.2, 3.0] + [1.0] * 18)
    unstable = results.evaluate(pairs, False)
    assert unstable["wall"]["p95"]["x"] == 1.2
    assert unstable["failures"] == ["noise-p95"]
    assert results.evaluate(rows(steady, [0.5] * 20), True, frozen)["failures"] == ["individual", "total"]
    assert results.evaluate(rows([1.2] * 20, steady), False, frozen)["failures"] == ["drift-median", "drift-p95"]
    assert not results.evaluate(rows(steady, [1.09] * 20), False, frozen)["failures"]
