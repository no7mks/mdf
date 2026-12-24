import os
import re
import hashlib
import shutil
import subprocess
import sys
from functools import lru_cache
from contextlib import contextmanager
from contextvars import ContextVar
from pathlib import Path
from threading import Lock
from typing import Any

from mdf_core.foundation.errors import MDFError
from mdf_core.foundation.waiting import run_probe
from mdf_core.foundation.paths import manifest_path, relative
from mdf_core.foundation.textutil import slugify, stable_semver


_review_reads = ContextVar("review_reads", default=None)
_OID = r"(?:[0-9a-f]{40}|[0-9a-f]{64})"
_FIXED_READ = re.compile(
    rf"(?:--no-replace-objects )?(?:rev-parse --verify (?:--end-of-options )?{_OID}\^\{{commit\}}"
    rf"|show {_OID}:(?:\.mdf/(?:modules|manifest)\.yaml|AGENTS\.md|changes/[^ ]+/delivery\.json)"
    rf"|ls-tree {_OID} -- (?:\.mdf/modules\.yaml|:\(literal\)(?:AGENTS\.md|\.mdf/manifest\.yaml))"
    rf"|rev-list --no-merges {_OID} \^{_OID}"
    rf"|rev-list (?:--reverse --parents|--no-merges --reverse) {_OID}\.\.{_OID}"
    rf"|merge-base --is-ancestor {_OID} {_OID})"
)


class ReviewEnvironment:
    """每次核对全部变量。仅在原生可逆字节映射上使用 dict 的精确比较。"""

    def __init__(self):
        env = os.environ
        self._text = env.copy()
        self._native = None
        if (sys.implementation.name == "cpython" and os.name == "posix"
                and sys.getfilesystemencoding() in ("utf-8", "ascii") and sys.getfilesystemencodeerrors() == "surrogateescape"
                and type(env) is getattr(os, "_Environ", None)
                and type(getattr(env, "_data", None)) is dict and env._data is getattr(getattr(os, "environb", None), "_data", None)):
            self._native = env
            self._raw = {os.fsencode(k): os.fsencode(v) for k, v in self._text.items()}

    def matches(self):
        env = os.environ
        if self._native is not None and env is self._native:
            return env._data == self._raw
        return env == self._text


@contextmanager
def review_object_reads(*, fresh=False):
    """仅在同一次审查回放中复用固定 Git 对象的元数据。"""
    if not fresh and _review_reads.get() is not None:
        yield
        return
    token = _review_reads.set((ReviewEnvironment(), {}))
    try:
        yield
    finally:
        _review_reads.reset(token)


def _current_reads():
    state = _review_reads.get()
    if state is not None and state[0].matches():
        return state[1]
    return None


# --batch 按空白拆分 spec 和序号，--batch-command 会把序号也当作路径的一部分。
_REVIEW_BATCH = "--batch=%(rest)|%(objectname)|%(objecttype)|%(objectsize)|%(objectmode)"


@lru_cache(maxsize=8)
def _single_objectmode(executable):
    result = run_probe([executable, "cat-file", "--batch-check=%(objectmode)"], input=b"", capture_output=True)
    return not result.returncode and not result.stderr


def _supports_objectmode(executable, repo=None):
    if repo is None:
        return _single_objectmode(executable)
    # 批读在目标仓内按轮探测。仓外单项探测的结果不能代表本轮工具。
    try:
        result = run_probe([executable, "cat-file", _REVIEW_BATCH], cwd=repo, input=b"", capture_output=True)
    except OSError:
        return False
    return not result.returncode and not result.stderr and not result.stdout


class ReviewFrameError:
    """仅在正式回放消费对应视图和对象时报告，不把失败当作预取结果。"""

    def __init__(self, prefix, spec, message):
        self.message = f"{message} {spec}"
        self.prefix = prefix
        self.spec = spec

    def defer(self, repo):
        reads = _current_reads()
        if reads is not None:
            commands = [("show",)]
            if self.spec.endswith("^{commit}"):
                commands = [("rev-parse", "--verify"), ("rev-parse", "--verify", "--end-of-options")]
            for command in commands:
                reads["frame_error", os.path.abspath(repo), (*self.prefix, *command, self.spec)] = self.message
        return self.message


def _check_frame(reads, cwd, argv):
    message = reads.get(("frame_error", cwd, argv))
    if message:
        raise MDFError(message, code="command_failed")


