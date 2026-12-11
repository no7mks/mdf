"""使用受信上游对象逐字节核验薄入口与根 ignore。"""
import ast
import hashlib
import os
import re
import subprocess
import tempfile
from contextlib import contextmanager
from functools import lru_cache
from pathlib import Path
from urllib.parse import urlsplit

import mdf_home as home
from mdf_core.foundation.errors import MDFError
from mdf_core.foundation.waiting import file_lock
from mdf_core.workspace.gitutil import git_common_dir
from mdf_core.workspace.merge_policy import git, manifest_at

ENTRY = str(home.ENTRY_DIR / "mdf_entry.py")
MAINTENANCE = home.ENTRY_PATHS | {".gitignore"}
OID = re.compile(r"(?:[0-9a-f]{40}|[0-9a-f]{64})\Z")


def denied(reason):
    raise MDFError(reason, code="fast_lane_standard")


def source_url(value):
    if not isinstance(value, str) or any(c.isspace() or ord(c) < 32 for c in value):
        denied("SOURCE 需要远端 Git URL")
    if not ((value.startswith(("https://", "ssh://")) and urlsplit(value).hostname)
            or re.fullmatch(r"git@[\w.-]+:.+", value)):
        denied("本地或无效 SOURCE 须走标准流程")
    return value.rstrip("/").removesuffix(".git")


def literal(data, name):
    try:
        values = [n.value for n in ast.parse(data).body if isinstance(n, ast.Assign)
                  and any(isinstance(t, ast.Name) and t.id == name for t in n.targets)]
        if len(values) == 1:
            return ast.literal_eval(values[0])
    except (SyntaxError, ValueError, TypeError, UnicodeError):
        pass
    denied(f"{name} 必须是唯一的顶层字面量")


def raw(repo, *args):
    result = subprocess.run(["git", "--no-replace-objects", *args], cwd=repo, capture_output=True,
                            env={**os.environ, "GIT_TERMINAL_PROMPT": "0"})
    if result.returncode:
        denied(f"Git 对象核验失败：{result.stderr.decode(errors='replace').strip()}")
    return result.stdout


@contextmanager
def batch_objects(repo):
    """在同一次核验内复用 Git 进程与已验过的对象。"""
    verified: dict[tuple[str, str], bytes] = {}
    with subprocess.Popen(
        ["git", "--no-replace-objects", "cat-file", "--batch"], cwd=repo,
        stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
        env={**os.environ, "GIT_TERMINAL_PROMPT": "0"},
    ) as process:
        def read(kind, oid):
            key = kind, oid
            if key in verified:
                return verified[key]
            if not OID.fullmatch(oid):
                denied("上游 Git 对象完整性校验失败")
            request = oid.encode()
            try:
                process.stdin.write(request + b"\n")
                process.stdin.flush()
                header = process.stdout.readline()
                if header == request + b" missing\n":
                    denied(f"Git 对象核验失败：缺少 {oid}")
                match = re.fullmatch(rb"([0-9a-f]+) (\w+) (\d+)\n", header)
                if not match or match[1] != request or match[2] != kind.encode():
                    denied("上游 Git 对象完整性校验失败")
                size = int(match[3])
                data = process.stdout.read(size)
                if len(data) != size or process.stdout.read(1) != b"\n":
                    denied("Git 对象核验失败：对象数据不完整")
            except OSError as exc:
                denied(f"Git 对象核验失败：{exc}")
            algo = "sha1" if len(oid) == 40 else "sha256"
            if hashlib.new(algo, f"{kind} {len(data)}\0".encode() + data).hexdigest() != oid:
                denied("上游 Git 对象完整性校验失败")
            verified[key] = data
            return data

        try:
            yield read
        except BaseException:
            process.kill()
            raise
        finally:
            process.communicate()
    if process.returncode:
        denied("Git 对象核验失败：cat-file 异常退出")


