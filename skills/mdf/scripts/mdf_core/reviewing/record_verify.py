"""Record 发布、恢复与幂等重试共用的只读证据复核与旧链推导。"""
from dataclasses import replace
from pathlib import Path

from mdf_core.lifecycle.delivery_state import digest, read_json
from mdf_core.workspace.gitutil import git_common_dir, git_is_clean, git_root
from .evidence import json_equal, verify_originals
from .record_journal import (
    classify_commit,
    classify_target,
    journal_path,
    load_valid_journal,
    recovery_view,
    stat_pair,
    under_common,
    valid_chain_shape,
    valid_empty_chain,
)
from .report import require
from .worktree import sha


def build_pointer(repo, data, head, run_dir, *, ident=None):
    from .attempt import identity
    from .history import receipt_digest
    from .local_context import destination

    root = destination(repo, run_dir)
    checksum, last, record = receipt_digest(root)
    initial = read_json(root / "plan.json")
    return dict(
        **(ident if ident is not None else identity(repo, data)),
        head=head,
        root=str(root),
        last=str(last),
        plan_sha256=initial["plan_sha256"],
        last_plan_sha256=record["plan_sha256"],
        receipts_sha256=checksum,
    )


def _leaf_key(path):
    p = Path(path)
    return str(p.parent.resolve() / p.name)


def _filtered_originals(originals, skip_paths=()):
    if not skip_paths:
        return originals
    excluded = {_leaf_key(p) for p in skip_paths}

    def keep(raw_path):
        return _leaf_key(raw_path) not in excluded

    return replace(
        originals,
        files=tuple(item for item in originals.files if keep(item[0])),
        absences=tuple(item for item in originals.absences if keep(item[1])),
        pointer_states=tuple(item for item in originals.pointer_states if keep(item[0])),
        chain_states=tuple(item for item in originals.chain_states if keep(item[0])),
    )


def verify_originals_checked(repo, outcome, *, summary_written=False, skip_paths=(), committed=False):
    """共享最终原件复核：校验 Pass B 全部关键原件、外部日志、恢复前缀与活态 Git 身份。"""
    require(outcome is not None and outcome._originals is not None, "缺少 Pass B 关键原件清单")
    manifest = _filtered_originals(outcome._originals, skip_paths)
    if committed:
        # 旧 clear 仅用于重建原计划。提交点之后应实读并核对本次发布的 HEAD，保留其他原件约束。
        states = tuple((key, manifest.head if key == "code_review" else value) for key, value in manifest.clear_states)
        manifest = replace(manifest, clear_states=states)
    verify_originals(repo, manifest, pending_summary=outcome.pending_summary, summary_written=summary_written)


def verify_pointer_matches_receipts(root, pointer):
    from .history import receipt_digest

    checksum, last, record = receipt_digest(root)
    initial = read_json(root / "plan.json")
    require(
        str(last) == pointer["last"]
        and initial["plan_sha256"] == pointer["plan_sha256"]
        and record["plan_sha256"] == pointer["last_plan_sha256"]
        and checksum == pointer["receipts_sha256"],
        "提交前指针与当前回执原件不符，已保留现场",
    )


def intent_matches(body, intent):
    if not intent:
        return False
    return (
        body.get("repo") == intent["repo"]
        and json_equal(body.get("identity"), intent["identity"])
        and body.get("left") == intent["left"]
        and body.get("head") == intent["head"]
        and body.get("initial_base") == intent["initial_base"]
        and body.get("run_dir") == intent["run_dir"]
    )


def raw_parent_pointer(parent):
    if not parent or "link" not in parent:
        return parent
    return dict(
        branch=parent["branch"],
        instance=parent["instance"],
        start=parent["start"],
        head=parent["head"],
        root=parent["origin_root"],
        last=parent["origin_last"],
        plan_sha256=parent["plan_sha256"],
        last_plan_sha256=parent["origin_last_plan_sha256"],
        receipts_sha256=parent["origin_receipts_sha256"],
    )


