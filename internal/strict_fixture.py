"""#74 离线 strict 输入。固定编号取代随机抽样，提交与路径映射可直接复算。"""
import json
import os
import shutil
import subprocess
from pathlib import Path

import benchmark_audit
from benchmark_check import ROOT, commit, git, synthetic

BASE = "f6617949c47f83c38456d064673c86155cc95867"
FIXTURE = ROOT / "tests/fixtures/mdf/valid_repo"
DOCS = [f"docs/system/interfaces/item-{i:03}.md" for i in range(350)]
FILES = [f"src/{'ignored' if i in (990, 991) else 'items'}/{i // 50}/{i}.py" for i in range(5300)]
TARGETS = FILES[990:992]
IGNORED = ("cache/mdf-core/abc/scripts/mdf.py", "reports/junit.xml", "tmp/state", "logs/run")


def environment():
    os.environ.update(GIT_CONFIG_NOSYSTEM="1", GIT_CONFIG_GLOBAL=os.devnull,
                      GIT_CONFIG_COUNT="2", GIT_CONFIG_KEY_0="gc.auto", GIT_CONFIG_VALUE_0="0",
                      GIT_CONFIG_KEY_1="maintenance.auto", GIT_CONFIG_VALUE_1="false",
                      GIT_AUTHOR_DATE="2026-01-01T00:00:00Z", GIT_COMMITTER_DATE="2026-01-01T00:00:00Z")


def references():
    # 每页的前三项分别为 fresh、需 lock、不可比。另加 12 项跨页共享。
    result = {}
    for i, doc in enumerate(DOCS):
        own = [4950 + i, 290 + i, 640 + i]
        if i < 290:
            own.append(i)
        own.extend(range(990 + i, 4950, 350))
        own.extend(4950 + (i + j) % 350 for j in range(1, 13))
        result[doc] = [FILES[n] for n in own]
    return result


def page(i, refs):
    evidence = "".join(f"  - {ref}\n" for ref in refs)
    return f"---\ntitle: 接口 {i}\ndoc_type: system-interfaces\nevidence:\n{evidence}---\n\n# 接口 {i}\n\n本页记录接口。\n"


def long_history(repo, refs):
    from mdf_core.inspection.evidence_lock import encode

    shutil.copytree(FIXTURE, repo)
    git(repo, "init", "-q", "-b", "main")
    modules = repo / ".mdf/modules.yaml"
    modules.write_text(modules.read_text().replace("ignore: []", 'ignore:\n      - pattern: "src/ignored/**"\n        reason: 自动生成'))
    root = commit(repo, "初始化")
    stream = bytearray()

    def change(files, parent="", branch="main", merge=""):
        nonlocal serial
        serial += 1
        stream.extend((f"commit refs/heads/{branch}\nmark :{serial}\n"
                       f"committer Benchmark <benchmark@example.invalid> {1767225600 + serial} +0000\ndata 1\nx\n").encode())
        if parent:
            stream.extend(f"from {parent}\n".encode())
        if merge:
            stream.extend(f"merge {merge}\n".encode())
        for path, data in files.items():
            raw = data.encode()
            stream.extend(f"M 100644 inline {path}\ndata {len(raw)}\n".encode() + raw + b"\n")
        stream.extend(b"\n")

    def spread(start, end, steps):
        for n in reversed(range(steps)):
            low = start + n * (end - start) // steps
            high = start + (n + 1) * (end - start) // steps
            change({FILES[i]: f"VALUE = {i}\n" for i in range(low, high)})

    serial = 0
    original = {p: "VALUE = 0\n" for p in FILES[640:990]}
    change(original, root)
    spread(4950, 5300, 350)
    spread(3505, 4950, 100)
    spread(1255, 3505, 1024)
    spread(990, 1255, 185)
    fork = f":{serial}"
    change(dict.fromkeys(original, "VALUE = 1\n"))
    for p, data in original.items():
        change({p: data})
    pages = {doc: page(i, refs[doc]) for i, doc in enumerate(DOCS)}
    change(pages, fork, "docs")
    change(pages, merge=f":{serial}")
    spread(410, 640, 230)
    spread(288, 410, 122)
    spread(230, 288, 6)
    spread(0, 230, 127)
    subprocess.run(["git", "fast-import", "--quiet"], input=stream, cwd=repo, check=True)
    git(repo, "checkout", "-q", "-f", "main")
    entries = {s.split("\t")[1]: s.split()[2] for s in git(repo, "ls-tree", "-r", "HEAD").splitlines()}
    locked = set(FILES[:640])
    locks = {(doc, ref, "content"): (entries[doc], entries[ref])
             for doc, paths in refs.items() for ref in paths if ref in locked}
    locks[DOCS[0], FILES[4950], "content"] = ("0" * 40, entries[FILES[4950]])
    git(repo, "branch", "side")
    (repo / ".mdf/evidence.lock").write_bytes(encode(locks))
    base = commit(repo, "复核")
    git(repo, "checkout", "-q", "side")
    for ref in TARGETS:
        (repo / ref).write_text("VALUE = -1\n")
    commit(repo, "更新两个被忽略的实现")
    git(repo, "checkout", "-q", "main")
    git(repo, "-c", "user.name=Benchmark", "-c", "user.email=benchmark@example.invalid", "merge", "--no-ff", "-qm", "候选", "side")
    git(repo, "repack", "-ad")
    git(repo, "commit-graph", "write", "--reachable", "--changed-paths")
    return base


def prepare(out):
    environment()
    out.mkdir(parents=True, exist_ok=True)
    refs = references()
    base = long_history(out / "long", refs)
    synthetic(out / "small", FIXTURE)
    benchmark_audit.prepare(out / "shared", FIXTURE, git, commit)
    git(out / "shared", "repack", "-ad")
    revisions = {name: git(out / name, "rev-parse", "HEAD") for name in ("long", "shared", "small")}
    revisions["base"] = base
    (out / "inputs.json").write_text(json.dumps(dict(revisions=revisions, paths=FILES, references=refs), indent=2))
    print(revisions)


if __name__ == "__main__":
    import sys
    prepare(Path(sys.argv[1]).resolve())
