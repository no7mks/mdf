"""#74 串行执行独立 strict，保留每端原始输出。见 docs/system/testing/strict-benchmark.md。"""
import argparse
import json
import os
import platform
import re
import shutil
import subprocess
import sys
import tarfile
import tempfile
from pathlib import Path
from time import perf_counter, time

from benchmark_check import CLI, ROOT, git
from strict_fixture import BASE, IGNORED, environment
from strict_results import evaluate, expected, parse

SCENARIOS = {"single": ["long"], "pair": ["base", "long"], "small": ["small"], "shared": ["shared"]}


def save(path, data):
    path.write_text(json.dumps(data, ensure_ascii=False, indent=2) + "\n")


def install(out, label, revision):
    core = out / label
    core.mkdir()
    with tempfile.TemporaryFile() as archive:
        subprocess.run(["git", "archive", revision, "skills/mdf/scripts"], cwd=ROOT, stdout=archive, check=True)
        archive.seek(0)
        with tarfile.open(fileobj=archive) as src:
            src.extractall(core, filter="data")
    subprocess.run([sys.executable, "-I", "-m", "compileall", "-q", str(core)], check=True)
    (core / "sha").write_text(revision)


def setup(out):
    subprocess.run([sys.executable, "-m", "venv", "--without-pip", str(out / "env")], check=True)
    site, = (out / "env/lib").glob("python*/site-packages")
    shutil.copyfile(Path(__file__).with_name("strict_probe.py"), site / "strict_probe.py")
    (site / "probe.pth").write_text("import strict_probe\n")
    for label in ("A1", "A2", "A"):
        install(out, label, BASE)


def checkout(out, repo, name, sha):
    start = perf_counter()
    new = not repo.exists()
    if new:
        git(out, "clone", "--no-hardlinks", "--no-checkout", "long" if name == "base" else name, str(repo))
        git(repo, "checkout", "-q", "--detach", sha)
    if name == "shared":
        for path in IGNORED:
            file = repo / ".mdf" / path
            file.parent.mkdir(exist_ok=True, parents=True)
            file.write_text("local")
    assert git(repo, "rev-parse", "HEAD") == sha and not git(repo, "status", "--porcelain")
    assert not (repo / ".git/objects/info/alternates").exists()
    objects = repo / ".git/objects"
    packs = list(objects.glob("pack/*.pack"))
    graph = objects / "info/commit-graph"
    assert not list(objects.rglob("multi-pack-index*"))
    assert len(packs) == (0 if name == "small" else 1)
    assert graph.exists() == (name in ("base", "long"))
    assert not graph.exists() or b"BIDX" in graph.read_bytes()[:512]
    for kind, sample in (("logs", "run"), ("reports", "junit.xml")):
        assert [p.name for p in (repo / ".mdf" / kind).glob("*")] == ([sample] if name == "shared" else [])
    return dict(seconds=perf_counter()-start, git=4 if new else 2, new=new, sha=sha, packs=[p.name for p in packs], graph_bloom=graph.exists())


def invoke(out, label, repo, dest):
    cmd = [str(out / "env/bin/python"), "-I", str(out / label / CLI), "validate", "--repo", str(repo), "--level", "strict"]
    env = dict(os.environ, STRICT_PROBE=str(dest / "probe.json"), MDF_LOG_DIR=str(dest / "fallback"))
    return cmd, env


def archive(repo, dest, run):
    for kind in ("logs", "reports"):
        folder = repo / ".mdf" / kind
        if folder.exists():
            folder.rename(dest / kind)
    (dest / "stdout").write_bytes(run.stdout)
    (dest / "stderr").write_bytes(run.stderr)
    (dest / "exit").write_text(str(run.returncode))