def _read_review_batch(stream, requests, repo, prefix):
    """完整读完每一帧。普通缺席或特殊模式不合用，损坏的帧须在发布前报错。"""
    results = {}
    usable = True
    total = os.fstat(stream.fileno()).st_size
    for index, (ref, path) in enumerate(requests):
        spec = f"{ref}^{{commit}}" if path is None else f"{ref}:{path}"
        header = stream.readline(256)
        if header in (f"{spec} missing\n".encode(), f"{spec} {index} missing\n".encode()):
            usable = False
            continue
        fields = header.removesuffix(b"\n").split(b"|")
        if fields[0] != str(index).encode():
            raise ValueError(f"Git 批读顺序或头部不符 {spec}")
        if (not header.endswith(b"\n") or len(fields) != 5
                or not re.fullmatch(rb"[0-9a-f]{40}|[0-9a-f]{64}", fields[1]) or not fields[3].isdigit()):
            return ReviewFrameError(prefix, spec, "Git 批读顺序或头部不符")
        size = int(fields[3])
        if size > total - stream.tell() - 1:
            return ReviewFrameError(prefix, spec, "Git 对象输出不完整")
        if path is None:
            if fields[2] != b"commit" or fields[4]:
                return ReviewFrameError(prefix, spec, "Git 批读 commit 类型或模式不符")
            if fields[1] != ref.encode():
                usable = False
            # 只消费 commit 的长度和终止符，不把提交正文载入内存。
            stream.seek(size, os.SEEK_CUR)
            results[os.path.abspath(repo), (*prefix, "rev-parse", "--verify", spec)] = ref + "\n", ""
        elif fields[4] not in (b"100644", b"100755"):
            if (fields[2], fields[4]) not in ((b"blob", b"120000"), (b"tree", b"040000"), (b"commit", b"160000")):
                return ReviewFrameError(prefix, spec, "Git 批读树项模式不符")
            usable = False
            stream.seek(size, os.SEEK_CUR)
        else:
            if fields[2] != b"blob":
                return ReviewFrameError(prefix, spec, "Git 批读 blob 类型不符")
            body = stream.read(size)
            if len(body) != size:
                return ReviewFrameError(prefix, spec, "Git 对象输出不完整")
            try:
                text = body.decode().replace("\r\n", "\n").replace("\r", "\n")
            except UnicodeError:
                usable = False
            else:
                results[repo, prefix, spec] = True, text
                results[os.path.abspath(repo), (*prefix, "show", spec)] = text, ""
        if stream.read(1) != b"\n":
            return ReviewFrameError(prefix, spec, "Git 对象输出不完整")
    if stream.read(1):
        raise ValueError("Git 批读输出含多余内容")
    return results if usable else None


def prefetch_review_objects(repo, policies, modules):
    """只预取已发现的固定输入。任何批次不可用时，留给原单项命令按需读取和诊断。"""
    reads = _current_reads()
    executable = shutil.which("git")
    if (reads is None or not executable or not os.path.isabs(executable) or _GIT_ROOTS.get(repo) != repo
            or any(k in os.environ for k in _GIT_DIR_ENV)
            or any(k in os.environ for k in ("GIT_LITERAL_PATHSPECS", "GIT_ICASE_PATHSPECS", "GIT_GLOB_PATHSPECS", "GIT_NOGLOB_PATHSPECS"))
            or not _supports_objectmode(executable, repo)):
        return
    return (_prefetch_view(repo, reads, ("git",), policies)
            or _prefetch_view(repo, reads, ("git", "--no-replace-objects"), modules))


