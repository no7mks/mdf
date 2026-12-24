"""交付材料定位、稳定基线与内容指纹。"""
import fnmatch
import hashlib
import io
import json
import re
from pathlib import Path

from mdf_core.foundation.errors import MDFError
from mdf_core.workspace.gitutil import branch_details, current_branch, run, unreleased_slug
from mdf_core.foundation.paths import load_manifest, path_stays_in_repo
from mdf_core.lifecycle.roster import fingerprint_data, owner_branch, require_roster
from mdf_core.execution.verification import repo_verification

STAGES = ("design", "write-tests", "implement", "converge")


def split_objectives_steps(text: str) -> tuple[str, str, str]:
    """仅供 Fact 历史选点。缺标题时保留全文检索。"""
    heading = re.search(r"(?m)^## 步骤[ \t]*(?:\n|$)", text)
    if heading is None:
        return "", text, ""
    start = heading.end()
    following = re.search(r"(?m)^#{1,2}[ \t]+", text[start:])
    end = start + following.start() if following else len(text)
    return text[:start], text[start:end], text[end:]


def read_objectives(path: str | None) -> str:
    from mdf_core.foundation.constants import MARKER_RE

    if not path:
        raise MDFError("需要 --objectives-file", code="missing_objectives")
    from .objectives import read_text
    text = read_text(Path(path))
    if not text.strip() or MARKER_RE.search(text):
        raise MDFError("objectives 不能为空", code="missing_objectives")
    return text


def _parse_yes_no_field(text: str, name: str, missing_code: str) -> bool:
    """从 objectives 解析 `name: yes|no`（可带列表前缀）。"""
    match = re.search(
        rf"(?im)^(?:[-*]\s*)?{re.escape(name)}:\s*(yes|no|true|false)\s*$",
        text,
    )
    if not match:
        raise MDFError(
            f"objectives 必须含 {name}: yes 或 {name}: no",
            code=missing_code,
        )
    return match.group(1).lower() in {"yes", "true"}


def parse_needs_design(text: str) -> bool:
    """从 objectives 解析 `needs_design: yes|no`（可带列表前缀）。"""
    return _parse_yes_no_field(text, "needs_design", "missing_needs_design")


def parse_has_dev(text: str) -> bool:
    """从 release objectives 解析 `has_dev: yes|no`（可带列表前缀）。"""
    return _parse_yes_no_field(text, "has_dev", "missing_has_dev")


def git(repo, *args, check=True):
    return run(["git", *args], cwd=repo, check=check)


def safe(repo, path):
    path = Path(path)
    if not path.is_absolute():
        path = repo / path
    if not path_stays_in_repo(repo, path) or any(p.is_symlink() for p in (path, *path.parents)):
        raise MDFError("交付材料路径必须留在仓库内且不含符号链接", code="unsafe_path")
    return path


def read_json(path, *, raw=None):
    try:
        if raw is None:
            text = path.read_text()
        else:
            # 与 Path.read_text 的默认编码、换行和解码错误语义一致。
            with io.TextIOWrapper(io.BytesIO(raw)) as stream:
                text = stream.read()
        value = json.loads(text)
    except (ValueError, OSError) as exc:
        raise MDFError(f"无法读取记录: {path.name}", code="invalid_delivery") from exc
    if not isinstance(value, dict):
        raise MDFError("记录必须为 JSON 对象", code="invalid_delivery")
    return value


def write_json(path, value):
    path.parent.mkdir(parents=True, exist_ok=True)
    temp = path.with_suffix(".tmp")
    temp.write_text(json.dumps(value, ensure_ascii=False, indent=2, sort_keys=True) + "\n")
    temp.replace(path)


