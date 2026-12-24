"""生成可传输输入与本机绑定，分阶段核对真实 Git 现场。"""
import os
import re
import stat
import subprocess
from pathlib import Path
from types import SimpleNamespace

from mdf_core.lifecycle.delivery_state import git, locate
from mdf_core.lifecycle.objectives import design_item, parse_items, unique
from mdf_core.lifecycle.roster import role_branch, role_branches, read_roster_config, roster_config_key
from mdf_core.reviewing.context import rules_fingerprint
from mdf_core.workspace.gitutil import branch_details, current_branch, worktree_map, require_git_root, unreleased_slug
from mdf_core.workspace.worktree_check import common_dir, check_worktree
from .store import canonical, digest, encode, require

# 本地生成 2A 包时为派发身份、指纹和说明留出空间。实际封包仍须整体校验。
HUB_WRAPPER_BYTES = 1024

ROLES = {"code-review-boundary": "reviewer", "code-review": "reviewer", "write-tests": "qa", "implement": "dev", "converge": "converge",
         "design": "designer", "baseline": "baseline", "design-review": "design-review"}


def head(repo):
    return git(repo, "rev-parse", "HEAD").stdout.strip()


def require_design_open(root, checked_message):
    design = design_item(parse_items((root / "objectives.md").read_text()))
    require(not design["checked"], checked_message)


def direct_child_commit(repo, parent, child):
    if not isinstance(child, str) or not re.fullmatch(r"[0-9a-f]{40,64}", child) or child == parent:
        return False
    shown = git(repo, "rev-list", "--parents", "-n", "1", child, check=False)
    counted = git(repo, "rev-list", "--count", f"{parent}..{child}", check=False)
    return (shown.returncode == 0 and shown.stdout.split() == [child, parent]
            and counted.returncode == 0 and counted.stdout.strip() == "1")


def identity(path):
    info = canonical(path).stat()
    return [info.st_dev, info.st_ino, getattr(info, "st_birthtime_ns", 0)]


def snapshot(repo):
    def output(*args):
        return subprocess.check_output(["git", "--no-optional-locks", *args], cwd=repo)

    index = output("ls-files", "--stage", "-z")
    files = output("ls-files", "--cached", "--others", "--exclude-standard", "-z")
    entries = []
    for name in sorted(set(files.split(b"\0")) - {b""}):
        path = repo / os.fsdecode(name)
        require(not any(parent.is_symlink() for parent in path.parents if parent != repo and parent.is_relative_to(repo)), "快照路径经过符号链接")
        try:
            mode = path.lstat().st_mode
        except (FileNotFoundError, NotADirectoryError):
            entries.append([name.hex(), None])
            continue
        if stat.S_ISLNK(mode):
            raw = os.fsencode(os.readlink(path))
        elif stat.S_ISREG(mode):
            raw = path.read_bytes()
        elif stat.S_ISDIR(mode):
            raw = output("status", "--porcelain", "--", os.fsdecode(name))
        else:
            require(False, f"无法检查特殊文件：{path}")
        entries.append([name.hex(), mode, digest(raw)])
    return digest(encode([head(repo), digest(index), entries]))


def check_role(task, *, design=False, output=None):
    local = task["local"]
    return check_worktree(SimpleNamespace(
        repo=local["target"], owner=local["owner"], role=task["role"], index=task["index"],
        expected_head=output, design_commit=task["design_commit"] if design else None, handoff=bool(output),
    ))


def binding(task):
    local = task["local"]
    owner, target = canonical(local["owner"]), canonical(local["target"])
    for path, branch, stamp in ((owner, local["owner_branch"], local["identity"]),
                                (target, local["branch"], local["target_identity"])):
        require_git_root(path)
        require(identity(path) == stamp and current_branch(path) == branch
                and str(common_dir(path)) == local["git_common_dir"], "worktree 绑定已变化", "hub_path")
    return owner, target


def preflight(task):
    owner, target = binding(task)
    require(head(owner) == task["input_sha"] and snapshot(owner) == task["snapshot"],
            "owner 输入已变化", "stale_head")
    if task["role"] in ("qa", "dev"):
        check_role(task)
        require(snapshot(target) == task["target_snapshot"], "角色输入已变化")