def _prefetch_view(repo, reads, prefix, endpoints):
    from tempfile import TemporaryFile

    requests = [(ref, path) for ref, paths in endpoints.items() for path in paths]
    lines = []
    for index, (ref, path) in enumerate(requests):
        if not re.fullmatch(_OID, ref) or (path is not None and not re.fullmatch(r"[a-zA-Z0-9_./-]+", path)):
            return
        spec = f"{ref}^{{commit}}" if path is None else f"{ref}:{path}"
        if len(spec) + len(str(index)) + len("  missing\n") > 256:
            return
        lines.append(f"{spec} {index}\n")
    try:
        with TemporaryFile() as output:
            proc = run_probe([*prefix, "cat-file", _REVIEW_BATCH], cwd=repo, input="".join(lines).encode(),
                             stdout=output, stderr=subprocess.PIPE)
            if proc.returncode:
                return proc.stderr.decode(errors="replace").strip() or f"git cat-file 退出码 {proc.returncode}"
            output.seek(0)
            values = _read_review_batch(output, requests, repo, prefix)
    except (OSError, ValueError) as exc:
        return str(exc) or "Git 批读失败"
    if isinstance(values, ReviewFrameError):
        if proc.stderr:
            values.message += "\n" + proc.stderr.decode(errors="replace").strip()
        return values
    if values is not None and not proc.stderr:
        if any(key in reads and reads[key] != value for key, value in values.items()):
            return "Git 固定对象在观察期间变化"
        reads.update(values)
    return None


def policy_file(repo, ref, path, *, replace=True, check=True):
    """固定配置文件。返回 None 表示无路径，否则返回是否普通文件和 Git 文本。"""
    prefix = ["git"] if replace else ["git", "--no-replace-objects"]
    spec = f"{ref}:{path}"
    literal = f":(literal){path}" if replace else path
    listing = [*prefix, "ls-tree", ref, "--", literal]
    show = [*prefix, "show", spec]
    reads = _current_reads()
    # 只有固定的仓库根相对路径能使用单行 cat-file 请求。
    fixed = (path in ("AGENTS.md", ".mdf/manifest.yaml", ".mdf/modules.yaml")
             and re.fullmatch(_OID, ref) and not any(k in os.environ for k in _GIT_DIR_ENV)
             and not any(k in os.environ for k in ("GIT_LITERAL_PATHSPECS", "GIT_ICASE_PATHSPECS", "GIT_GLOB_PATHSPECS", "GIT_NOGLOB_PATHSPECS"))
             and _GIT_ROOTS.get(repo) == repo)
    executable = shutil.which("git") if fixed else None
    missing = False
    key = repo, tuple(prefix), spec
    if fixed and reads is not None:
        _check_frame(reads, os.path.abspath(repo), tuple(show))
        if key in reads:
            return reads[key]
    if executable and os.path.isabs(executable) and _supports_objectmode(executable):
        args = [*prefix, "cat-file", "--batch=%(objectmode) %(objecttype) %(objectsize)"]
        proc = run_probe(args, cwd=repo, input=spec.encode() + b"\n", capture_output=True)
        if proc.returncode:
            if not check:
                # check=False 只针对正文。严格复查树项，已失败的合读不能补成成功。
                entry = run(listing, cwd=repo).stdout
                if entry:
                    return entry.startswith(("100644 blob ", "100755 blob ")), None
            raise MDFError(proc.stderr.decode(errors="replace") or f"无法读取 {spec}", code="command_failed")
        header, _, body = proc.stdout.partition(b"\n")
        missing = proc.stdout == spec.encode() + b" missing\n"
        if not missing:
            fields = re.fullmatch(rb"([0-7]+) (\w+) ([0-9]+)", header)
            if not fields or len(body) != int(fields[3]) + 1 or not body.endswith(b"\n"):
                raise MDFError(f"Git 对象输出不完整 {spec}", code="command_failed")
            if fields[1] not in (b"100644", b"100755") or fields[2] != b"blob":
                return False, None
            text = body[:-1].decode().replace("\r\n", "\n").replace("\r", "\n")
            if reads is not None and not proc.stderr:
                reads[key] = True, text
                reads[os.path.abspath(repo), tuple(show)] = text, ""
            return True, text

    # missing 既可能是路径不存在，也可能是对象丢失。沿原路径取得诊断，不能据此补过。
    # 已成功从此提交读取 manifest 后，合读同一 replacement 视图的两个固定路径的 mode。
    manifest = ".mdf/manifest.yaml"
    if (fixed and reads is not None and replace and path == "AGENTS.md" and not missing
            and (os.path.abspath(repo), ("git", "show", f"{ref}:{manifest}")) in reads):
        listed = run([*listing, f":(literal){manifest}"], cwd=repo)
        # manifest 必须在结果中。不能将截断、未知或重复行当作 AGENTS.md 缺席。
        entries = {}
        for row in listed.stdout.splitlines(keepends=True):
            item = re.fullmatch(rf"[0-7]+ (?:blob|tree|commit) {_OID}\t(AGENTS\.md|\.mdf/manifest\.yaml)\n", row)
            if not item or item[1] in entries:
                raise MDFError(f"Git 树项输出不完整 {ref}", code="command_failed")
            entries[item[1]] = row
        if manifest not in entries:
            raise MDFError(f"Git 树项输出缺少 {ref}:{manifest}", code="command_failed")
        entry = entries.get(path, "")
        if not entry:
            # 合读可能恰在 manifest 的换行处截断。用独立的原路径查询确认缺席。
            with review_object_reads(fresh=True):
                if run(listing, cwd=repo).stdout:
                    raise MDFError(f"Git 树项输出不完整 {spec}", code="command_failed")
        if not listed.stderr:
            reads[os.path.abspath(repo), ("git", "ls-tree", ref, "--", f":(literal){manifest}")] = entries[manifest], ""
    else:
        listed = run(listing, cwd=repo)
        entry = listed.stdout
    if not entry:
        return None
    if not entry.startswith(("100644 blob ", "100755 blob ")):
        return False, None
    # 各端点仍查路径与 mode。相同视图、同一路径的普通 blob 在本轮只取一次正文。
    blob_key = None
    if fixed and reads is not None and not missing and not listed.stderr:
        match = re.fullmatch(rf"100(?:644|755) blob ({_OID})\t{re.escape(path)}\n", entry)
        if match:
            blob_key = ("policy_blob", repo, replace, check, path, match[1])
            if blob_key in reads:
                return True, reads[blob_key]
    shown = run(show, cwd=repo, check=check)
    if blob_key is not None and not shown.returncode and not shown.stderr:
        reads[blob_key] = shown.stdout
    if missing:
        if check:
            raise MDFError(f"Git 对象已丢失 {spec}", code="command_failed")
        return True, None
    return True, None if shown.returncode else shown.stdout