def material_root(repo, slug, *, owner=None):
    """consolidate 后继续使用已归入版本目录的同一份交付材料。"""
    owner = owner if owner is not None else current_branch(repo)
    root = safe(repo, repo / "changes" / "unreleased" / slug)
    details = branch_details(owner, repo=repo)
    if details["kind"] == "hotfix" and details["version"] is None:
        from mdf_core.lifecycle.hotfix_version import delivery_record
        record = delivery_record(repo, owner)
        if record:
            return safe(repo, repo / record[0]).parent
    if details["kind"] in {"release", "hotfix"} and details["version"] == slug:
        candidate = safe(repo, repo / "changes" / slug)
        record = safe(repo, candidate / "delivery.json")
        if record.is_file():
            if (root / "delivery.json").exists():
                raise MDFError("候选发布材料存在多个目录", code="invalid_delivery")
            data = read_json(record)
            if data.get("branch") != owner or data.get("slug") != slug:
                raise MDFError("候选发布身份不匹配", code="invalid_delivery")
            return candidate
    return root


def locate(repo, slug=None, *, owner=None):
    owner = owner if owner is not None else owner_branch(repo, current_branch(repo))
    if slug is None:
        slug = unreleased_slug(branch_details(owner, repo=repo))
    root = material_root(repo, slug, owner=owner)
    if not (root / "delivery.json").is_file():
        raise MDFError("交付记录缺失", code="invalid_delivery")
    data = read_json(safe(repo, root / "delivery.json"))
    if data.get("slug") != slug or data.get("branch") != owner:
        raise MDFError("交付身份不匹配", code="invalid_delivery")
    data["roster"] = require_roster(data.get("roster"))
    needs = data.get("needs_design", True)
    if not isinstance(needs, bool):
        raise MDFError("needs_design 必须为布尔值", code="invalid_delivery")
    data["needs_design"] = needs
    base = data.get("start_commit", "")
    if not isinstance(base, str) or len(base) != 40 or any(c not in "0123456789abcdef" for c in base):
        raise MDFError("起点必须为完整 commit hash", code="invalid_delivery")
    if git(repo, "merge-base", "--is-ancestor", base, "HEAD", check=False).returncode:
        raise MDFError("当前分支不包含交付起点", code="invalid_delivery")
    if owner.startswith(("adhoc/", "fast/")):
        from mdf_core.lifecycle.adhoc import require_identity
        require_identity(data)
    return root, data


def roster_delivery(repo, owner):
    """仅在工作区与 HEAD 都没有本次交付时才允许只改冻结配置。"""
    import stat
    from mdf_core.foundation.textutil import stable_semver

    details = branch_details(owner, repo=repo)
    slug = unreleased_slug(details)
    current = f"changes/unreleased/{slug}/delivery.json"
    candidates = {current}
    named_hotfix = details["kind"] == "hotfix" and not details["version"]
    if details["kind"] in {"release", "hotfix"} and details["version"]:
        candidates.add(f"changes/{slug}/delivery.json")

    try:
        if named_hotfix:
            changes = safe(repo, repo / "changes")
            if changes.is_dir():
                candidates.update(f"changes/{p.name}/delivery.json" for p in changes.iterdir() if stable_semver(p.name))
        for path in candidates:
            try:
                mode = safe(repo, repo / path).stat().st_mode
            except FileNotFoundError:
                continue
            if not stat.S_ISREG(mode):
                raise MDFError(f"{path} 不是普通文件", code="invalid_delivery")
    except OSError as exc:
        raise MDFError("无法定位交付记录", code="invalid_delivery") from exc

    root = material_root(repo, slug, owner=owner)
    record = root / "delivery.json"
    if record.is_file():
        root, data = locate(repo, slug, owner=owner)
        frozen = git(repo, "config", "--local", "--get", f"branch.{owner}.mdf-start-commit", check=False)
        if frozen.returncode not in (0, 1) or (not frozen.returncode and frozen.stdout.strip() != data["start_commit"]):
            raise MDFError("交付起点与冻结值不符", code="invalid_delivery")
        if not named_hotfix or record.relative_to(repo).as_posix() == current:
            return root, data
    else:
        data = None

    # 无账本或只找到同名归档时，本地 config 不能证明 HEAD 中的实例归属。
    paths = ["changes"] if named_hotfix else sorted(candidates)
    head = git(repo, "rev-parse", "--verify", "HEAD^{commit}", check=False)
    if head.returncode or not head.stdout.strip():
        raise MDFError("无法解析交付分支 HEAD", code="invalid_delivery")
    ref = head.stdout.strip()
    listing = git(repo, "ls-tree", "-rz", "--name-only", ref, "--", *paths, check=False)
    if listing.returncode:
        raise MDFError("无法核对 HEAD 的交付记录", code="invalid_delivery")
    records = []
    for path in listing.stdout.split("\0"):
        if not path:
            continue
        if not named_hotfix:
            raise MDFError(f"HEAD 已跟踪 {path}，工作区缺失", code="invalid_delivery")
        parts = path.split("/")
        if path != current and (len(parts) != 3 or parts[-1] != "delivery.json" or not stable_semver(parts[1])):
            continue
        try:
            fixed = json.loads(git(repo, "show", f"{ref}:{path}").stdout)
        except (ValueError, MDFError) as exc:
            raise MDFError(f"无法核对 HEAD:{path}", code="invalid_delivery") from exc
        if path != current and isinstance(fixed, dict) and fixed.get("branch") and fixed["branch"] != owner:
            continue
        if (not isinstance(fixed, dict) or fixed.get("branch") != owner or fixed.get("slug") != slug
                or (path != current and fixed.get("version") != parts[1])):
            raise MDFError(f"HEAD:{path} 交付身份不符", code="invalid_delivery")
        records.append((path, fixed))
    if named_hotfix:
        from .hotfix_version import select_record
        selected = select_record(records)
        if data and selected and selected[1].get("start_commit") == data["start_commit"]:
            return root, data
        if data or selected:
            raise MDFError("同名 hotfix 归档与 HEAD 中的本次交付不符", code="invalid_delivery")
    return None, None