def handoff(task, output):
    owner, target = binding(task)
    require(head(target) == output, "output_sha 与当前 HEAD 不一致", "stale_head")
    if task["role"] in ("qa", "dev"):
        require(task.get("prepared"), "缺少合入后的设计核验")
        check_role(task, design=True, output=output)
        root, data = locate(target)
        if data["roster"][task["role"]] == 1:
            text = git(target, "show", f"{output}:{(root / 'objectives.md').relative_to(target)}").stdout
            item = unique(parse_items(text), task["kind"], code="missing_objectives")
            require(item["checked"], "objectives 未勾选本阶段", "missing_objectives")
    elif task["role"] == "baseline":
        from mdf_core.lifecycle.delivery_state import committed_design
        require(direct_child_commit(owner, task["design_commit"], output),
                "Baseline 必须在派发提交上完成恰好一个直接子提交")
        root, data = locate(owner)
        committed_design(owner, root, data)
        require_design_open(root, "Baseline 提交不得勾选 design")
        require(not git(owner, "status", "--porcelain").stdout, "Baseline 工作区须干净")
    elif task["role"] == "converge" and task["local"]["roles"]:
        require(task.get("joined"), "尚未完成 roster-join")


def authorize_review(repo, payload, kind, index):
    from mdf_core.lifecycle.delivery_state import read_json
    from mdf_core.reviewing.local_context import prepare_run, boundary_input, destination
    require("run_dir" in payload and "boundary_dir" not in payload, "审查需要 run_dir，由 Hub 生成分页路径")
    root = destination(repo, payload.pop("run_dir"))
    record = read_json(root / "plan.json")
    require(not record["context_file"], "只读 context 禁止走 Hub")
    ctx, _ = prepare_run(repo, root, record["request"], saved=record)
    plan = ctx["review_plan"]
    require(payload.get("plan_sha256") == plan["plan_sha256"] and payload.get("left") == plan["left"]
            and payload.get("head") == plan["head"] and payload.get("snapshot_digest") == record["snapshot_digest"],
            "审查授权与重算计划不符", "invalid_roster")
    if plan.get("abandoned") or plan.get("switch_root_sha256"):
        payload["round"] = plan["plan_sha256"]
    slots = plan["slots"]
    require(bool(payload.get("single_incremental")) == plan["single_incremental"], "增量轮设置不符", "invalid_roster")
    if kind == "code-review-boundary":
        require(index == len(slots) + 1, "边界槽位越界", "invalid_roster")
        from mdf_core.reviewing.packet_files import check_inputs
        _, batch = boundary_input(repo, root, ctx)
        check_inputs(root, batch)
        require(batch and read_json(root / "boundary-packet.json") == batch[0], "缺少有效边界派发")
        packet = batch[0]
        if len(batch[1]) > 1:
            for i, page in enumerate(batch[1]):
                require(read_json(root / f"boundary-{i+1}.json") == page, "边界页与计划不符")
            payload["boundary_dir"] = str(root)
        model, paths = slots[0]["model"], []
    else:
        require(index <= len(slots), "槽位越界", "invalid_roster")
        slot = slots[index - 1]
        model, paths = slot["model"], slot["paths"]
        packet = ctx["packets"][slot["slot_id"]]
        require(read_json(root / f"shard-r{index}.json") == packet, "分片与计划不符")
    fields = {"delivery_slug", "instance", "round", "instructions", "decision", "model", "left", "head",
              "plan_sha256", "snapshot_digest", "single_incremental", "boundary_dir"}
    require(set(payload) <= fields, "不得自报审查范围或正文")
    from mdf_core.reviewing.capacity import MAX_BOUNDARY_BYTES, MAX_PACKET_BYTES, enforce
    if plan.get("indexes") or ctx.get("commit_indexes"):
        payload["index_dir"] = str(root)
    payload["packet"] = packet
    enforce(payload, MAX_BOUNDARY_BYTES if kind == "code-review-boundary" else MAX_PACKET_BYTES)
    from .review_gate import input_stamp
    return model, dict(plan_sha256=plan["plan_sha256"], sharded=plan["mode"] == "sharded", review_paths=paths,
                       review_dir=str(root), review_input_sha256=input_stamp(packet))


def local_binding(repo, branch, target, target_branch, roles):
    return dict(owner=str(repo), target=str(target), branch=target_branch, owner_branch=branch,
                git_common_dir=str(common_dir(repo)), identity=identity(repo), target_identity=identity(target),
                MDF_ROOT=str(Path(__file__).resolve().parents[3]), roles=roles)


