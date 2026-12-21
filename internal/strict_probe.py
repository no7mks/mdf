"""仅装在 #74 专用临时 venv，轻量记录实际启动和预取边界，无逐行 tracing。"""
import atexit
import json
import os
import subprocess
import sys
import time
from collections import Counter
from pathlib import Path


def install(output):
    sys.path.insert(0, str(Path(sys.argv[0]).resolve().parent))
    from mdf_core.workspace import git_history
    from mdf_core.inspection.evidence_snapshot import Fingerprints
    start = subprocess.Popen.__init__
    changed = git_history._changed
    prefetch = git_history.path_commits
    unchanged = Fingerprints.unchanged
    launches, calls, matches = [], [], []
    metrics = {}

    def launch(self, args, *rest, **kwargs):
        start(self, args, *rest, **kwargs)
        if args[0] == "git":
            source = "other"
            if "ls-tree" in args:
                frame = sys._getframe(1)
                while frame:
                    if frame.f_code.co_name in ("verified", "unchanged"):
                        source = frame.f_code.co_name
                        break
                    frame = frame.f_back
            launches.append((list(map(str, args[1:])), source))

    def request(*args):
        calls.append(1)
        return changed(*args)

    def fetch(repo, names, **kwargs):
        before = time.perf_counter()
        found = prefetch(repo, names, **kwargs)
        metrics.update(seconds=time.perf_counter() - before, hits=len(found), pending=len(names) - len(found),
                       steps=len(kwargs["graph"]), requests=len(calls))
        return found

    def compare(self, anchor, before, after):
        result = unchanged(self, anchor, before, after)
        matches.append((anchor.path, result))
        return result

    def save():
        counts = Counter()
        trees = Counter()
        for args, source in launches:
            cmd = next((s for s in args if not s.startswith("-")), "")
            if cmd in ("log", "merge-base") and not ("-1" in args or "--is-ancestor" in args):
                cmd = "other"
            counts[cmd] += 1
            if cmd == "ls-tree":
                trees[f"{source}:{args[-1]}"] += 1
        result = dict(git=counts, trees=trees, total=len(launches), individual=counts["log"] + counts["merge-base"],
                      prefetch=metrics, fallback=counts["log"])
        if os.environ.get("STRICT_DETAIL"):
            result.update(launches=launches, unchanged=matches)
        Path(output).write_text(json.dumps(result))

    subprocess.Popen.__init__ = launch
    git_history._changed = request
    git_history.path_commits = fetch
    Fingerprints.unchanged = compare
    atexit.register(save)


if os.environ.get("STRICT_PROBE"):
    install(os.environ["STRICT_PROBE"])
