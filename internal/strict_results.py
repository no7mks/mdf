"""#74 全量结果比较与每格统计。"""
import json
import statistics
from collections import Counter

from strict_fixture import DOCS, TARGETS


def parse(repo, run):
    data = json.loads(run.stdout)
    assert data.keys() == {"ok", "operation", "level", "repo", "finding_count", "findings"}
    assert data["operation"] == "validate" and data["level"] == "strict" and data["repo"] == str(repo.resolve())
    items = data["findings"]
    assert isinstance(items, list) and type(data["finding_count"]) is int and data["finding_count"] == len(items)
    findings = Counter()
    for i, f in enumerate(items, 1):
        assert set(f) - {"path"} == {"id", "code", "message", "severity"}
        assert f["id"] == f"MDF-{i:04d}" and f["severity"] in ("error", "warning")
        assert all(isinstance(v, str) for v in f.values()) and f.get("path", True)
        findings[f["code"], f.get("path"), f["message"], f["severity"]] += 1
    ok = all(key[-1] != "error" for key in findings)
    assert data["ok"] is ok and run.returncode == (0 if ok else 2)
    return findings


def expected(name):
    if name == "long":
        pairs = zip(DOCS, TARGETS)
    elif name == "shared":
        pairs = ((f"docs/system/interfaces/entry-{i}.md", f"src/group/{(i + n * 67) % 400}") for i in range(350) for n in range(6))
    else:
        pairs = ()
    return Counter(("evidence.stale", doc, f"Evidence requires revalidation: {path}", "error") for doc, path in pairs)


def summarize(rows):
    """按执行顺序传入 A/C 三对样本，每个指标按整轮取 median。"""
    assert len(rows) == 3
    result = {}
    for metric in ("wall", "individual", "total"):
        a, c = [statistics.median(pair[i][metric] for pair in rows) for i in range(2)]
        result[metric] = dict(A=a, C=c, reduction=a-c, relative=(a-c)/a if a else None)
    return result


# 仅供复核已留存的旧校准报告。新采集不运行校准，也不调用以下判据。
def stats(rows, metric):
    x, y = [[pair[i][metric] for pair in rows] for i in range(2)]
    assert len(rows) == 20
    delta = [a - b for a, b in zip(x, y)]
    result = dict(paired=statistics.median(delta), wins=sum(d > 0 for d in delta) / len(delta))
    for label, q in (("median", statistics.median), ("p95", lambda a: sorted(a)[18])):
        left, right = q(x), q(y)
        noise = max(q([abs(d) for d in delta]), abs(left - right))
        result[label] = dict(x=left, y=right, delta=left-right, relative=(left-right)/left if left else None, noise=noise)
    return result


def evaluate(rows, long, frozen=None):
    result = {key: stats(rows, key) for key in ("wall", "individual", "total")}
    failures = []
    for label in ("median", "p95"):
        value = result["wall"][label]
        if frozen is None:
            value["upper"] = max(0.05, 0.10 * min(value["x"], value["y"]))
            if value["noise"] > value["upper"]:
                failures.append("noise-" + label)
            else:
                value["epsilon"] = max(0.05, value["noise"])
            continue
        baseline = frozen["wall"][label]
        a, c = value["x"], value["y"]
        low, high = sorted((baseline["x"], baseline["y"]))
        if max(low - a, a - high) > baseline["upper"]:
            failures.append("drift-" + label)
        if long:
            epsilon = baseline["epsilon"]
            if label == "median" and min(a-c, result["wall"]["paired"]) <= epsilon:
                failures.append("wall-median")
            if label == "p95" and c > a + epsilon:
                failures.append("wall-p95")
        else:
            value["floor_relative"] = 0.05 / a
            if c > max(1.10 * a, a + 0.05):
                failures.append("budget-" + label)
    if long and frozen:
        for key in ("individual", "total"):
            if min(result[key]["median"]["delta"], result[key]["paired"]) <= frozen[key]["median"]["noise"]:
                failures.append(key)
    return dict(**result, failures=failures)