def digest(value):
    return hashlib.sha256(json.dumps(value, sort_keys=True, ensure_ascii=False).encode()).hexdigest()


def matches(path, patterns):
    return any(path == item.rstrip("/") or path.startswith(item.rstrip("/") + "/")
               or fnmatch.fnmatchcase(path, item) for item in patterns)


def inventory(repo):
    raw = git(repo, "ls-files", "-z", "--cached", "--others", "--exclude-standard").stdout
    result = {}
    for name in sorted(set(raw.split("\0")) - {""}):
        path = safe(repo, repo / name)
        if path.is_file():
            result[name] = digest([hashlib.sha256(path.read_bytes()).hexdigest(), path.stat().st_mode & 0o111])
    return result


def fingerprints(repo, root, data, config=None, *, ref=None):
    if config is None:
        config = read_json(safe(repo, root / "design-policy.json"))
    files = inventory(repo)
    protected = config.get("protected_paths", [])
    # 预算与命令一样决定门禁结果，同属验证配置。
    commands = repo_verification(repo).config()
    facts = {name: value for name, value in files.items()
             if name == "GLOSSARY.md" or (name.endswith(".md")
                 and name.startswith(("docs/user-guide/", "docs/system/")))}
    # 文档与 Change 材料的改动不使实现审查或全绿失效；事实文档另由 facts 覆盖。
    code = {name: value for name, value in files.items()
            if name not in facts and not name.startswith(("changes/", "docs/"))
            and not ("/" not in name and name.endswith(".md"))
            and name != ".mdf/manifest.yaml"}
    tests = {name: value for name, value in code.items() if matches(name, protected)}
    implementation = {name: value for name, value in code.items() if name not in tests}
    design = {}
    names = ("objectives.md", "design.md") if data.get("needs_design", True) else ("objectives.md",)
    for name in names:
        path = safe(repo, root / name)
        if not path.is_file() or not path.read_text().strip():
            raise MDFError(f"缺少 {name}", code="missing_artifact")
        from mdf_core.foundation.constants import ALL_MARKDOWN_LINK_RE, MARKER_RE
        from mdf_core.documents.moves import rewrite_link_raw
        from mdf_core.inspection.validate_links import canonical_local_link, split_link_target
        text = (git(repo, "show", f"{ref}:{path.relative_to(repo)}").stdout
                if ref else path.read_text())
        if name == "objectives.md":
            text = re.sub(r"(?m)^([-*]\s+)\[[ xX]\]", r"\1[ ]", text)
        if MARKER_RE.search(text):
            raise MDFError("设计材料仍含模板占位内容", code="missing_artifact")
        def normalize(match):
            raw = match.group(1)
            target = split_link_target(raw)
            canonical = canonical_local_link(repo, path, target, root)
            if canonical is None:
                return match.group(0)
            # 只改 href。str.replace 会把链接文字里的同一子串一并改掉。
            full = match.group(0)
            start = match.start(1) - match.start(0)
            end = match.end(1) - match.start(0)
            return full[:start] + rewrite_link_raw(raw, canonical) + full[end:]
        design[name] = hashlib.sha256(ALL_MARKDOWN_LINK_RE.sub(normalize, text).encode()).hexdigest()
    return {"design": digest([design, fingerprint_data(data), config]),
            "tests": digest([tests, commands]),
            "implementation": digest(implementation), "code": digest([code, commands]),
            "facts": digest(facts)}