def measure(out, label, names, clones, folder, revisions):
    paths = {}
    results = {}
    for name in names:
        repo, dest = clones / f"{label}-{name}", folder / name
        dest.mkdir(parents=True)
        paths[name] = repo, dest, invoke(out, label, repo, dest)
    load = os.getloadavg()
    outer = perf_counter()
    checkouts = {n: checkout(out, paths[n][0], n, revisions[n]) for n in names}
    started = perf_counter()
    for name in names:
        cmd, env = paths[name][2]
        before = perf_counter()
        run = subprocess.run(cmd, env=env, capture_output=True)
        results[name] = run, perf_counter() - before
    end = perf_counter()
    try:
        counters = {n: parse(paths[n][0], results[n][0]) for n in names}
        diff = counters["long"] - counters["base"] if len(names) == 2 else None
        done = perf_counter()
        for n in names:
            assert counters[n] == expected(n), (n, counters[n].most_common(3))
        if diff is not None:
            assert diff == expected("long")
    finally:
        for n in names:
            archive(*paths[n][:2], results[n][0])
    ends = {}
    for name, (run, cli) in results.items():
        dest = paths[name][1]
        groups = re.findall(r"\[契约：([^\]]+)\] 检查结束，用时 ([\d.]+)s", run.stderr.decode())
        assert len(groups) == 5
        probe = json.loads((dest / "probe.json").read_text())
        ends[name] = dict(cli=cli, checkout=checkouts[name], groups={k: float(v) for k, v in groups},
                          exit=run.returncode, findings=counters[name].total(), **probe)
    data = dict(label=label, wall=done-started if diff is not None else results[names[0]][1],
                parse=done-end, outer=done-outer, load=load, ends=ends, timestamp=time(),
                total=sum(row["total"] for row in ends.values()), individual=sum(row["individual"] for row in ends.values()))
    save(folder / "sample.json", data)
    return data


def cell(out, phase, scenario, mode, key):
    root = out / key / f"{scenario}-{mode}"
    labels = ("A1", "A2") if phase == "calibrate" else ("A", "C")
    frozen = None
    if phase == "compare":
        frozen = json.loads((root / "calibrate/summary.json").read_text())
        assert not frozen["failures"]
    target = root / phase
    target.mkdir(parents=True)
    revisions = json.loads((out / "inputs.json").read_text())["revisions"]
    save(target / "environment.json", dict(python=sys.version, executable=str(out / "env/bin/python"),
         machine=platform.uname(), git=shutil.which("git"), version=git(out, "--version"), cpus=os.cpu_count(),
         cores={label: (out / label / "sha").read_text() for label in labels}, inputs=revisions))
    rows = []
    with tempfile.TemporaryDirectory(dir=out) as work:
        if mode == "reuse":
            initial = {f"{label}-{n}": checkout(out, Path(work) / f"{label}-{n}", n, revisions[n])
                       for label in labels for n in SCENARIOS[scenario]}
            save(target / "initial.json", initial)
        for i in range(20):
            pair = {}
            for label in labels[::1 if i % 2 == 0 else -1]:
                folder = target / f"{i+1:02}-{label}"
                with tempfile.TemporaryDirectory(dir=work) as tmp:
                    clones = Path(tmp if mode == "new" else work)
                    row = measure(out, label, SCENARIOS[scenario], clones, folder, revisions)
                    pair[label] = row
                    print(folder.relative_to(out), round(row["wall"], 3), row["individual"], row["total"], flush=True)
            rows.append([pair[label] for label in labels])
    summary = evaluate(rows, scenario in ("single", "pair"), frozen)
    save(target / "summary.json", summary)
    print(scenario, mode, summary, flush=True)


def pilot(out):
    from strict_qualify import verify_calls
    os.environ["STRICT_DETAIL"] = "1"
    revisions = json.loads((out / "inputs.json").read_text())["revisions"]
    with tempfile.TemporaryDirectory(dir=out) as work:
        for scenario in ("small", "shared", "pair"):
            row = measure(out, "A1", SCENARIOS[scenario], Path(work), out / "pilot" / scenario, revisions)
            print(scenario, row["wall"], row["total"], flush=True)
        for name, probe in row["ends"].items():
            verify_calls(out, name, probe)


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("out", type=Path)
    parser.add_argument("phase", choices=("setup", "pilot", "candidate", "calibrate", "compare"))
    parser.add_argument("--scenarios", nargs="+", choices=SCENARIOS, default=list(SCENARIOS))
    parser.add_argument("--modes", nargs="+", choices=("new", "reuse"), default=["new", "reuse"])
    parser.add_argument("--key", default="run1")
    args = parser.parse_args()
    environment()
    out = args.out.resolve()
    if args.phase == "setup":
        setup(out)
    elif args.phase == "pilot":
        pilot(out)
    elif args.phase == "candidate":
        install(out, "C", git(ROOT, "rev-parse", "HEAD"))
    else:
        for scenario in args.scenarios:
            for mode in args.modes:
                cell(out, args.phase, scenario, mode, args.key)


if __name__ == "__main__":
    main()