def verify_chain_and_pointer(repo, data, *, left, head, initial_base, run_dir, expected_clear,
                             expected_pointer, target_pointer, archived_override, label):
    """共享真实取证核心：两轮归约核对左端点、覆盖门、重算指针并复核 Pass B 全部关键原件。"""
    from .attempt import identity
    from .local_context import verify_record_chain
    from .prepare import delivery_of, left_endpoint, rule_changes

    base = expected_pointer["head"] if expected_pointer else expected_clear
    if base and left == base and not rule_changes(repo, base, head, False):
        allowed = True
    else:
        allowed = left == left_endpoint(repo, None, data, initial_base)
    require(allowed, f"{label}左端点或规则不再有效，已保留现场")

    ident = identity(repo, data)
    view = dict(
        common=git_common_dir(repo).resolve(),
        clear_expected=expected_clear, clear_target=head,
        pointer_path=str(under_common(repo, "mdf", "review-runs", f"{digest(ident)}.json")),
        pointer_expected=expected_pointer,
        archived_chain=str(archived_override) if archived_override else None,
    )
    with recovery_view(view):
        outcome = verify_record_chain(repo, left, head, expected_pointer, run_dir, aggregate_leaf=False)

    fresh_pointer = build_pointer(repo, data, head, run_dir)
    require(json_equal(fresh_pointer, target_pointer), f"{label}指针与当前回执原件不符，已保留现场")
    verify_originals_checked(repo, outcome, committed=True)
    require(
        git_is_clean(repo) and sha(repo, "HEAD") == head and json_equal(identity(repo, delivery_of(repo)), ident),
        f"{label}复核后现场已变化，已保留现场",
    )
    return fresh_pointer, outcome


def verify_old_chain_target(body, rechecks_dir, expected_pointer, old_chain_item, resolved_targets, states):
    """从真实旧链仅翻 archived 推导唯一合法目标；已归档时反向校验并交由回放核验全部 links。"""
    if expected_pointer is None:
        require(old_chain_item is None, "Record 恢复旧链缺少预期旧指针，已保留现场")
        return None
    old_key = digest(expected_pointer)
    expected_old = rechecks_dir / f"{old_key}.json"
    if old_chain_item is None:
        require(not expected_old.exists() and not expected_old.is_symlink(), "Record 恢复遗漏已有旧链，已保留现场")
        return None
    require(resolved_targets["old_chain"] == expected_old, "Record 恢复旧链与旧指针不符，已保留现场")
    require(old_chain_item["expected_exists"] is True, "Record 恢复旧链预期状态异常，已保留现场")
    require(states["old_chain"] in ("EXPECTED", "TARGET"), "Record 恢复旧链归档目标异常，已保留现场")
    require(expected_old.is_file() and not expected_old.is_symlink(), "Record 恢复旧链文件缺失或非法，已保留现场")
    cur_old = read_json(expected_old)
    if states["old_chain"] == "EXPECTED":
        require(
            valid_chain_shape(cur_old, body["identity"], old_key, expected_archived=False)
            and digest(cur_old) == old_chain_item["expected_sha256"]
            and stat_pair(expected_old) == old_chain_item["expected_stat"],
            "Record 恢复旧链内容异常，已保留现场",
        )
        derived_target = dict(cur_old, archived=True)
        require(
            json_equal(old_chain_item["target"], derived_target)
            and old_chain_item["target_sha256"] == digest(derived_target),
            "Record 恢复旧链归档目标与真实旧链不符，已保留现场",
        )
        return None
    require(
        valid_chain_shape(cur_old, body["identity"], old_key, expected_archived=True)
        and json_equal(cur_old, old_chain_item["target"])
        and old_chain_item["target_sha256"] == digest(cur_old),
        "旧链归档状态异常，已保留现场",
    )
    unarchived = dict(cur_old, archived=False)
    require(
        valid_chain_shape(unarchived, body["identity"], old_key, expected_archived=False)
        and digest(unarchived) == old_chain_item["expected_sha256"],
        "旧链内容已变化，已保留现场",
    )
    return str(expected_old)