def design_on_ref(repo, root, ref):
    """只从固定 Git 提交读取共同设计，不把阶段勾选纳入 fingerprint。"""
    def record(name):
        raw = git(repo, "show", f"{ref}:{(root / name).relative_to(repo)}").stdout
        try:
            return json.loads(raw)
        except ValueError as exc:
            raise MDFError("固定设计提交的配置无法解析", code="invalid_delivery") from exc
    data = record("delivery.json")
    policy = record("design-policy.json")
    return fingerprints(repo, root, data, policy, ref=ref)["design"]


def gate(repo, root, stage):
    return read_json(safe(repo, root / "gates" / f"{stage}.json"))


def committed_design(repo, root, data):
    """主链只核设计配置与提交，不读取阶段 Gate。"""
    if not data.get("needs_design", True):
        return fingerprints(repo, root, data, {})
    from mdf_core.lifecycle.delivery import policy_input
    policy = policy_input(safe(repo, root / "design-policy.json"))
    current = fingerprints(repo, root, data, policy)
    rels = [str((root / name).relative_to(repo))
            for name in ("objectives.md", "design.md", "delivery.json", "design-policy.json")]
    if git(repo, "ls-files", "--error-unmatch", *rels, check=False).returncode:
        raise MDFError("设计基线必须提交", code="uncommitted_design")
    if git(repo, "diff", "HEAD", "--", *rels).stdout:
        raise MDFError("设计基线必须提交", code="uncommitted_design")
    return current


def require_design(repo, root, data):
    """显式辅助 record/check 可核对其设计快照；主链不使用该检查。"""
    if data.get("needs_design", True) and (root / "gates/design.json").is_file():
        policy = read_json(safe(repo, root / "design-policy.json"))
        current = fingerprints(repo, root, data, policy)
        record = gate(repo, root, "design")
        if record.get("fingerprints", {}).get("design") != current["design"]:
            raise MDFError("设计基线已变化，需用户确认后原地重新记录", code="stale_gate")
    return committed_design(repo, root, data)


def require_finish(repo, root, data):
    """close-out 的 CLI 侧：定位交付材料；不读 converge 等进度 gate。"""
    for name in ("objectives.md", "delivery.json"):
        path = safe(repo, root / name)
        if not path.is_file():
            raise MDFError(f"缺少交付材料: {name}", code="missing_delivery")
    if data.get("needs_design", True):
        if not safe(repo, root / "design.md").is_file():
            raise MDFError("缺少 design.md", code="missing_design")
    policy = {"protected_paths": [], "suites": []}
    design_gate = root / "gates" / "design.json"
    if design_gate.is_file():
        try:
            policy = read_json(safe(repo, design_gate)).get("policy") or policy
        except MDFError:
            pass
    return fingerprints(repo, root, data, policy)
