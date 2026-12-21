"""独立单查 Git oracle 及 A 的预算回放。"""
import bisect
import json
import sys
from collections import Counter
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path

from strict_fixture import DOCS, FILES, TARGETS, environment, git, references


def qualify(out, name, revision):
    from mdf_core.execution.modules import load_modules
    from mdf_core.inspection.scan_context import RepoScanContext, dependencies
    from mdf_core.inspection.validate_evidence import frontmatter_evidence
    from mdf_core.workspace.git_history import path_commits

    repo = out / f"oracle-{name}"
    git(out, "clone", "--no-hardlinks", "--no-checkout", "long", str(repo))
    git(repo, "checkout", "-q", "--detach", revision)
    modules = load_modules(repo)
    assert all(modules.is_ignored(p) for p in TARGETS)
    scan = RepoScanContext(repo, include_ignored=True)
    refs = {scan.name(doc): frontmatter_evidence(scan.frontmatter(doc)[0]) for doc in scan.facts}
    names = set(refs)
    for doc in scan.facts:
        names.update(dependencies(scan.frontmatter(doc)[0]))
    assert all(refs[doc] == paths for doc, paths in references().items())
    assert len(set(FILES)) == 5300 and len(DOCS) == 350 and sum(map(len, references().values())) == 9500
    rows = git(repo, "--no-replace-objects", "rev-list", "--topo-order", "--parents", "HEAD").splitlines()
    depth = {row.split()[0]: i for i, row in enumerate(rows, 1)}

    def oracle(path):
        return path, git(repo, "--no-replace-objects", "--literal-pathspecs", "log", "-1", "--format=%H", "--", path)

    with ThreadPoolExecutor(4) as pool:
        last = dict(pool.map(oracle, sorted(names)))
    limits = [128, 256, 512, 1024, 2048]
    bands = Counter(bisect.bisect_left(limits, depth[last[p]]) for p in FILES)
    stats = dict(pages=len(refs), references=sum(map(len, refs.values())), paths=len(set().union(*refs.values())),
                 queries=len(names), steps=len(rows), bands=[bands[i] for i in range(6)], replay={},
                 original_same=sum(last[d] == last[p] for d in refs.keys() - set(DOCS) for p in refs[d]))
    for limit in limits:
        graph = {}
        found = path_commits(repo, names, limit=limit, graph=graph)
        assert all(last[k] == v for k, v in found.items())
        stats["replay"][limit] = dict(hits=len(found), pending=len(names) - len(found))
        if limit == 128:
            assert not {last[p] for d in DOCS for p in [d, *refs[d][:3]]}.intersection(graph)
    result = dict(stats=stats, last=last, depth=depth, refs=refs)
    (out / f"{name}-oracle.json").write_text(json.dumps(result, indent=2))
    print(name, stats, flush=True)
    assert all(bands[i] >= 53 * percent for i, percent in enumerate((4, 3, 4, 11, 42, 33)))
    assert {last[d] for d in DOCS}.isdisjoint(last[p] for p in FILES)
    assert all(sum(p in paths for paths in refs.values()) == 1 for p in TARGETS)


def verify_calls(out, name, probe):
    oracle = json.loads((out / f"{name}-oracle.json").read_text())
    last, depth = oracle["last"], oracle["depth"]
    logs = {args[-1] for args, _ in probe["launches"] if "log" in args}
    calls = Counter(tuple(args[-2:]) for args, _ in probe["launches"] if "--is-ancestor" in args)
    assert len(calls) >= 2354 and {p for p in FILES if depth[last[p]] > 128} <= logs
    assert Counter(map(tuple, probe["unchanged"])) == Counter((p, True) for p in FILES[640:990])
    rows = git(out / f"oracle-{name}", "--no-replace-objects", "rev-list", "--topo-order", "--parents", "HEAD")
    graph = {sha: parents for sha, *parents in (row.split() for row in rows.splitlines())}
    from mdf_core.workspace.git_history import known_ancestor
    classes = {"fresh": [], "locked": [], "diverged": [], "stale": []}
    special = ["fresh", "locked", "diverged"]
    samples = {key: set() for key in special}
    for doc, paths in references().items():
        for i, path in enumerate(paths):
            d, e = last[doc], last[path]
            if known_ancestor(graph, e, d):
                key = "fresh"
            elif known_ancestor(graph, d, e):
                key = "stale" if path in TARGETS else "locked"
            else:
                key = "diverged"
            classes[key].append((d, e))
            if i < 3:
                assert key == special[i] and (e, d) in calls
                assert key == "fresh" or (d, e) in calls
                samples[key].add((d, e))
    assert all(len(pairs) == 350 for pairs in samples.values())
    stats = {}
    for key, pairs in classes.items():
        starts = sum(calls[e, d] + calls[d, e] for d, e in set(pairs))
        stats[key] = dict(references=len(pairs), pairs=len(set(pairs)), launches=starts)
    assert sum(v["launches"] for v in stats.values()) == sum(calls.values())
    print(name, len(logs), len(calls), stats, flush=True)
    (out / f"{name}-classes.json").write_text(json.dumps(stats, indent=2))


if __name__ == "__main__":
    environment()
    output = Path(sys.argv[1]).resolve()
    sys.path.insert(0, str(output / "A1/skills/mdf/scripts"))
    revisions = json.loads((output / "inputs.json").read_text())["revisions"]
    assert set(git(output / "long", "diff", "--name-only", revisions["base"], revisions["long"]).splitlines()) == set(TARGETS)
    for key in ("long", "base"):
        qualify(output, key, revisions[key])