def verify_intent_evidence(repo, body, paths, resolved_targets, states):
    """无论目标已写多少项，均按真实原件、直接父、外部日志与链状态完整复验并返回 Pass B 结果。"""
    from .attempt import identity
    from .local_context import destination
    from .prepare import delivery_of
    from .rechecks import empty_chain

    intent_repo = Path(body["repo"])
    require(intent_repo.is_dir() and not intent_repo.is_symlink(), "Record 恢复原 worktree 缺失，已保留现场")
    require(git_root(intent_repo) == intent_repo.resolve(), "Record 恢复原路径不是有效 Git 根，已保留现场")
    require(git_common_dir(intent_repo).resolve() == paths["common"], "Record 恢复原 worktree 不属于同一仓库，已保留现场")
    require(git_is_clean(intent_repo), "Record 恢复期间 worktree 非 clean，已保留现场")
    head = body["head"]
    left = body["left"]
    require(sha(intent_repo, "HEAD") == head, "Record 恢复期间 HEAD 已变化，已保留现场")
    data = delivery_of(intent_repo)
    require(data and json_equal(identity(intent_repo, data), body["identity"]), "Record 恢复交付身份不符，已保留现场")
    raw_run = Path(body["run_dir"])
    require(not raw_run.is_symlink(), "Record 恢复 run_dir 不得为 symlink，已保留现场")
    run_root = destination(intent_repo, body["run_dir"])
    require(str(run_root) == body["run_dir"], "Record 恢复 run_dir 位置不符，已保留现场")

    ptr_item = next(t for t in body["targets"] if t["role"] == "pointer")
    old_chain_item = next((t for t in body["targets"] if t["role"] == "old_chain"), None)
    new_chain_item = next((t for t in body["targets"] if t["role"] == "new_chain"), None)
    ptr_path = resolved_targets["pointer"]

    require(states["pointer"] in ("EXPECTED", "TARGET"), "Record 恢复指针目标异常，已保留现场")
    if not ptr_item["expected_exists"]:
        expected_pointer = None
    elif states["pointer"] == "EXPECTED":
        expected_pointer = read_json(ptr_path)
        require(digest(expected_pointer) == ptr_item["expected_sha256"], "Record 恢复旧指针摘要不符，已保留现场")
    else:
        saved_plan = read_json(run_root / "plan.json")
        expected_pointer = raw_parent_pointer(saved_plan.get("parent"))
        require(
            isinstance(expected_pointer, dict) and digest(expected_pointer) == ptr_item["expected_sha256"],
            "Record 恢复原父指针与预期不符，已保留现场",
        )

    id_hash = digest(body["identity"])
    rechecks_dir = under_common(intent_repo, "mdf", "review-rechecks", id_hash)
    archived_override = verify_old_chain_target(
        body, rechecks_dir, expected_pointer, old_chain_item, resolved_targets, states,
    )

    fresh_pointer, outcome = verify_chain_and_pointer(
        intent_repo,
        data,
        left=left,
        head=head,
        initial_base=body.get("initial_base"),
        run_dir=body["run_dir"],
        expected_clear=body["clear"]["expected"],
        expected_pointer=expected_pointer,
        target_pointer=ptr_item["target"],
        archived_override=archived_override,
        label="Record 恢复",
    )

    require(new_chain_item is not None, "Record 恢复缺少新链目标，已保留现场")
    new_key = digest(fresh_pointer)
    expected_new = rechecks_dir / f"{new_key}.json"
    expected_empty = empty_chain(identity(intent_repo, data), new_key)
    require(resolved_targets["new_chain"] == expected_new, "Record 恢复新链路径不符，已保留现场")
    require(old_chain_item is None or resolved_targets["old_chain"] != expected_new, "Record 恢复新旧链冲突，已保留现场")
    require(
        valid_empty_chain(new_chain_item["target"], body["identity"], new_key, allow_archived=False)
        and json_equal(new_chain_item["target"], expected_empty),
        "Record 恢复新链内容不符，已保留现场",
    )
    if new_chain_item["expected_exists"]:
        allowed_pre = {digest(expected_empty), digest(dict(expected_empty, archived=True))}
        require(new_chain_item["expected_sha256"] in allowed_pre, "Record 恢复已有新链旧摘要不符，已保留现场")
        if states["new_chain"] == "EXPECTED":
            cur_new = read_json(resolved_targets["new_chain"])
            require(
                valid_empty_chain(cur_new, body["identity"], new_key, allow_archived=True)
                and digest(cur_new) == new_chain_item["expected_sha256"],
                "Record 恢复已有新链内容不符，已保留现场",
            )
    else:
        require(
            new_chain_item["expected_sha256"] is None and new_chain_item["expected_stat"] is None,
            "Record 恢复新链预期状态异常，已保留现场",
        )
    return outcome