def tree_entries(repo, ref, *paths, recursive=False):
    records = raw(repo, "ls-tree", "-rz" if recursive else "-z", ref, "--", *(":(literal)" + path for path in paths))
    entries = {}
    for record in records.split(b"\0")[:-1]:
        header, path = record.split(b"\t", 1)
        entries[os.fsdecode(path)] = header.split()
    return entries


def tree_entry(entries, path, read):
    if path not in entries:
        return None, b""
    mode, kind, oid = entries[path]
    if kind != b"blob" or mode not in {b"100644", b"100755"}:
        denied(f"{path} 必须为普通 Git blob")
    return mode, read("blob", oid.decode())


@contextmanager
def upstream(repo, source, revision):
    normalized = source_url(source)
    ref = os.environ.get("MDF_TRUSTED_REF") or "refs/heads/master"
    if not ref.startswith("refs/") or git(repo, "check-ref-format", ref, check=False).returncode:
        denied("MDF_TRUSTED_REF 无效")
    common = git_common_dir(repo)
    with tempfile.TemporaryDirectory(prefix="mdf-upstream-") as tmp:
        cache = (Path(tmp) / "objects.git" if os.environ.get("CI") else
                 common / "mdf/upstream" / (hashlib.sha256(normalized.encode()).hexdigest() + ".git"))
        cache.mkdir(parents=True, exist_ok=True)
        with file_lock(cache / "mdf-fetch.lock", "上游缓存正被使用", "upstream_busy"):
            raw(cache, "init", "--bare", "--object-format=" + ("sha1" if len(revision) == 40 else "sha256"))
            depth = ["--unshallow"] if raw(cache, "rev-parse", "--is-shallow-repository").strip() == b"true" else []
            raw(cache, "-c", "fetch.fsckObjects=true", "fetch", "--no-tags", *depth, "--", source, ref)
            tip = raw(cache, "rev-parse", "FETCH_HEAD").strip().decode()
            yield cache, tip


def verified_blob(object_bytes, revision, path):
    first = object_bytes("commit", revision).split(b"\n", 1)[0]
    if not first.startswith(b"tree "):
        denied("上游 commit 缺少 tree")
    oid = first[5:].decode("ascii")
    parts = path.split("/")
    for index, part in enumerate(parts):
        tree = object_bytes("tree", oid)
        width = len(revision) // 2
        pos = 0
        while pos < len(tree):
            mode, name = tree[pos:tree.index(0, pos)].split(b" ", 1)
            pos = tree.index(0, pos) + 1
            child = tree[pos:pos + width].hex()
            pos += width
            if name != part.encode():
                continue
            modes = {b"100644", b"100755"} if index == len(parts) - 1 else {b"40000"}
            if mode not in modes:
                denied("上游模板路径类型错误")
            oid = child
            break
        else:
            denied(f"上游缺少 {path}")
    return object_bytes("blob", oid)


