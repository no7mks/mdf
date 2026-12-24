"""Fact 计划与 against 共用的规则路径、历史树读取与两端规则证据。"""
import hashlib
import posixpath
import subprocess
from pathlib import Path, PurePosixPath

from mdf_core.foundation.errors import MDFError
from mdf_core.foundation.paths import load_manifest, path_stays_in_repo
from mdf_core.foundation.yamlutil import parse_yaml
from mdf_core.workspace.merge_policy import git, sha
from mdf_core.workspace.project_rules import STAGES, validate_rules
from .evidence import current_session

CONTRACTS = {".mdf/manifest.yaml", ".mdf/modules.yaml", "AGENTS.md"}
MANIFEST = ".mdf/manifest.yaml"


def normalize_rule_path(raw):
    """先拒绝绝对路径与 `..`，再消除 `./` 与重复 `/`。"""
    if (not isinstance(raw, str) or not raw.strip() or Path(raw).is_absolute()
            or ".." in Path(raw).parts or ".." in PurePosixPath(raw).parts):
        raise MDFError("rules 必须为非空 repo root 相对路径", code="invalid_rules")
    path = posixpath.normpath(raw)
    parts = PurePosixPath(path).parts
    if path in {"", ".", ".."} or path.startswith(("/", "../")) or ".." in parts:
        raise MDFError(f"rules 路径无法规范为仓库相对路径：{raw}", code="invalid_rules")
    return path


def declared_rule_paths(manifest):
    rules = validate_rules(manifest)
    return [(stage, normalize_rule_path(raw)) for stage, raw in rules.items()]


def tree_entry(repo, ref, path):
    commit = sha(repo, ref)
    session = current_session(repo)
    if session is not None:
        return session.tree_entry(
            commit,
            path,
            lambda: git(repo, "ls-tree", commit, "--", f":(literal){path}").stdout.strip(),
            consumer="fact_rules.tree_entry",
        )
    return git(repo, "ls-tree", commit, "--", f":(literal){path}").stdout.strip()


def manifest_at_tree(repo, ref, *, required):
    """读取固定树中的 manifest。required 时缺失即报错；独立 against 左端缺失则返回 None。"""
    commit = sha(repo, ref)
    from mdf_core.workspace.gitutil import policy_file
    session = current_session(repo)
    if session is not None:
        item = session.policy_file(
            commit,
            MANIFEST,
            replace=True,
            check=False,
            loader=lambda: policy_file(repo, commit, MANIFEST, check=False),
            consumer="fact_rules.manifest_at_tree",
        )
    else:
        item = policy_file(repo, commit, MANIFEST, check=False)
    if item is None:
        if required:
            raise MDFError(f"{commit} 缺少 {MANIFEST}", code="not_initialized")
        return None
    plain, raw = item
    if not plain:
        raise MDFError(f"{MANIFEST} 必须是普通文件", code="invalid_rules")
    if raw is None:
        raise MDFError(f"无法读取 {commit}:{MANIFEST}", code="invalid_rules")
    try:
        return parse_yaml(raw)
    except MDFError:
        raise
    except Exception as exc:
        raise MDFError(f"{commit}:{MANIFEST} 非法", code="invalid_rules") from exc


def rule_paths_at(repo, ref, *, required):
    manifest = manifest_at_tree(repo, ref, required=required)
    if manifest is None:
        return set(CONTRACTS)
    return set(CONTRACTS) | {path for _, path in declared_rule_paths(manifest)}


def rule_paths_worktree(repo):
    return set(CONTRACTS) | {path for _, path in declared_rule_paths(load_manifest(repo))}


def _require_plain_parents(repo, relative):
    cursor = repo
    for part in PurePosixPath(relative).parts:
        cursor = cursor / part
        if cursor.is_symlink():
            raise MDFError(f"规则路径不得含 symlink：{relative}", code="invalid_rules")


def _decode_rule(data, label):
    try:
        content = data.decode("utf-8")
    except UnicodeError as exc:
        raise MDFError(f"{label} 不是 UTF-8", code="invalid_rules") from exc
    if not content.strip():
        raise MDFError(f"{label} 内容不得为空", code="invalid_rules")
    return content


def _blob_bytes(repo, spec, label):
    proc = subprocess.run(["git", "cat-file", "blob", spec], cwd=repo, capture_output=True)
    if proc.returncode:
        raise MDFError(f"无法读取 {label}", code="invalid_rules")
    return proc.stdout


def load_rule_at_tree(repo, ref, stage, path):
    commit = sha(repo, ref)
    session = current_session(repo)
    if session is not None:
        return session.rule_at_tree(
            commit,
            stage,
            path,
            lambda: _load_rule_at_tree(repo, commit, stage, path),
            consumer="fact_rules.load_rule_at_tree",
        )
    return _load_rule_at_tree(repo, commit, stage, path)


def _load_rule_at_tree(repo, commit, stage, path):
    parts = PurePosixPath(path).parts
    for index in range(1, len(parts) + 1):
        entry = tree_entry(repo, commit, "/".join(parts[:index]))
        if entry.startswith("120000 "):
            raise MDFError(f"rules.{stage}：{path}：路径不得含 symlink", code="invalid_rules")
    entry = tree_entry(repo, commit, path)
    if not entry:
        raise MDFError(f"rules.{stage}：{path}：固定提交缺少目标", code="invalid_rules")
    if not entry.startswith(("100644 blob ", "100755 blob ")):
        raise MDFError(f"rules.{stage}：{path}：必须为普通文件", code="invalid_rules")
    data = _blob_bytes(repo, f"{commit}:{path}", f"{commit}:{path}")
    content = _decode_rule(data, f"rules.{stage}：{path}")
    return {"stage": stage, "path": path, "present": True, "content": content,
            "sha256": hashlib.sha256(data).hexdigest()}


def load_rule_worktree(repo, stage, path, tracked):
    target = repo / path
    try:
        _require_plain_parents(repo, path)
        if not path_stays_in_repo(repo, target) or not target.is_file() or target.is_symlink():
            raise ValueError("必须为 worktree 内的普通文件，路径不得含 symlink")
        if path not in tracked:
            raise ValueError("文件必须 Git tracked")
        data = target.read_bytes()
        content = _decode_rule(data, f"rules.{stage}：{path}")
    except (OSError, ValueError) as exc:
        raise MDFError(f"rules.{stage}：{path}：{exc}", code="invalid_rules") from exc
    return {"stage": stage, "path": path, "present": True, "content": content,
            "sha256": hashlib.sha256(data).hexdigest()}


def _absent(stage, path):
    return {"stage": stage, "path": path, "present": False}


def project_rule_evidence(repo, base, worktree, tracked):
    """收集两端自定义规则证据。左端无 manifest 时不虚构历史自定义规则。"""
    left_manifest = manifest_at_tree(repo, base, required=False)
    right_manifest = load_manifest(worktree)
    left_map = dict(declared_rule_paths(left_manifest) if left_manifest is not None else [])
    right_map = dict(declared_rule_paths(right_manifest))
    evidence = {"base": [], "worktree": []}
    for stage in STAGES:
        left_path, right_path = left_map.get(stage), right_map.get(stage)
        for path in dict.fromkeys(path for path in (left_path, right_path) if path):
            if left_path == path:
                evidence["base"].append(load_rule_at_tree(repo, base, stage, path))
            else:
                evidence["base"].append(_absent(stage, path))
            if right_path == path:
                evidence["worktree"].append(load_rule_worktree(worktree, stage, path, tracked))
            else:
                evidence["worktree"].append(_absent(stage, path))
    return evidence