def review_overhead(repo, root, delivery, slug, plan, stamp):
    # 复用真实封装。UUID 和 digest 只替换等长值。另留协议规定的 1 KiB 给派发时才确定的文字字段。
    from uuid import UUID
    from .routing import render_envelope, largest_claim
    from mdf_core.reviewing.capacity import serialized
    # 独立审查可在 detached HEAD 打包。占位只用于测算，assemble 仍要求实际分支。
    from mdf_core.reviewing.evidence import current_session
    session = current_session(repo)
    if session is not None:
        branch = session.live_branch(lambda: git(repo, "branch", "--show-current").stdout.strip() or "HEAD", consumer="hub.review_overhead")
    else:
        branch = git(repo, "branch", "--show-current").stdout.strip() or "HEAD"
    local = local_binding(repo, branch, repo, branch, {})
    oid = plan['head']
    token = digest(b'')
    fields = dict(delivery_slug=slug, instance=delivery['instance'] if delivery else '', round=token, head=oid, left=plan['left'])
    payload = dict(**fields, instructions='', decision='', index_dir=str(root),
                   plan_sha256=plan['plan_sha256'], snapshot_digest=stamp, single_incremental=plan['single_incremental'], packet=None)

    def overhead(index, kind, model, **extra):
        task = dict(**fields, task_id=UUID(int=0).hex, attempt=15, input_sha=oid, design_commit=oid, role='reviewer',
                    index=index, slot=f'reviewer-{index}', model=model, kind=kind, source=token, input_digest=token,
                    rules_fingerprint=token, patch_sha256=token, snapshot=stamp, local=local, write_set=[], yolo=False)
        from mdf_core.reviewing.prompts import instructions
        envelope = render_envelope(task, dict(payload, instructions=instructions(task, ''), model=model, **extra))
        return serialized(largest_claim(envelope)) - serialized(None) + HUB_WRAPPER_BYTES

    slots = plan['slots']
    costs = {s['slot_id']: overhead(i, 'code-review', s['model']) for i, s in enumerate(slots, 1)}
    if slots:
        costs['boundary'] = overhead(len(slots) + 1, 'code-review-boundary', slots[0]['model'])
        costs['boundary_index'] = overhead(len(slots) + 1, 'code-review-boundary', slots[0]['model'], boundary_dir=str(root))
    return costs