def entry_verifier(repo, policy, fetch=upstream):
    @lru_cache(maxsize=None)
    def templates(source, revision, old):
        with fetch(repo, source, revision) as (cache, tip), batch_objects(cache) as objects:
            # 校验已有缓存中的历史对象，fetch 的 fsck 只覆盖本轮新收到的对象。
            raw(cache, "fsck", "--strict", "--no-dangling", "--no-reflogs", tip)
            if raw(cache, "cat-file", "-t", revision).strip() != b"commit":
                denied("REVISION 对象类型须为 commit")
            raw(cache, "merge-base", "--is-ancestor", revision, tip)
            if old:
                raw(cache, "merge-base", "--is-ancestor", old, revision)
            runner = os.environ.get("MDF_REVISION") or old
            if runner:
                if not OID.fullmatch(runner):
                    denied("目标分类器修订无效")
                raw(cache, "merge-base", "--is-ancestor", runner, tip)
                try:
                    verified_blob(objects, runner, "skills/mdf/scripts/mdf_core/inspection/fast_lane.py")
                except MDFError as exc:
                    raise MDFError("目标 Core 需要带账本的标准升级 PR", code="entry_standard_pr") from exc
            def read(path):
                return verified_blob(objects, revision, "skills/mdf/" + path)
            schema = literal(read("scripts/mdf_core/foundation/constants.py"), "SCHEMA_VERSION")
            program = read("scripts/mdf_home.py")
            header, lines = (literal(program, key) for key in ("MDF_IGNORE_HEADER", "MDF_IGNORE_LINES"))
            if (type(schema) is not int or not isinstance(header, str) or not header
                    or not isinstance(lines, (list, tuple)) or not lines or not all(isinstance(s, str) and s for s in lines)):
                denied("上游常量不满足入口契约")
            files = home._host_files(None, revision, source, read_bytes=read)
            return schema, header, lines, files

    def verify(before, head, changed, *, final=True):
        header, lines = home.MDF_IGNORE_HEADER, home.MDF_IGNORE_LINES
        revision = "ignore"
        entry_changed = bool(changed & home.ENTRY_PATHS)
        use_candidate = entry_changed
        if not entry_changed and ".gitignore" in changed:
            # 后续单独提交 ignore 时，采用 source 已升级的入口所固定的规则。
            fork = git(repo, "merge-base", policy, head).stdout.strip()
            use_candidate = bool(raw(repo, "diff", "--name-only", fork, head, "--", ENTRY))
        with batch_objects(repo) as read:
            paths = [ENTRY] if use_candidate else []
            check_ignore = final or ".gitignore" in changed
            if check_ignore:
                paths.append(".gitignore")
            previous_entries = tree_entries(repo, before, *paths) if paths else {}
            if use_candidate:
                candidate_entries = tree_entries(repo, head, str(home.ENTRY_DIR), recursive=True)
                _, candidate = tree_entry(candidate_entries, ENTRY, read)
                baseline_entries = previous_entries if before == policy else tree_entries(repo, policy, ENTRY)
                _, baseline = tree_entry(baseline_entries, ENTRY, read)
                source, revision = literal(candidate, "SOURCE"), literal(candidate, "REVISION")
                env_source = os.environ.get("MDF_SOURCE")
                trusted = literal(baseline, "SOURCE") if baseline else env_source or home.DEFAULT_SOURCE
                if (source_url(source) != source_url(trusted) or (env_source and source_url(env_source) != source_url(trusted))
                        or not isinstance(revision, str) or not OID.fullmatch(revision)):
                    denied("薄入口 SOURCE 或 REVISION 与信任锚不符")
                old = literal(baseline, "REVISION") if baseline else None
                if baseline and (not isinstance(old, str) or not OID.fullmatch(old)):
                    denied("基线入口修订无效")
                previous = tree_entry(previous_entries, ENTRY, read)[1]
                prior = literal(previous, "REVISION") if previous else None
                if prior is not None and (not isinstance(prior, str) or not OID.fullmatch(prior)):
                    denied("前一入口修订无效")
                schema, header, lines, files = templates(source, revision, old)
                if prior and prior != old:
                    templates(source, revision, prior)
                declared = manifest_at(repo, head).get("schema_version")
                if type(declared) is not int or declared != schema:
                    denied("候选 Core 与项目 schema_version 不一致")
                if candidate_entries.keys() != home.ENTRY_PATHS:
                    denied("入口目录文件集合不符")
                for name, data in files.items():
                    if tree_entry(candidate_entries, f"{home.ENTRY_DIR}/{name}", read)[1] != data:
                        denied(f"入口模板字节不符：{name}")
            if check_ignore:
                old_mode, original = tree_entry(previous_entries, ".gitignore", read)
                mode, actual = tree_entry(tree_entries(repo, head, ".gitignore"), ".gitignore", read)
                expected = home.project_gitignore_text(original.decode(), header=header, lines=lines).encode()
                if actual != expected or mode != (old_mode or b"100644"):
                    denied(".gitignore 含托管段以外的改动或缺少托管行")
        return revision if entry_changed else "ignore"
    return verify
