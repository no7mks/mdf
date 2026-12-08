"""Issue #28 大规模多 merge 的 fact-audit 基准。"""
import hashlib
import json
import os
import re
import subprocess
import sys
import tempfile
import time
from pathlib import Path
from shutil import copytree


def prepare(repo, fixture, git, commit):
    copytree(fixture, repo)
    git(repo, "init", "-q", "-b", "main")
    git(repo, "config", "user.name", "Benchmark")
    git(repo, "config", "user.email", "benchmark@example.invalid")
    modules = repo / ".mdf/modules.yaml"
    rules = []
    for i in range(80):
        folder = repo / f"src/generated/{i}"
        folder.mkdir(parents=True)
        (folder / "output").touch()
        rules.append(f'      - pattern: "src/generated/{i}/**"\n        reason: 自动生成')
    modules.write_text(modules.read_text().replace("ignore: []", "ignore:\n" + "\n".join(rules)))
    for i in range(8700):
        folder = repo / f"assets/{i // 100}"
        folder.mkdir(parents=True, exist_ok=True)
        (folder / str(i)).touch()
    for i in range(3200):
        folder = repo / f"src/group/{i // 8}"
        folder.mkdir(parents=True, exist_ok=True)
        (folder / f"entry_{i}.py").write_text("VALUE = 0\n")
    for i in range(350):
        refs = ", ".join(f"src/group/{(i + n * 67) % 400}" for n in range(6))
        (repo / f"docs/system/interfaces/entry-{i}.md").write_text(
            f"---\ntitle: Entry {i}\ndoc_type: system-interfaces\nevidence: [{refs}]\n---\n\n# Entry {i}\n\n共享模块。\n")
    base = commit(repo, "初始状态")
    (repo / "assets/0/0").write_text("clear")
    clear = commit(repo, "通过节点")
    for n in range(2):
        git(repo, "branch", f"side-{n}")
        for i in range(n, 3200, 2):
            (repo / f"src/group/{i // 8}/entry_{i}.py").write_text(f"VALUE = {i + 1}\n")
        commit(repo, "改动实现")
        git(repo, "checkout", "-q", f"side-{n}")
        (repo / f"assets/1/{100+n}").write_text("side")
        commit(repo, "并行改动")
        git(repo, "checkout", "-q", "main")
        git(repo, "merge", "--no-ff", "-qm", "合入", f"side-{n}")
    return base, clear


def benchmark(root, cli, git, commit, bloom):
    with tempfile.TemporaryDirectory(prefix="mdf-large-") as tmp:
        repo = Path(tmp).resolve() / "repo"
        # 固定 Git 身份和时间，以便跨修订比较包含 base 的 payload。
        from unittest.mock import patch
        with patch.dict(os.environ, {"GIT_AUTHOR_DATE": "2026-01-01T00:00:00Z", "GIT_COMMITTER_DATE": "2026-01-01T00:00:00Z"}):
            base, clear = prepare(repo, root / "tests/fixtures/mdf/valid_repo", git, commit)
        for name in ("cache/mdf-core/abc/scripts/mdf.py", "reports/junit.xml", "tmp/state", "logs/run"):
            artifact = repo / ".mdf" / name
            artifact.parent.mkdir(parents=True, exist_ok=True)
            artifact.write_text("local")
        if bloom:
            git(repo, "commit-graph", "write", "--reachable", "--changed-paths")
        print(json.dumps({"tracked": len(git(repo, "ls-files").splitlines()), "bloom": bloom}), flush=True)
        for name in ("full", "branch", "dual"):
            args = ["--scope", "full"] if name == "full" else ["--scope", "branch", "--base", base]
            if name == "dual":
                state = repo / ".git/mdf/clear-commits.json"
                state.parent.mkdir(exist_ok=True)
                state.write_text(json.dumps({"fact_audit": clear}))
                args.append("--force")
            start = time.perf_counter()
            result = subprocess.run([sys.executable, "-B", str(root / cli), "fact-audit", "--repo", str(repo), *args],
                                    env={**os.environ, "MDF_LOG_DIR": tmp + "/logs"}, capture_output=True, text=True)
            elapsed = time.perf_counter() - start
            if result.returncode not in (0, 2):
                raise RuntimeError(result.stderr[-3000:])
            payload = json.loads(result.stdout)
            context = payload.get("result", {})
            if context:
                body = {k: v for k, v in context.items() if k != "context_sha256"}
                digest = hashlib.sha256(json.dumps(body, ensure_ascii=False, sort_keys=True).encode()).hexdigest()
                if digest != context["context_sha256"]:
                    raise RuntimeError("context_sha256 不匹配")
            audit = context.get("audit", payload)
            audit.pop("repo", None)
            stages = [float(t) for t in re.findall(r"\[fact-audit \d/4：[^\]]+\] 检查结束，用时 ([\d.]+)s", result.stderr)]
            if not stages or not audit.get("implementation_paths") or not audit.get("mappings"):
                raise RuntimeError(result.stderr + result.stdout[:1000])
            print(json.dumps(dict(scope=name, seconds=elapsed, stages=stages, exit=result.returncode,
                                  percent=[round(t * 100 / elapsed, 2) for t in stages],
                                  sources=len(audit["implementation_paths"]), docs=len(audit["mappings"]),
                                  findings=audit["finding_count"], warnings=audit["warning_count"],
                                  digest=hashlib.sha256(json.dumps(audit, sort_keys=True).encode()).hexdigest(),
                                  context=context.get("context_sha256"))), flush=True)