def run(
    args: list[str], *, cwd: Path, check: bool = True, optional_locks: bool = True
) -> subprocess.CompletedProcess[str]:
    # 只读状态探测不得刷新调用方的 index。
    if not optional_locks:
        args = ["git", "--no-optional-locks", *args[1:]]
    reads = _current_reads()
    key = None
    if (reads is not None and args[0] == "git" and _FIXED_READ.fullmatch(" ".join(map(str, args[1:])))
            and not any(k in os.environ for k in _GIT_DIR_ENV)):
        key = (os.path.abspath(cwd), tuple(args))
        _check_frame(reads, *key)
        if key in reads:
            return subprocess.CompletedProcess(args, 0, *reads[key])
    completed = run_probe(
        args,
        cwd=cwd,
        text=True,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        check=False,
    )
    if key is not None and not completed.returncode and not completed.stderr:
        reads[key] = (completed.stdout, completed.stderr)
    # HEAD 和 clear 每次仍实读。只有无诊断且成功的 commit 解析才能证明同视图的固定端点。
    if (reads is not None and not completed.returncode and not completed.stderr and args[0] == "git" and "rev-parse" in args
            and not any(k in os.environ for k in _GIT_DIR_ENV) and re.fullmatch(_OID + r"\n", completed.stdout)):
        prefix = args[:2] if args[1:2] == ["--no-replace-objects"] else args[:1]
        verify = ["rev-parse", "--verify"]
        fixed = completed.stdout.strip() + "^{commit}"
        if args[len(prefix):] in ([*verify, "HEAD^{commit}"], [*verify, "--quiet", fixed]):
            reads[os.path.abspath(cwd), (*prefix, *verify, fixed)] = completed.stdout, ""
    if check and completed.returncode:
        raise MDFError(
            completed.stderr.strip() or f"Command failed: {' '.join(args)}",
            code="command_failed",
        )
    return completed


def repo_path(raw: str) -> Path:
    path = Path(raw).expanduser().resolve()
    if not path.is_dir():
        raise MDFError(
            f"Repository path is not a directory: {path}", code="bad_repo"
        )
    return path


# 同一进程内目录所属的 Git 根不会改变；只缓存已确认的根，避免重复 rev-parse。
_GIT_ROOTS: dict[Path, Path] = {}


def git_root(repo: Path) -> Path | None:
    cached = _GIT_ROOTS.get(repo)
    if cached is not None:
        return cached
    result = run(["git", "rev-parse", "--show-toplevel"], cwd=repo, check=False)
    if result.returncode:
        return None
    root = Path(result.stdout.strip()).resolve()
    _GIT_ROOTS[repo] = root
    return root


