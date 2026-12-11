"""一次检查内共享的 Git tree、工作区和 index 快照投影。"""
import os
import subprocess
from functools import cached_property
from pathlib import PurePosixPath

from mdf_core.execution.modules import parse_modules
from mdf_core.foundation.errors import MDFError
from mdf_core.foundation.yamlutil import parse_yaml
from mdf_core.inspection.evidence_anchors import canonical, digest, error, keys_value, region_value, structured


class Snapshot:
    def __init__(self, repo, ref, env=None, tracked=None):
        self.repo, self.ref, self.env = repo, ref, env
        self.tracked = tracked
        self.values = {}
        self.blobs = {}

    def git(self, *args, data=None):
        result = subprocess.run(["git", "--no-replace-objects", *args], cwd=self.repo, env=self.env,
                                input=data, capture_output=True)
        if result.returncode:
            raise error(result.stderr.decode(errors="replace"))
        return result.stdout

    @cached_property
    def entries(self):
        rows = self.git("ls-tree", "-rtz", self.ref) if self.ref else self.git("ls-files", "--stage", "-z")
        result = {}
        for row in filter(None, os.fsdecode(rows).split("\0")):
            header, name = row.split("\t", 1)
            mode, middle, last = header.split()
            if self.ref:
                result[name] = (mode, last)
            elif self.tracked is None or name in self.tracked:
                path = self.repo / name
                if path.exists() and not path.is_symlink() and path.resolve() == path:
                    result[name] = (mode, middle)
                    for parent in PurePosixPath(name).parents:
                        result[str(parent)] = ("040000", None)
        return result

    def prefetch(self, names):
        if not self.ref:
            return
        oids = {self.entries[n][1] for n in names if n in self.entries and self.entries[n][0] in {"100644", "100755"}}
        oids = sorted(oids - self.blobs.keys())
        if not oids:
            return
        raw = self.git("cat-file", "--batch", data=("\n".join(oids) + "\n").encode())
        start = 0
        for oid in oids:
            end = raw.index(b"\n", start)
            header = raw[start:end].split()
            if header[:2] != [oid.encode(), b"blob"]:
                raise error("Git blob 响应无效")
            start = end + 1
            end = start + int(header[2])
            self.blobs[oid] = raw[start:end]
            start = end + 1

    def text(self, name):
        mode, oid = self.entries.get(name, (None, None))
        if mode not in {"100644", "100755"}:
            raise error(f"需要已跟踪的常规文本文件：{name}")
        if self.ref:
            self.prefetch([name])
            data = self.blobs[oid]
        else:
            data = (self.repo / name).read_bytes()
        if b"\0" in data:
            raise error(f"二进制文件：{name}")
        try:
            return data.decode()
        except UnicodeError as exc:
            raise error(f"需要 UTF-8：{name}") from exc

    def fingerprint(self, anchor):
        if anchor not in self.values:
            self.values[anchor] = self._compute(anchor)
        return self.values[anchor]

    def _compute(self, a):
        mode, oid = self.entries.get(a.path, (None, None))
        if not mode:
            raise error(f"锚点目标缺失：{a.path}", "anchor_missing")
        if a.kind == "content":
            if mode == "120000" or not self.ref:
                raise error("content OID 需要有效 Git 对象")
            return oid
        if a.kind == "region":
            return region_value(self.text(a.path), a.spec)
        if a.kind == "keys":
            return keys_value(structured(self.text(a.path), PurePosixPath(a.path).suffix.lower()), a.spec)
        if a.spec == "modules":
            try:
                modules = parse_modules(parse_yaml(self.text(a.path))).modules
            except MDFError as exc:
                raise error(f"无效的 module 拓扑：{exc}") from exc
            values = {name: {k: sorted(getattr(m, k)) for k in ("sourceset", "depends_on", "contracts")}
                      for name, m in modules.items()}
        else:
            if mode != "040000":
                raise error("目录拓扑需要已跟踪目录")
            prefix = a.path + "/"
            values = []
            for name, (mode, _) in self.entries.items():
                if not name.startswith(prefix):
                    continue
                rel = name[len(prefix):]
                if a.depth and rel.count("/") + 1 > a.depth:
                    continue
                if mode in ({"040000"} if a.spec == "dirs" else {"100644", "100755", "160000"}):
                    values.append(rel)
            values.sort()
        return digest("topology-" + a.spec, canonical(values))


class Fingerprints:
    def __init__(self, repo, tracked=None):
        self.repo, self.tracked = repo, tracked
        self.snapshots = {}

    def snapshot(self, ref):
        if ref not in self.snapshots:
            self.snapshots[ref] = Snapshot(self.repo, ref, tracked=self.tracked)
        return self.snapshots[ref]

    def unchanged(self, anchor, before, after):
        try:
            return self.snapshot(before).fingerprint(anchor) == self.snapshot(after).fingerprint(anchor)
        except (MDFError, OSError):
            return False