def assemble(repo, kind, slot, payload):
    role = ROLES[kind]
    match = re.fullmatch(rf"{role}(?:-([1-9][0-9]*))?", slot)
    require(match, "槽位与阶段不匹配", "invalid_roster")
    index = int(match[1] or 1)
    branch = current_branch(repo)
    trees = worktree_map(repo)
    require(trees.get(branch) == repo, "缺少 owner worktree")
    slug = payload["delivery_slug"]
    require(isinstance(slug, str) and re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9._-]*", slug), "非法交付名")
    if (repo / "changes/unreleased" / slug / "delivery.json").is_file():
        instance = git(repo, "config", "--local", "--get", f"branch.{branch}.mdf-instance", check=False).stdout.strip()
        if not instance:
            # 从其他 clone 检出交付时，采用本分支最近一次创建交付账本的提交。
            ledger = f"changes/unreleased/{slug}/delivery.json"
            instance = git(repo, "log", "-1", "--format=%H", "--diff-filter=A", "--", ledger).stdout.strip()
            require(instance, "缺少已提交的交付身份")
        payload["instance"] = instance
    require(all(isinstance(payload.get(k), str) and payload[k].strip() for k in ("instance", "round", "instructions")),
            "需要交付实例、轮次和本槽执行说明", "invalid_arguments")
    roster = None
    details = branch_details(branch, repo=repo)
    if details["kind"] in {"feature", "bugfix", "adhoc", "release", "hotfix"}:
        require(slug == unreleased_slug(details), "交付名与 owner 分支不符")
    if (repo / "changes/unreleased" / slug / "delivery.json").exists() or role != "reviewer":
        root, data = locate(repo)
        require(data["branch"] == branch and data["slug"] == slug, "owner 交付不匹配")
        roster = data["roster"]
        if role in ("designer", "baseline", "design-review"):
            require(data["needs_design"], "交付无需设计")
        if role in ("baseline", "design-review"):
            from mdf_core.foundation.paths import load_manifest
            from mdf_core.workspace.project_rules import load_project_rule
            rule = load_project_rule(repo, load_manifest(repo), 'design')
            if rule:
                payload['project_rule'] = rule
            require(isinstance(payload.get("confirmed_design"), str) and payload["confirmed_design"].strip(), "需要已确认方案原文")
        if role == "design-review":
            from mdf_core.lifecycle.delivery_state import committed_design
            require(not git(repo, "status", "--porcelain").stdout, "design-review 只审已提交的干净基线")
            committed_design(repo, root, data)
            require_design_open(root, "design 项须在评审通过后才勾选")
    elif git(repo, "config", "--get", roster_config_key(branch), check=False).returncode == 0:
        roster = read_roster_config(repo, branch)
    authorization = {}
    model = (roster or {}).get("models", {}).get(kind)
    if role == "reviewer":
        model, authorization = authorize_review(repo, payload, kind, index)
    else:
        count = roster[role] if role in ("qa", "dev") else 1
        require(type(count) is int and index <= count, "槽位超出本轮人数", "invalid_roster")
    if role == "designer":
        model = None
    if role == "baseline" and (frozen := roster.get("models", {}).get("design")):
        model = payload.get("model")
        require(isinstance(model, str) and model.strip() and payload.get("model_request", model) == frozen,
                "Baseline 须提供冻结的模型描述和已解析的具体模型", "invalid_roster")
    if role == "design-review":
        frozen = (roster or {}).get("models", {}).get("design-review")
        if frozen:
            model = payload.get("model")
            require(isinstance(model, str) and model.strip() and payload.get("model_request", model) == frozen,
                    "design-review 须提供冻结的模型描述和已解析的具体模型", "invalid_roster")
        else:
            require(not any(key in payload for key in ("model", "model_request", "effort")),
                    "未配置 design-review 模型时不提模型或 effort", "invalid_roster")
            model = None
    require(not model or payload.get("model", model) == model, "模型与冻结 roster 不符", "invalid_roster")
    if "model" in payload:
        require(isinstance(payload["model"], str) and payload["model"].strip(), "非法模型名称")
    owner_sha = head(repo)
    target_branch = role_branch(role, branch, index) if role in ("dev", "qa") else branch
    names = role_branches(branch, roster) if role == "converge" else []
    require(all(b in trees for b in [target_branch, *names]), "缺少角色 worktree")
    target = canonical(trees[target_branch])
    roles = {b: str(canonical(trees[b])) for b in names}
    local = local_binding(repo, branch, target, target_branch, roles)
    packet = payload.get("packet", payload)
    rules = packet.get("rules", {})
    if kind == "code-review":
        patch_sha256 = packet["slot"]["shard_digest"]
    elif kind == "code-review-boundary":
        patch_sha256 = packet["packet_sha256"]
    else:
        patch_sha256 = digest(packet.get("diff", "").encode())
    source = git(repo, "remote", "get-url", "origin", check=False).stdout.strip()
    shared = dict(source=digest((source or local["git_common_dir"]).encode()), delivery_slug=slug,
                  instance=payload["instance"], round=payload["round"], input_sha=owner_sha, head=owner_sha,
                  left=payload.get("left"), design_commit=owner_sha if role in ("baseline", "design-review") else payload.get("design_commit", owner_sha),
                  kind=kind, role=role, index=index, slot=f"{role}-{index}", model=model or payload.get("model"),
                  snapshot=snapshot(repo), rules_fingerprint=rules_fingerprint(rules), patch_sha256=patch_sha256)
    if authorization:
        require(shared["snapshot"] == payload["snapshot_digest"], "派发期间输入漂移", "stale_head")
        shared.update(**authorization)
        shared["rules_fingerprint"] = packet["rules_sha256"]
    if target != repo:
        shared["target_snapshot"] = snapshot(target)
        check_role({**shared, "local": local})
        require(re.fullmatch("[0-9a-f]{40,64}", shared["design_commit"])
                and not git(repo, "merge-base", "--is-ancestor", shared["design_commit"], owner_sha, check=False).returncode,
                "设计基线不在 owner 历史")
    if role in ("reviewer", "design-review"):
        from mdf_core.reviewing.prompts import instructions
        payload["instructions"] = instructions(dict(shared, local=local), payload["instructions"])
    shared["input_digest"] = digest(encode([shared, payload]))
    return dict(**shared, local=local, read_set=[str(repo)] if role != "converge" else [],
                write_set=[] if role in ("reviewer", "designer", "design-review") else [str(target), *roles.values()])