def forget_git_root(repo: Path) -> None:
    _GIT_ROOTS.pop(repo, None)


def require_git_root(repo: Path) -> None:
    root = git_root(repo)
    if root is None:
        raise MDFError(
            "Mars Development Flow requires a Git repository", code="not_git"
        )
    if root != repo:
        raise MDFError(
            f"--repo must be the Git root ({root})",
            code="not_git_root",
        )


_IN_PROGRESS_HEADS = ("MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD")


def git_in_progress_head(repo: Path) -> str | None:
    git_dir = git_directory(repo)
    for name in _IN_PROGRESS_HEADS:
        if (git_dir / name).is_file():
            return name
    return None


def git_is_clean(repo: Path) -> bool:
    if git_in_progress_head(repo) is not None:
        return False
    result = run(["git", "status", "--porcelain", "--untracked-files=all", "--ignore-submodules=none"], cwd=repo, optional_locks=False)
    return not result.stdout.strip()


def ensure_clean(repo: Path) -> None:
    if git_is_clean(repo):
        return
    head = git_in_progress_head(repo)
    suffix = f" ({head} exists)" if head else ""
    raise MDFError(
        f"The Git worktree must be clean before this operation{suffix}",
        code="dirty_worktree",
    )


def branch_name(repo: Path) -> str:
    """与 git branch --show-current 一致，detached HEAD 返回空串。"""
    # 普通 loose ref 每次现读。packed、符号引用及特殊布局继续由 Git 判定。
    dirs = resolve_git_dirs(repo)
    if dirs:
        try:
            head = dirs[0] / "HEAD"
            raw = _git_path_line(head)
            name = raw.removeprefix("ref: refs/heads/")
            if name != raw and valid_branch_name(name) and not head.is_symlink():
                target = dirs[1] / "refs/heads" / name
                if not target.is_symlink() and target.is_file() and re.fullmatch(_OID, _git_path_line(target)):
                    return name
        except (OSError, UnicodeError, ValueError):
            pass
    result = run(["git", "branch", "--show-current"], cwd=repo)
    return result.stdout.strip()


def current_branch(repo: Path) -> str:
    require_git_root(repo)
    name = branch_name(repo)
    if not name:
        raise MDFError("Detached HEAD is unsupported", code="detached_head")
    return name


def require_planning(repo: Path) -> None:
    from mdf_core.workspace.workflow_policy import is_github_flow, trunk_branch
    expected = trunk_branch(repo) if is_github_flow(repo) else "planning"
    if current_branch(repo) != expected:
        raise MDFError(
            f"Proposal 写入须在 {expected} 分支分配 ID 和写入",
            code="proposal_not_on_planning",
        )


def valid_branch_name(name: str) -> bool:
    return (bool(name) and name not in {"@", "HEAD"} and not name.startswith(("-", "/"))
            and not name.endswith(("/", ".")) and not re.search(r"[\x00-\x20\x7f~^:?*\[\\]", name)
            and not any(value in name for value in ("..", "@{", "//"))
            and all(not part.startswith(".") and not part.endswith(".lock") for part in name.split("/")))


def _is_permanent(name, repo, policy_ref):
    from mdf_core.workspace.workflow_policy import permanent_trunks
    try:
        if repo is None or (policy_ref is None and not manifest_path(repo).is_file()):
            return False
        return name in permanent_trunks(repo, policy_ref)
    except (MDFError, OSError, UnicodeError):
        # 配置诊断由各入口负责，不能把无效 manifest 报成分支错误。
        return False


def fast_adhoc_identity(record, name, folder):
    import json
    from mdf_core.lifecycle.adhoc import require_identity
    from mdf_core.lifecycle.roster import require_roster
    try:
        data = json.loads(record)
        if data["branch"] != name or data["slug"] != folder:
            return None
        if (data.get("needs_design") is not False or not isinstance(data.get("start_commit"), str)
                or not re.fullmatch(r"[0-9a-f]{40}", data["start_commit"])):
            raise ValueError("交付起点或设计声明无效")
        data["roster"] = require_roster(data["roster"])
        require_identity(data)
        return data
    except (ValueError, TypeError, KeyError) as exc:
        raise MDFError("fast 交付身份损坏", code="invalid_delivery") from exc


