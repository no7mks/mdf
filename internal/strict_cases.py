"""#74 正式计时之外的 A/C CLI 反例。每端在独立 clone 重建同样的工作区状态。"""
import json
import subprocess
import sys
import tempfile
from pathlib import Path

from benchmark_strict import archive, checkout, invoke, save
from strict_fixture import DOCS, FILES, commit, environment, git
from mdf_core.inspection.evidence_lock import encode
from strict_results import parse

PAGE = "docs/system/interfaces/entry-000.md"
SRC = "src/entry_000.py"
LOCK = ".mdf/evidence.lock"


def change(repo, case):
    page, source, lock = (repo / name for name in (PAGE, SRC, LOCK))
    if case == "warning":
        (repo / ".mdf/tmp").symlink_to(repo / "unused", target_is_directory=True)
    elif case == "missing":
        source.unlink()
    elif case == "untracked":
        git(repo, "rm", "--cached", SRC)
    elif case == "generated":
        script = repo / "generate"
        script.write_text("#!/bin/sh\n")
        script.chmod(0o755)
        page.write_text(page.read_text().replace("evidence:", f"generated:\n  source: {SRC}\n  generator: generate\nevidence:"))
        commit(repo, "生成")
        source.write_text("VALUE = 300\n")
    elif case.startswith("region"):
        page.write_text(page.read_text().replace(f"[{SRC}]", f"\n  - path: {SRC}\n    region: api"))
        src = "# mdf:contract:start api\nVALUE = 200\n# mdf:contract:end api\n"
        source.write_text(src)
        commit(repo, "声明锚点")
        source.write_text(src.replace("200", "300") if case == "region-in" else src + "# outside\n")
        commit(repo, "改动实现")
    elif case == "mutual":
        other = repo / "docs/system/interfaces/entry-001.md"
        page.write_text(page.read_text().replace(SRC, other.relative_to(repo).as_posix()))
        commit(repo, "第一条链接")
        other.write_text(other.read_text().replace("src/entry_001.py", PAGE))
        commit(repo, "反向链接")
    elif case == "remove":
        lines = lock.read_text().splitlines()
        rows = [json.loads(line) for line in lines[1:]]
        keep = [line for row, line in zip(rows, lines[1:]) if row["evidence"] != FILES[290]]
        assert len(keep) == len(rows) - 1
        lock.write_text("\n".join([lines[0], *keep]) + "\n")
        commit(repo, "移除一项豁免")
    elif case == "shallow":
        (repo / ".git/shallow").write_text(git(repo, "rev-parse", "HEAD") + "\n")
    elif case == "exception":
        return repo / "src"
    else:
        source.write_text("VALUE = 300\n")
        commit(repo, "改动实现")
        oid = git(repo, "rev-parse", "HEAD:" + PAGE)
        fp = git(repo, "rev-parse", "HEAD:" + SRC)
        lock.write_bytes(encode({(PAGE, SRC, "content"): (oid, "0" * 40 if case == "mismatch" else fp)}))
        commit(repo, "复核")
        if case == "broken":
            lock.write_text("invalid")
        elif case == "deleted":
            lock.unlink()
        elif case.endswith(("staged", "unstaged")):
            target, mode = case.split("-")
            path = {"page": page, "source": source, "lock": lock}[target]
            path.write_text(" " + path.read_text() if target == "lock" else path.read_text() + " ")
            if mode == "staged":
                git(repo, "add", path.relative_to(repo).as_posix())
    return repo


def check(out, case, label, revisions):
    name = "base" if case == "remove" else "small"
    dest = out / "cases" / case / label
    dest.mkdir(parents=True)
    with tempfile.TemporaryDirectory(dir=out) as tmp:
        repo = Path(tmp) / "repo"
        checkout(out, repo, name, revisions[name])
        target = change(repo, case)
        cmd, env = invoke(out, label, target, dest)
        run = subprocess.run(cmd, env=env, capture_output=True)
        try:
            if case != "exception":
                return parse(target, run)
            assert run.returncode == 1 and not run.stdout
            error = json.loads(run.stderr)
            assert set(error) == {"ok", "error", "message", "details", "log"}
            assert error["ok"] is False and error["error"] == "not_git_root"
            log = Path(error.pop("log"))
            assert log.parent == repo / ".mdf/logs" and (log / "meta.json").is_file()
            assert error["message"] == f"--repo must be the Git root ({repo})"
            error["message"] = error["message"].replace(str(repo), "<repo>")
            return error
        finally:
            archive(repo, dest, run)


def main(out):
    environment()
    revisions = json.loads((out / "inputs.json").read_text())["revisions"]
    cases = {"warning": "path.symlink", "valid": None, "mismatch": "evidence.stale", "region-in": "evidence.stale",
             "region-out": None, "missing": "evidence.missing_path", "untracked": "evidence.untracked", "mutual": None,
             "broken": "evidence_lock.invalid", "deleted": "evidence_lock.invalid", "generated": "generated.stale",
             "shallow": None, "exception": "not_git_root", "remove": "evidence.stale"}
    for target in ("page", "source", "lock"):
        for mode in ("staged", "unstaged"):
            cases[f"{target}-{mode}"] = "evidence.stale"
    results = {}
    for case, code in cases.items():
        a, c = [check(out, case, label, revisions) for label in ("A", "C")]
        assert a == c, (case, a, c)
        if case != "exception":
            assert (code in {k[0] for k in a} if code else not a), (case, a)
            if case.startswith("lock-"):
                assert any(k[0] == "evidence_lock.invalid" and "未提交改动" in k[2] for k in a)
            if case == "warning":
                assert a.total() == 1 and next(iter(a))[-1] == "warning"
            if case == "remove":
                assert a == {("evidence.stale", DOCS[0], "Evidence requires revalidation: " + FILES[290], "error"): 1}
        results[case] = list(a.items())
        print(case, results[case], flush=True)
    save(out / "cases/results.json", results)


if __name__ == "__main__":
    main(Path(sys.argv[1]).resolve())