def verify_final_published_state(intent_repo, body, paths, resolved_targets, outcome, *, summary_written=False, label):
    """普通发布与恢复共用的清理前终检：校验 journal、逻辑提交点、全组目标、关键原件与活态现场。"""
    jpath = journal_path(intent_repo)
    re_body, _, _ = load_valid_journal(intent_repo, jpath)
    require(json_equal(re_body, body), f"{label}落盘后恢复日志变化，已保留现场")
    final_committed, final_clear = classify_commit(intent_repo, body, paths)
    final_states = {item["role"]: classify_target(resolved_targets[item["role"]], item) for item in body["targets"]}
    require(
        final_committed
        and final_clear == "TARGET"
        and all(state in ("TARGET", "UNCHANGED") for state in final_states.values())
        and git_is_clean(intent_repo)
        and sha(intent_repo, "HEAD") == body["head"],
        f"{label}落盘后状态不一致，已保留现场",
    )
    ptr_target = next(t["target"] for t in body["targets"] if t["role"] == "pointer")
    verify_pointer_matches_receipts(Path(body["run_dir"]), ptr_target)
    if outcome is not None:
        verify_originals_checked(
            intent_repo, outcome, summary_written=summary_written, skip_paths=resolved_targets.values(), committed=True,
        )


def is_already_recorded(repo, data, *, left, head, run_dir, expected_clear, pointer):
    """检查本次 Record 是否已由前次恢复完整落盘，用于崩溃后的安全幂等重试。"""
    if not pointer or expected_clear != head:
        return False
    from .local_context import destination
    from .rechecks import chain_path, load_chain

    root = destination(repo, run_dir)
    if pointer.get("root") != str(root) or pointer.get("head") != head:
        return False
    plan_file = root / "plan.json"
    if not plan_file.is_file() or plan_file.is_symlink():
        return False
    saved = read_json(plan_file)
    if saved.get("left") != left or saved.get("plan_sha256") != pointer.get("plan_sha256"):
        return False
    chain_file = chain_path(repo, data, digest(pointer))
    if not chain_file.is_file() or chain_file.is_symlink():
        return False
    chain = load_chain(repo, data, pointer, archived=False)
    return chain.get("archived") is False and chain.get("links") == []


def verify_idempotent_record(repo, data, *, left, head, initial_base, run_dir, pointer):
    """幂等重试绝不跳过取证：重算整链、校验回执摘要、原件清单与当前已生效 clear/pointer/链。"""
    from mdf_core.workspace import clear_commits
    from .attempt import identity
    from .history import pointer_file
    from .local_context import destination
    from .rechecks import chain_key, chain_path

    root = destination(repo, run_dir)
    saved = read_json(root / "plan.json")
    prior_parent = raw_parent_pointer(saved.get("parent"))
    ident = identity(repo, data)
    archived_override = None
    if prior_parent is not None:
        old_key = chain_key(prior_parent)
        old_chain = under_common(repo, "mdf", "review-rechecks", digest(ident), f"{old_key}.json")
        if old_chain.exists() or old_chain.is_symlink():
            require(old_chain.is_file() and not old_chain.is_symlink(), "旧链路径非法")
            require(valid_chain_shape(read_json(old_chain), ident, old_key, expected_archived=True), "旧链未归档")
            archived_override = str(old_chain)
    fresh_pointer, outcome = verify_chain_and_pointer(
        repo,
        data,
        left=left,
        head=head,
        initial_base=initial_base,
        run_dir=run_dir,
        expected_clear=saved.get("prior_clear"),
        expected_pointer=prior_parent,
        target_pointer=pointer,
        archived_override=archived_override,
        label="幂等重试",
    )
    require(clear_commits._load_unlocked(repo, "code_review") == head, "幂等重试期间 clear_commit 已变化")
    ptr_file = pointer_file(repo, data)
    require(ptr_file.is_file() and not ptr_file.is_symlink() and json_equal(read_json(ptr_file), fresh_pointer),
            "幂等重试期间实例指针已变化")
    new_key = digest(fresh_pointer)
    new_chain = chain_path(repo, data, new_key)
    require(
        new_chain.is_file() and not new_chain.is_symlink()
        and valid_empty_chain(read_json(new_chain), ident, new_key, allow_archived=False),
        "幂等重试期间 Recheck 链已变化",
    )
    verify_originals_checked(repo, outcome, committed=True)
    return True