def delivery_kind(repo, source, *, ref=None):
    return branch_details(source, repo=repo, ref=ref)["kind"]


def branch_details(name: str, trunk: str | None = None, *, repo=None, ref=None, policy_ref=None) -> dict[str, Any]:
    """ref 只定位 fast 候选材料。workflow 取自 policy_ref 或工作区，孤立 trunk 只作保留名。"""
    if repo is not None and re.fullmatch(r"fast/[a-z0-9]+(?:-[a-z0-9]+)*", name):
        from mdf_core.reviewing.context import blob
        from mdf_core.workspace.merge_policy import local_head, sha
        from mdf_core.lifecycle.pull_history import contains
        ref = ref or local_head(repo, name) or "HEAD"
        slug = name.split("/", 1)[1]
        for folder in (slug, slugify(name)):
            record = blob(repo, ref, f"changes/unreleased/{folder}/delivery.json", required=False)
            if record is None:
                continue
            data = fast_adhoc_identity(record, name, folder)
            if data is None:
                continue
            if not contains(repo, data["start_commit"], sha(repo, ref)):
                raise MDFError("fast 交付起点不属于候选历史", code="invalid_delivery")
            return {"name": name, "kind": "adhoc", "slug": folder, "version": None, "supported": True}
        return {"name": name, "kind": "fast", "slug": slug, "version": None, "supported": True}
    match = re.fullmatch(r"(feature|bugfix|adhoc)/(.+)", name)
    if match:
        try:
            slug = slugify(match.group(2))
        except MDFError:
            if match.group(1) != "adhoc":
                raise
            slug = "adhoc-" + hashlib.sha256(name.encode()).hexdigest()[:12]
        return {
            "name": name,
            "kind": match.group(1),
            "slug": slug,
            "version": None,
            "supported": True,
        }
    match = re.fullmatch(r"(release|hotfix)/(.+)", name)
    if match:
        version = match.group(2)
        if (match.group(1) == "hotfix" and stable_semver(version) is None
                and re.fullmatch(r"[a-z0-9]+(?:-[a-z0-9]+)*", version)):
            return {"name": name, "kind": "hotfix", "slug": version,
                    "version": None, "supported": True}
        if stable_semver(version) is None:
            raise MDFError(
                f"{match.group(1)} branch requires a stable SemVer",
                code="bad_release_branch",
            )
        return {
            "name": name,
            "kind": match.group(1),
            "slug": slugify(match.group(2)),
            "version": version,
            "supported": True,
        }
    if name.startswith("pm/"):
        return {"name": name, "kind": "pm", "slug": name.removeprefix("pm/"),
                "version": None, "supported": False}
    if name.startswith("support/"):
        return {"name": name, "kind": "support", "slug": name.removeprefix("support/"),
                "version": None, "supported": False}
    permanent = trunk is None and _is_permanent(name, repo, policy_ref)
    if permanent or name in {"master", "main", "develop", "planning", trunk}:
        return {"name": name, "kind": "permanent" if permanent else "unsupported",
                "slug": "", "version": None, "supported": False}
    supported = valid_branch_name(name)
    try:
        slug = slugify(name) if name else ""
    except MDFError:
        slug = "adhoc-" + hashlib.sha256(name.encode()).hexdigest()[:12]
    return {
        "name": name,
        "kind": "adhoc" if supported else "unsupported",
        "slug": slug,
        "version": None,
        "supported": supported,
    }


def unreleased_slug(details: dict[str, Any]) -> str:
    kind = details.get("kind")
    if kind == "hotfix" and details.get("version") is None:
        return details["slug"]
    if kind in {"release", "hotfix"}:
        version = details.get("version")
        if not isinstance(version, str) or stable_semver(version) is None:
            raise MDFError(
                "release/hotfix 审查目录必须使用稳定 SemVer",
                code="bad_release_branch",
            )
        return version
    if kind in {"feature", "bugfix", "adhoc"}:
        slug = details.get("slug")
        if not isinstance(slug, str) or not slug:
            raise MDFError("交付 slug 缺失", code="unsupported_branch")
        return slug
    raise MDFError("需要 Gitflow 交付分支", code="unsupported_branch")


_GIT_DIR_ENV = ("GIT_DIR", "GIT_COMMON_DIR", "GIT_WORK_TREE", "GIT_CEILING_DIRECTORIES")


def _git_path_line(path: Path) -> str:
    line = path.read_bytes().removesuffix(b"\n").removesuffix(b"\r")
    if not line or any(char in line for char in (b"\0", b"\n", b"\r")):
        raise ValueError("Git 路径必须为非空单行")
    return line.decode("utf-8")


def resolve_git_dirs(repo: Path) -> tuple[Path, Path] | None:
    """仅识别普通 checkout 与 gitdir 文件。特殊布局交由 Git 解析。"""
    if any(key in os.environ for key in _GIT_DIR_ENV):
        return None
    dotgit = repo / ".git"
    try:
        if repo.is_symlink() or not repo.is_dir() or dotgit.is_symlink():
            return None
        if dotgit.is_dir():
            if ((dotgit / "HEAD").is_file() and (dotgit / "objects").is_dir()
                    and not os.path.lexists(dotgit / "commondir")):
                directory = dotgit.resolve()
                return directory, directory
            return None
        if not dotgit.is_file():
            return None
        line = _git_path_line(dotgit)
        if not line.startswith("gitdir: "):
            return None
        target = line.removeprefix("gitdir: ")
        if not target:
            return None
        directory = (repo / target).resolve(strict=True)
        if not directory.is_dir() or not (directory / "HEAD").is_file():
            return None
        pointer = directory / "commondir"
        common = directory
        if os.path.lexists(pointer):
            if pointer.is_symlink() or not pointer.is_file():
                return None
            common = (directory / _git_path_line(pointer)).resolve(strict=True)
        return (directory, common) if (common / "objects").is_dir() else None
    except (OSError, ValueError, RuntimeError):
        return None


def git_directory(repo: Path) -> Path:
    dirs = resolve_git_dirs(repo)
    if dirs is not None:
        return dirs[0]
    raw = run(["git", "rev-parse", "--path-format=absolute", "--git-dir"], cwd=repo)
    return Path(raw.stdout.strip()).resolve()


def git_common_dir(repo: Path) -> Path:
    dirs = resolve_git_dirs(repo)
    if dirs is not None:
        return dirs[1]
    raw = run(["git", "rev-parse", "--path-format=absolute", "--git-common-dir"], cwd=repo)
    return Path(raw.stdout.strip()).resolve()


def git_last_commit(repo: Path, path: Path) -> str | None:
    result = run(
        ["git", "--no-replace-objects", "--literal-pathspecs", "log", "-1", "--format=%H", "--", relative(repo, path)],
        cwd=repo,
        check=False,
    )
    value = result.stdout.strip()
    return value if re.fullmatch(r"[0-9a-f]{40,64}", value) else None


def commit_is_after(repo: Path, newer: str, older: str) -> bool:
    if newer == older:
        return False
    result = run(
        ["git", "--no-replace-objects", "merge-base", "--is-ancestor", older, newer],
        cwd=repo,
        check=False,
    )
    return result.returncode == 0


def git_path_dirty(repo: Path, path: Path) -> bool:
    result = run(
        ["git", "status", "--porcelain", "--", relative(repo, path)],
        cwd=repo,
        check=False,
    )
    return bool(result.stdout.strip())


def git_path_tracked(repo: Path, path: Path) -> bool:
    result = run(
        ["git", "ls-files", "--", relative(repo, path)],
        cwd=repo,
        check=False,
    )
    return bool(result.stdout.strip())


def _with_parents(names: list[str]) -> set[str]:
    found: set[str] = set()
    for name in names:
        if not name:
            continue
        found.add(name)
        parts = name.split("/")
        for depth in range(1, len(parts)):
            found.add("/".join(parts[:depth]))
        found.add(".")
    return found


def _status_paths(raw: str) -> list[str]:
    entries = raw.split("\0")
    paths: list[str] = []
    index = 0
    while index < len(entries):
        entry = entries[index]
        index += 1
        if len(entry) < 4:
            continue
        paths.append(entry[3:])
        if "R" in entry[:2] or "C" in entry[:2]:
            paths.append(entries[index])
            index += 1
    return paths


class GitPathIndex:
    """线程间共享跟踪、脏状态和路径历史；不同路径的历史查询可并行。"""

    def __init__(self, repo: Path, *, batch_history: bool = False) -> None:
        self.repo = repo
        self._tracked: set[str] | None = None
        self._dirty: set[str] | None = None
        self._commits: dict[str, str | None] = {}
        self._lock = Lock()
        self._commit_locks: dict[str, Any] = {}
        self._ancestry: dict[tuple[str, str], bool] = {}
        self._ancestry_locks: dict[tuple[str, str], Any] = {}
        self._batch_history = batch_history
        self._graph = {}

    def tracked(self, path: Path) -> bool:
        with self._lock:
            if self._tracked is None:
                raw = run(["git", "ls-files", "-z"], cwd=self.repo, check=False)
                self._tracked = _with_parents(raw.stdout.split("\0"))
            return relative(self.repo, path) in self._tracked

    def dirty(self, path: Path) -> bool:
        with self._lock:
            if self._dirty is None:
                raw = run(
                    ["git", "status", "--porcelain", "-z", "--untracked-files=all", "--ignore-submodules=none"],
                    cwd=self.repo, optional_locks=False,
                )
                self._dirty = _with_parents(_status_paths(raw.stdout))
            return relative(self.repo, path) in self._dirty

    def prefetch(self, names):
        from mdf_core.workspace.git_history import path_commits
        if self._batch_history:
            self._commits.update(path_commits(self.repo, names, graph=self._graph))
            self._batch_history = False

    def last_commit(self, path: Path) -> str | None:
        rel = relative(self.repo, path)
        with self._lock:
            if self._batch_history:
                from mdf_core.workspace.git_history import plain_history_path, recent_path_commits
                self._commits.update({name: sha for name, sha in recent_path_commits(self.repo).items()
                                      if plain_history_path(name)})
                self._batch_history = False
            path_lock = self._commit_locks.setdefault(rel, Lock())
        with path_lock:
            if rel not in self._commits:
                self._commits[rel] = git_last_commit(self.repo, path)
            return self._commits[rel]

    def commit_is_after(self, newer: str, older: str) -> bool:
        """同一检查内复用不可变 commit pair；并行页面只查询一次相同 ancestry。"""
        if newer == older:
            return False
        pair = (newer, older)
        with self._lock:
            pair_lock = self._ancestry_locks.setdefault(pair, Lock())
        with pair_lock:
            if pair not in self._ancestry:
                from mdf_core.workspace.git_history import known_ancestor
                known = known_ancestor(self._graph, older, newer)
                self._ancestry[pair] = commit_is_after(self.repo, newer, older) if known is None else known
            return self._ancestry[pair]


def worktree_map(repo: Path) -> dict[str, Path]:
    raw = run(["git", "worktree", "list", "--porcelain"], cwd=repo).stdout
    worktrees: dict[str, Path] = {}
    for block in raw.strip().split("\n\n"):
        values = dict(
            line.split(" ", 1) for line in block.splitlines() if " " in line
        )
        if "branch" in values:
            name = values["branch"].removeprefix("refs/heads/")
            worktrees[name] = Path(values["worktree"])
    return worktrees


def primary_worktree(repo: Path) -> Path:
    return git_common_dir(repo).parent


def sibling_worktree(repo: Path, name: str) -> Path:
    primary = primary_worktree(repo)
    relative = Path(name)
    if relative.is_absolute() or not relative.parts or any(
        part in ("", ".", "..") for part in relative.parts
    ):
        raise MDFError("非法 worktree 名称", code="invalid_worktree")
    return primary.parent / f"{primary.name}-worktrees" / relative


_DELIVERY_PREFIXES = (
    "feature/", "bugfix/", "release/", "hotfix/",
    "adhoc/", "fast/", "qa/", "dev/", "codex/", "pm/",
)


def occupies_delivery(branch: str, trunk: str | None = None) -> bool:
    """在途交付只认显式前缀；当前或目标 trunk 与 support/* 不算在途。"""
    if branch.startswith("support/") or branch in {"develop", "planning"}:
        return False
    if trunk and branch == trunk:
        return False
    return branch.startswith(_DELIVERY_PREFIXES)


def add_linked_worktree(
    repo: Path, branch: str, path: Path, start_point: str
) -> None:
    if path.exists():
        raise MDFError("并行分支或 worktree 已存在", code="collision")
    path.parent.mkdir(parents=True, exist_ok=True)
    run(
        ["git", "worktree", "add", "-b", branch, str(path), start_point],
        cwd=repo,
    )
