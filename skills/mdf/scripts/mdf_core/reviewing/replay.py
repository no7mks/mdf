"""共享历史单次归约与两轮独立取证引擎（供 force 重派与 Record 覆盖门共用）。"""
from __future__ import annotations

from dataclasses import dataclass, field
import os
from pathlib import Path
from typing import Any, Callable

from mdf_core.foundation.errors import MDFError
from mdf_core.hub.envelope import snapshot
from mdf_core.lifecycle.delivery_state import digest, read_json
from mdf_core.workspace.gitutil import ReviewFrameError, git_is_clean
from mdf_core.workspace.merge_policy import ancestor
from . import attempt, history, packet_files, superseded, verdicts
from .evidence import (
    EvidenceSession, OriginalManifest, current_session, is_oid, json_equal, pause_session,
    read_recorded_json, require_same_evidence, validate_before_stamps, verify_originals,
)
from .prepare import delivery_of, rule_changes
from .report import receipts, require, take_receipt, validate_slot
from .worktree import sha

UNSET = object()


@dataclass(frozen=True)
class RecheckParent:
    anchor: dict
    record: dict
    report: dict
    bindings: dict


@dataclass(frozen=True)
class LayerOutcome:
    root: Path
    ctx: dict[str, Any]
    record: dict[str, Any]
    report: dict[str, Any]
    pending_summary: tuple[Path, dict[str, Any]] | None = None


@dataclass(frozen=True)
class ChainOutcome:
    layers: tuple[LayerOutcome, ...]
    leaf_dir: Path
    leaf_record: dict[str, Any]
    leaf_report: dict[str, Any]
    expected_parent: dict[str, Any] | None
    pointer: dict[str, Any] | None
    delivery: dict[str, Any] | None
    pending_summary: tuple[Path, dict[str, Any]] | None = None


@dataclass(frozen=True)
class TwoPassChainOutcome:
    pass_a: ChainOutcome
    pass_b: ChainOutcome
    leaf_dir: Path
    leaf_record: dict[str, Any]
    leaf_report: dict[str, Any]
    pointer: dict[str, Any] | None
    delivery: dict[str, Any] | None
    pending_summary: tuple[Path, dict[str, Any]] | None = None
    _originals: OriginalManifest | None = field(default=None, repr=False, compare=False)


def verify_chain_originals(repo: Path | str, outcome: TwoPassChainOutcome, *, summary_written: bool = False) -> None:
    """在提交前（或写入 pending_summary 后）核对真实磁盘与活态 Git 仍与 Pass B 一致。"""
    require(outcome._originals is not None, "缺少 Pass B 关键原件清单")
    verify_originals(repo, outcome._originals, pending_summary=outcome.pending_summary, summary_written=summary_written)


def discover_repair_chain(folder: Path, *, session: EvidenceSession | None = None) -> list[Path]:
    """沿 repair 祖先链向上发现，返回从 owner 到 folder 的正向有序层列表。"""
    chain: list[Path] = []
    cursor = Path(folder)
    while True:
        require(not cursor.is_symlink(), f"{cursor} 不得为 symlink")
        chain.append(cursor)
        if cursor.name != "repair":
            break
        require(cursor.parent != cursor, f"{cursor} 缺少父审查目录")
        cursor = cursor.parent
    chain.reverse()
    if session is not None:
        session.record_dir_identity(chain[0].parent, consumer="entry", include_mtime=False)
        for layer in chain:
            session.record_dir_identity(layer, consumer="repair" if layer.name == "repair" else "full_root")
    return chain


def _saved_layer(root: Path, session: EvidenceSession | None, *, consumer: str) -> dict:
    saved = read_recorded_json(root / "plan.json", session, consumer=consumer)
    require(not saved["context_file"] and not saved["dirty"], "只读或 dirty 起审不可记录")
    return saved


def _observed_layer_entries(repo: Path, root: Path, record: dict | None, session: EvidenceSession | None) -> dict[str, Any]:
    """按真实合流绑定与当前相对层读取已观察原件清单，区分从未生成与已观察后缺失。"""
    empty: dict[str, Any] = dict(owner=None, boundaries=[], reports={}, adjudications=None, verification=None)
    if not record or not (record.get("review_snapshot") or record.get("integration_repair")):
        return empty
    owner = root
    while owner.name == "repair":
        owner = owner.parent
    initial = record if owner == root else read_recorded_json(owner / "plan.json", session, consumer="integration_bound")
    if not initial.get("review_snapshot"):
        return empty
    _, state = attempt.check_binding(repo, owner, initial)
    if state.get("review_bound") is not True:
        return empty
    binding_dir = (state.get("review_binding") or {}).get("run_dir")
    if not binding_dir or Path(binding_dir).resolve() != owner.resolve():
        return empty
    observed = state.get("observed") or {}
    prefix = "" if root == owner else f"{root.relative_to(owner).as_posix()}/"
    boundaries: list[str] = []
    observed_reports: dict[str, str] = {}
    for key, value in observed.items():
        if not key.startswith(prefix):
            continue
        rest = key[len(prefix):]
        if "/" not in rest and rest.startswith("boundary-") and rest.endswith(".json"):
            boundaries.append(rest)
        elif rest.startswith("reports/") and "/" not in rest[len("reports/"):] and rest.endswith(".json"):
            observed_reports[rest[len("reports/"):]] = value
    return dict(
        owner=owner,
        boundaries=sorted(boundaries),
        reports=dict(sorted(observed_reports.items())),
        adjudications=observed.get(prefix + verdicts.NAME),
        verification=observed.get("verification.json"),
    )


def verify_existing_artifacts(repo: Path, root: Path, ctx: dict, *, record: dict | None = None,
                              session: EvidenceSession | None = None, checked: dict | None = None) -> None:
    """校验已发布目录的现有回执与单页/多页边界输入；未进入边界阶段时登记显式缺席。"""
    from . import local_context

    reports = root / "reports"
    require(not reports.is_symlink() and reports.is_dir(), f"{reports} 回执目录缺失，请恢复原件")
    boundary_files = sorted(root.glob("boundary-*.json"))
    report_files = sorted(reports.glob("*.json"))
    require(not any(p.is_symlink() for p in (*boundary_files, *report_files)), f"派发输入不得含 symlink {root}")
    if session is not None:
        session.record_dir_members(root, "boundary-*.json", [p.name for p in boundary_files], consumer="redispatch_target")
        session.record_dir_members(reports, "*.json", [p.name for p in report_files], consumer="redispatch_target")

    observed_info = _observed_layer_entries(repo, root, record, session)
    observed_boundaries = observed_info["boundaries"]
    observed_reports = observed_info["reports"]
    if boundary_files or observed_boundaries or any(p.name.startswith("boundary") for p in report_files):
        reviewers, batch = local_context.boundary_input(repo, root, ctx, checked=checked)
        packet_files.check_inputs(root, batch)
        if not batch and observed_boundaries:
            missing_name = next((name for name in observed_boundaries if not (root / name).is_file()), None)
            if missing_name is not None:
                raise MDFError(f"无法读取记录: {missing_name}，请恢复原件或重跑 --stage boundary", code="invalid_delivery")
        expected = {row["slot_id"] for row in reviewers}
        if batch:
            superseded.partial_boundary(ctx, root, batch, expected)
        for name in observed_reports:
            file = reports / name
            require(not file.is_symlink() and file.is_file(), f"已观察回执缺失 {file}，请恢复原件")
        if session is not None:
            for file in (*boundary_files, *report_files):
                session.record_file(file, consumer="redispatch_target")
        require(expected == {p.stem for p in report_files}, "回执与本轮槽位不符")
    else:
        if session is not None:
            session.record_absence("boundary_packet_absent", str(root / "boundary-packet.json"), consumer="redispatch_target")
            session.record_absence("boundary_report_absent", str(reports / "boundary.json"), consumer="redispatch_target")
        expected = set()
        for slot in ctx["review_plan"]["slots"]:
            key = slot["slot_id"]
            file = reports / f"{key}.json"
            if file.exists():
                row = read_recorded_json(file, session, consumer="redispatch_target")
                validate_slot(ctx, slot, take_receipt(row, ctx["packets"][key], complete=False), checked=checked)
                expected.add(key)
            else:
                require(f"{key}.json" not in observed_reports, f"已观察回执缺失 {file}，请恢复原件")
                if session is not None:
                    session.record_absence("slot_receipt_absent", str(file), consumer="redispatch_target")
        for name in observed_reports:
            file = reports / name
            require(not file.is_symlink() and file.is_file(), f"已观察回执缺失 {file}，请恢复原件")
        require(expected == {p.stem for p in report_files}, "回执与本轮槽位不符")

    verdict_file = root / verdicts.NAME
    require(not verdict_file.is_symlink(), f"{verdict_file} 不能是 symlink")
    if observed_info["adjudications"] is not None:
        require(verdict_file.is_file(), f"已观察裁定缺失 {verdict_file}")
    if verdict_file.exists():
        rows = verdicts.revisions(root)
        observed = observed_info["adjudications"]
        if observed is not None and digest([dict(revisions=rows), None]) != observed:
            superseded.check_appended_revision(rows, observed, verdict_file)
            verify_prepared_layer(repo, root, ctx, record, session=session, historical=False,
                                  write_summary=False, checked=checked)
        if session is not None:
            session.record_file(verdict_file, consumer="redispatch_target")
    elif session is not None:
        session.record_absence("no_adjudications", str(verdict_file), consumer="redispatch_target")

    if observed_info["verification"] is not None and observed_info["owner"] is not None:
        verif_file = observed_info["owner"] / "verification.json"
        require(not verif_file.is_symlink() and verif_file.is_file(), f"已观察验收记录缺失 {verif_file}")
        verif_body = read_recorded_json(verif_file, session, consumer="redispatch_target")
        require(isinstance(verif_body, dict) and digest(verif_body) == observed_info["verification"], "已观察验收记录已变化")
        if session is not None:
            stamp = session._files.get(str(verif_file))
            if stamp is not None:
                session.record_bound_file(
                    verif_file,
                    expected_sha256=stamp[5],
                    stamp=stamp,
                    message="已观察验收记录已变化",
                    consumer="redispatch_target",
                )


def recorded_creation_rules(root: Path, ctx: dict, saved: dict, session: EvidenceSession | None):
    """已落盘轮次的规则取自该轮 plan.json；缺记录的旧包才从同分片集合复原并核对其哈希与开销。"""
    if "rules" in saved:
        return saved["rules"]
    from .capacity import serialized
    from .prompts import remaining_rules

    if not saved["plan"]["slots"]:
        return ctx["rules"]
    first = None
    for slot in saved["plan"]["slots"]:
        shard = read_recorded_json(root / f"shard-{slot['slot_id']}.json", session, consumer="shard_files")
        if first is None:
            first = shard
            continue
        require(shard.get("rules") == first.get("rules") and shard.get("rules_content_sha256") == first.get("rules_content_sha256"),
                f"{root} 分片输入被修改，槽位 {slot['slot_id']}")
    require(first is not None and isinstance(first.get("rules"), dict) and "mdf" in first["rules"], f"{root} 分片集合不符")
    current = ctx["rules"]
    if digest(current) == first.get("rules_content_sha256"):
        return current
    saved_mdf, current_mdf = first["rules"]["mdf"], current["mdf"]
    trimmed = remaining_rules(current_mdf) if ctx.get("hub_overhead") else current_mdf
    if saved_mdf in (current_mdf, trimmed):
        rules = current
    else:
        require("## 执行边界" in current_mdf and "## 执行边界" in saved_mdf, f"{root} 分片输入被修改")
        rules = dict(current, mdf=current_mdf.split("## 执行边界", 1)[0] + "## 执行边界" + saved_mdf.split("## 执行边界", 1)[1])
    require(digest(rules) == first.get("rules_content_sha256"), f"{root} 分片输入被修改")
    overhead = (saved["plan"].get("size") or {}).get("fixed_overhead_bytes")
    require(overhead is None or serialized(rules) == overhead, f"{root} 审查计划或快照漂移")
    return rules


def verify_existing_pack(repo: Path, root: Path, ctx: dict, record: dict, *, session: EvidenceSession | None = None,
                         checked: dict | None = None, historical: bool = False, check_artifacts: bool = False,
                         run_dir: Path | None = None) -> None:
    """校验已落盘 plan、切换绑定、分片、索引与（可选）当前阶段回执/边界文件。"""
    from . import local_context

    plan = record["plan"]
    if check_artifacts:
        require(not any(p.is_symlink() for p in root.rglob("*")), f"派发输入不得含 symlink {root}")
    saved = read_recorded_json(root / "plan.json", session, consumer="plan_file")
    require(json_equal(record, saved), f'{root} 审查计划或快照漂移，轮次 {plan["round_number"]}，规则 {plan["rules_sha256"]}')
    ctx["rules"] = recorded_creation_rules(root, ctx, saved, session)
    if plan.get("abandoned"):
        switch_body = read_recorded_json(root.parent / ".review-switch.json", session, consumer="preserved_switch")
        expected_switch = dict(abandoned=plan["abandoned"], plan_sha256=record["plan_sha256"], record_sha256=digest(record))
        require(json_equal(switch_body, expected_switch), "完整轮切换依据不符，请恢复原件")
    if plan["dirty"]:
        packet_files.dirty_layers(repo, root, ctx)
        if run_dir is not None:
            # 暂存目录只存放原件，dirty 分片中的 run_dir 绑定最终派发位置。
            ctx["run_dir"] = str(run_dir)
    ctx["packets"] = {}
    for slot in plan["slots"]:
        key = slot["slot_id"]
        expected_packet = local_context.shard_packet(repo, ctx, slot, checked=checked)
        with validate_before_stamps(session) as pending:
            actual_shard = read_recorded_json(root / f"shard-{key}.json", session, consumer="shard_files", pending_stamps=pending)
            ctx["packets"][key] = expected_packet
            require(json_equal(actual_shard, expected_packet), f'{root} 分片输入被修改，槽位 {key}')
    packet_files.index_files(root, ctx)
    index_files, shard_files = sorted(root.glob("index-*.json")), sorted(root.glob("shard-*.json"))
    if session is not None:
        session.record_dir_identity(root, consumer="plan_file")
        for idx in index_files:
            session.record_file(idx, consumer="shard_files")
        session.record_dir_members(root, "index-*.json", [p.name for p in index_files], consumer="shard_files")
        session.record_dir_members(root, "shard-*.json", [p.name for p in shard_files], consumer="shard_files")
    if record["review_snapshot"] or record["delivery"]:
        require(set(shard_files) == {root / f"shard-{key}.json" for key in ctx["packets"]}, "分片集合不符")
    if record["review_snapshot"] and not historical:
        attempt.check_binding(repo, root, record)
    if check_artifacts:
        verify_existing_artifacts(repo, root, ctx, record=record, session=session, checked=checked)


def prepare_layer(repo: Path, root: Path, request: dict, context_file: str | None = None, *,
                  session: EvidenceSession | None = None, saved: dict | None = None, historical: bool = False,
                  original: Path | None = None, direct_parent: tuple[dict, dict] | None = None,
                  pure_memo: dict[Any, Any] | None = None,
                  recheck_parent: RecheckParent | None = None,
                  parent_summary_out: list[tuple[Path, dict[str, Any]]] | None = None) -> tuple[dict, dict]:
    """单层非递归归约：消费已验 direct_parent 或从原生来源独立选父并生成 (ctx, record)。"""
    from . import local_context

    original = original or root
    checked = pure_memo.setdefault(root, {}) if pure_memo is not None else None
    if session is not None:
        session.record_git_attributes(consumer="git_facts")
    stamp = saved["snapshot_digest"] if historical else (session.live_snapshot(lambda: snapshot(repo), consumer="entry") if session is not None else snapshot(repo))

    anchor = delivery = parent = prior = data = None
    if context_file:
        ctx = local_context.fixed_context(repo, context_file)
    else:
        extra, bindings, abandoned = {}, {}, None
        data = delivery_of(repo)
        if data:
            delivery = attempt.identity(repo, data)
        if request["against"]:
            request = dict(request, against=sha(repo, request["against"]))
        frozen = request["frozen"]
        active = attempt.active(repo, data) if frozen is not None and not historical else None
        snap = saved.get("review_snapshot") if historical else (active[1]["review_snapshot"] if active else None)
        if data and not snap and root.name != "repair" and (not request["against"] or request["single"] or root.name == "next"):
            if saved:
                anchor = saved["parent"]
            else:
                pointer = history.instance_pointer(repo, data)
                from .rechecks import last_parent
                anchor = last_parent(repo, data, pointer) if pointer else None
        if request.get("verify_recheck") and not historical and not saved:
            from .rechecks import guard_dispatch
            guard = guard_dispatch(repo, root, request, data)
            request = dict(request, purpose="verify_recheck", identity=delivery, left=guard["left"],
                           head=guard["head"], parent_sha256=guard["parent_sha256"])
        if recheck_parent is not None:
            # 仅本次链中紧邻的 Recheck 根可消费上一层的结果。repair 仍须按自己的父轮验权。
            require(historical and not snap and request.get("verify_recheck") and request["single"] and frozen is None
                    and request["against"] == saved["left"] and json_equal(request.get("identity"), delivery)
                    and json_equal(anchor, recheck_parent.anchor)
                    and request.get("parent_sha256") == digest(anchor.get("link") or anchor), "Recheck 历史前缀不符")
            parent, prior = recheck_parent.record, recheck_parent.report
            bindings.update(recheck_parent.bindings)
            extra = dict(previous=prior, prior_plan=parent["plan"])
        elif snap:
            left = snap["base"]
            anchor = saved["parent"] if historical else history.predecessor(repo, data, left, current=snap)
            if anchor and "replaced" in anchor:
                replaced_plan = read_recorded_json(Path(anchor["last"]) / "plan.json", session, consumer="integration_bound")
                require(ancestor(repo, replaced_plan["head"], snap["head"]), "被替换轮次不在本次历史中")
            if anchor:
                require(root.name == "next", "须从上轮已验目录的 next 派发")
                observed = history.Evaluation()
                with observed.reading():
                    parent, prior, verified = history.verify_parent(repo, root.parent, anchor, left, data, proofs=(snap or {}).get("material_proofs"), frozen=snap)
                extra = dict(previous=prior, prior_plan=parent["plan"], history_verified=verified)
                if observed.nodes:
                    extra["observed"] = observed
            else:
                require(root.name not in ("repair", "next"), "缺少必需父轮")
                history.manual_baseline(repo, data, left)
        elif anchor:
            require(original.name == "next", "须从本实例上轮已验目录的 next 派发")
            from .rechecks import parent_checked
            left = request["against"] or parent_checked(anchor, anchor)
            binding_plan = saved["plan"] if saved and request["against"] else None
            proofs = (saved.get("review_snapshot") or {}).get("material_proofs") if historical else None
            parent, prior, _ = history.verify_parent(repo, root.parent, anchor, left, data, proofs=proofs,
                                                     prefix=historical and request.get("verify_recheck"),
                                                     frozen=binding_plan, bindings=bindings)
            if request["force"] and not request["against"] and not request["single"]:
                from .preservation import replacement
                prior, abandoned = replacement(repo, root, data, anchor, prior, saved)
            extra = dict(previous=prior, prior_plan=parent["plan"])
        elif root.name in ("repair", "next"):
            parent_saved = read_recorded_json(root.parent / "plan.json", session, consumer="repair")
            from .rechecks import is_recheck
            recheck_chain = is_recheck(parent_saved)
            if direct_parent is not None:
                parent, prior = direct_parent
                require(root.name == "repair" and json_equal(parent_saved, parent), "修复父轮已变化")
            elif root.name == "repair" and not historical and not saved:
                if parent_summary_out is not None:
                    parent, prior, pending = local_context.repair_parent_deferred(repo, root.parent, data)
                    if pending is not None:
                        parent_summary_out.append(pending)
                else:
                    parent, prior = local_context.repair_parent(repo, root.parent, data)
            else:
                parent, prior = local_context.verify_run(repo, root.parent, historical=True, original=original.parent)
            if root.name == "repair":
                require(request["against"] == parent["head"] and request["single"] and frozen is None, "修复窗须从上轮 HEAD 增量复审")
                if delivery:
                    from .recovery import binding
                    extra["recovery"] = binding(repo, root.parent, str(original.parent), parent, prior, saved)
                if recheck_chain:
                    owner = root.parent
                    while owner.name == "repair":
                        owner = owner.parent
                    initial = read_recorded_json(owner / "plan.json", session, consumer="recheck_link")
                    request = dict(request, purpose="verify_recheck", identity=initial["request"].get("identity") or delivery,
                                   parent_sha256=initial["plan"].get("recheck", {}).get("parent_sha256"))
            else:
                from mdf_core.workspace.clear_commits import load
                base = saved["prior_clear"] if historical else (
                    session.live_clear("code_review", lambda: load(repo, "code_review"), consumer="prepare.next")
                    if session is not None else load(repo, "code_review")
                )
                left = request["against"] or base
                require(left and (parent["head"] == left or local_context.closing_only(repo, parent["head"], left)), "历史报告未覆盖本轮左端点")
            extra.update(previous=prior, prior_plan=parent["plan"])

        ctx = local_context.local(
            repo, **request, **extra, ref=saved["head"] if historical else None, anchor=anchor,
            bound_plan=saved["plan"] if saved else None, prior_clear=saved["prior_clear"] if historical else None,
            saved=saved if historical else None, planned=checked, repair=bool(delivery and original.name == "repair"),
        )
        if root.name == "repair":
            ctx["repair_parent"] = parent
            switched = parent["plan_sha256"] if parent["plan"].get("abandoned") else parent["plan"].get("switch_root_sha256")
            if switched:
                plan = ctx["review_plan"]
                plan.pop("plan_sha256")
                plan["switch_root_sha256"] = switched
                plan["plan_sha256"] = digest(plan)
            if not historical:
                owner = root.parent
                while owner.name == "repair":
                    owner = owner.parent
                initial = read_recorded_json(owner / "plan.json", session, consumer="integration_bound")
                if initial.get("review_snapshot"):
                    attempt.check_binding(repo, owner, initial)
        if snap:
            require(json_equal(ctx["review_snapshot"], snap), "待验合流快照发生变化")
        if anchor:
            plan = ctx["review_plan"]
            plan.pop("plan_sha256")
            plan.update(bindings)
            if abandoned:
                require(plan.get("rule_diffs") or plan.get("policy_diffs"), "转完整轮须实际审查规则变化")
                plan["abandoned"] = abandoned
                for item in abandoned["failures"]:
                    edge = item["edge"]
                    if not any(e["boundary_id"] == edge["boundary_id"] for e in plan["boundaries"]):
                        plan["boundaries"].append(dict(edge, boundary_id="old-" + digest(item), previous_check=item["check"]))
            plan["parent_receipts_sha256"] = anchor.get("verification", anchor)["receipts_sha256"]
            if "replaced" in anchor:
                plan["superseded_sha256"] = anchor["replaced"]["evidence_sha256"]
            plan["plan_sha256"] = digest(plan)

    ctx["snapshot_digest"] = stamp
    plan = ctx["review_plan"]
    if saved and plan.get("rules_sha256") == saved["plan"].get("rules_sha256"):
        saved_overhead = (saved["plan"].get("size") or {}).get("fixed_overhead_bytes")
        if saved_overhead is not None and plan.get("size", {}).get("fixed_overhead_bytes") != saved_overhead:
            plan["size"] = dict(plan["size"], fixed_overhead_bytes=saved_overhead)
            plan.pop("plan_sha256", None)
            plan["plan_sha256"] = digest(plan)
    if saved and "rules" in saved:
        ctx["rules"] = saved["rules"]
    if not context_file:
        ctx["hub_overhead"] = local_context.review_overhead(repo, root, delivery, data["slug"] if data else "", plan, stamp)
    prior_clear = None if ctx.get("review_snapshot") or (request["single"] and request["against"]) else ctx.get("clear_commit")
    record = dict(delivery=delivery, review_snapshot=ctx.get("review_snapshot"), parent=anchor, plan=plan, request=request,
                  prior_clear=prior_clear, context_file=context_file, context_sha256=ctx.get("context_sha256"),
                  snapshot_digest=stamp, left=plan["left"], head=plan["head"], rules_sha256=plan["rules_sha256"],
                  plan_sha256=plan["plan_sha256"], dirty=plan["dirty"])
    if plan.get("mode") != "skip" and (not saved or "rules" in saved):
        record["rules"] = ctx["rules"]
    if delivery and not context_file:
        complete = not (request["against"] or request["single"] or request["frozen"])
        if root.name == "repair":
            record["complete_history"] = parent.get("complete_history", False)
            if parent.get("review_snapshot") or parent.get("integration_repair"):
                record["integration_repair"] = True
                record["history_verified"] = parent["plan"].get("history_verified", parent.get("history_verified", False))
        elif complete:
            ctx["target_ref_oids"] = saved["target_ref_oids"] if saved else attempt.inputs(repo, data, {}, plan["head"])
            record["target_ref_oids"] = ctx["target_ref_oids"]
            record["complete_history"] = (plan["left"] == delivery["start"] or not ctx["clear_commit"] or request["force"]
                                          or ctx["rules_changed"] or (original.name == "next" and parent.get("complete_history", False)))
    if saved:
        verify_existing_pack(repo, root, ctx, record, session=session, checked=checked, historical=historical, check_artifacts=False)
    return ctx, record


def verify_prepared_layer(repo: Path, root: Path, ctx: dict, record: dict, *, session: EvidenceSession | None = None,
                          historical: bool, aggregate: bool = False, write_summary: bool = True, writing: bool = False,
                          checked: dict | None = None, repair_validated: bool = False) -> tuple[dict, dict, tuple[Path, dict[str, Any]] | None]:
    """核验单层全部回执、边界与裁定；write_summary=False 时只读返回 pending_summary。"""
    from . import local_context

    require(record["plan"]["mode"] != "skip", "跳过的轮次不得推进 clear")
    reviewers, boundary = local_context.boundary_input(repo, root, ctx, checked=checked)
    reports = root / "reports"
    require(not reports.is_symlink() and reports.is_dir(), f"{reports} 回执目录缺失，请恢复原件")
    expected = {row["slot_id"] for row in reviewers}
    result = packet_files.boundary_result(root, ctx, boundary, expected, aggregate)
    if "repair_parent" in ctx and not repair_validated:
        local_context.validate_repair(repo, ctx["repair_parent"], ctx["previous_report"], record)

    summary = reports / "boundary.json"
    require(not summary.is_symlink(), f"{summary} 不得为 symlink")
    missing = bool(aggregate and boundary and len(boundary[1]) > 1 and not summary.exists())
    report_files = sorted(reports.glob("*.json"))
    require(not any(p.is_symlink() for p in report_files), f"派发输入不得含 symlink {reports}")
    require({p.stem for p in report_files} == (expected - {"boundary"} if missing else expected), "回执与本轮槽位不符")
    if session is not None:
        boundary_files = sorted(root.glob("boundary-*.json"))
        for file in (*boundary_files, *report_files):
            session.record_file(file, consumer="receipt_files")
        session.record_dir_members(root, "boundary-*.json", [p.name for p in boundary_files], consumer="receipt_files")
        session.record_dir_members(reports, "*.json", [p.name for p in report_files], consumer="receipt_files")
        if missing:
            session.record_absence("file_absent", str(summary), consumer="receipt_files")

    receipts(ctx, reviewers, result, checked=checked)
    pending_summary: tuple[Path, dict[str, Any]] | None = None
    wrote_summary = False
    if missing:
        sealed = dict(result, packet_sha256=boundary[0]["packet_sha256"])
        if write_summary:
            local_context.write(summary, sealed)
            wrote_summary = True
            if session is not None:
                session.invalidate_live()
        else:
            pending_summary = (summary, sealed)

    own = set((ctx.get("previous_report") or {}).get("local_commits", ()))
    if historical and "target_ref_oids" in record:
        from .git_evidence import reachable
        own.update(reachable(repo, "--no-merges", record["head"], "--not", record["delivery"]["start"], *record["target_ref_oids"].values()))
    if record["review_snapshot"]:
        own.update(record["plan"]["integration"]["own_commits"])
    report = dict(reviewers=reviewers, boundary_review=result, local_commits=sorted(own))
    verdicts.replay(root, ctx, record, report, writing=writing, pending_summary=pending_summary)

    if session is not None and not wrote_summary:
        edge_coords = dict(left=record["left"], head=record["head"], dirty=record["dirty"])
        if "repair_parent" in ctx:
            session.record_edge("repair", str(root), str(root.parent), **edge_coords)
        else:
            session.record_edge("full_root", str(root), str(root.parent) if record.get("parent") else None, **edge_coords)
    return record, report, pending_summary


def replay_layer(repo: Path, root: Path, saved: dict, *, session: EvidenceSession | None, historical: bool,
                 aggregate: bool = False, write_summary: bool = False, writing: bool = False,
                 original: Path | None = None, direct_parent: tuple[dict, dict] | None = None,
                 pure_memo: dict[Any, Any] | None = None, recheck_parent: RecheckParent | None = None) -> LayerOutcome:
    ctx, record = prepare_layer(repo, root, saved["request"], None, session=session, saved=saved, historical=historical,
                                original=original, direct_parent=direct_parent, pure_memo=pure_memo, recheck_parent=recheck_parent)
    checked = pure_memo.get(root) if pure_memo is not None else None
    record, report, pending = verify_prepared_layer(repo, root, ctx, record, session=session, historical=historical,
                                                    aggregate=aggregate, write_summary=write_summary, writing=writing, checked=checked)
    return LayerOutcome(root=root, ctx=ctx, record=record, report=report, pending_summary=pending)


def replay_repair_ancestry(repo: Path, folder: Path, *, session: EvidenceSession | None = None, historical: bool = False,
                           aggregate: bool = False, write_summary: bool = True, writing: bool = False,
                           original: Path | None = None, pure_memo: dict[Any, Any] | None = None,
                           recheck_parent: RecheckParent | None = None) -> LayerOutcome:
    """线性前向归约 owner -> ... -> folder，替代旧递归 prepare_run/verify_run 回调。"""
    active = session or current_session(repo)
    chain = discover_repair_chain(folder, session=active)
    orig_chain = discover_repair_chain(original, session=None) if original is not None else chain
    require(len(orig_chain) == len(chain), "原目录与保全层深度不符")

    parent_pair, last_outcome = None, None
    total = len(chain)
    for idx, (layer_dir, orig_dir) in enumerate(zip(chain, orig_chain)):
        is_leaf = idx == total - 1
        saved = _saved_layer(layer_dir, active, consumer="repair" if idx else "full_root")
        last_outcome = replay_layer(
            repo, layer_dir, saved, session=active,
            historical=historical if is_leaf else True,
            aggregate=aggregate if is_leaf else False,
            write_summary=write_summary if is_leaf else False,
            writing=writing if is_leaf else False,
            original=orig_dir, direct_parent=parent_pair, pure_memo=pure_memo,
            recheck_parent=recheck_parent if idx == 0 else None,
        )
        parent_pair = (last_outcome.record, last_outcome.report)
    assert last_outcome is not None
    return last_outcome


def _check_parent_stat_drift(repo: Path, layer: LayerOutcome, session: EvidenceSession) -> None:
    """推进直接子层前仅对本层受影响原件做 O(1) lstat；若被改写则按父优先重核本层，其余交由 Pass B。"""
    if not session.stat_drifted_files(layer.root):
        return
    saved_now = read_json(layer.root / "plan.json")
    require(json_equal(saved_now, layer.record),
            f'{layer.root} 审查计划或快照漂移，轮次 {layer.record["plan"]["round_number"]}，规则 {layer.record["plan"]["rules_sha256"]}')
    for slot in layer.record["plan"]["slots"]:
        key = slot["slot_id"]
        require(json_equal(read_json(layer.root / f"shard-{key}.json"), layer.ctx["packets"][key]),
                f"{layer.root} 分片输入被修改，槽位 {key}")
    # receipt 和裁定也读取隐式会话。让原件按业务顺序报错，避免旧指纹先拦截。
    with pause_session():
        verify_prepared_layer(repo, layer.root, layer.ctx, layer.record, session=None, historical=True,
                              aggregate=False, write_summary=False, checked=None, repair_validated=True)
    require(False, f"{layer.root} 审查计划或快照漂移")


def _check_pass_b_layer_drift(layer_root: Path, session_b: EvidenceSession, pass_a_files: dict[str, Any] | None) -> None:
    """Pass B 真实重读单层后，按本层文件指纹内存比对 Pass A，避免前序层 mtime 漂移拖到子层。"""
    if pass_a_files is None:
        return
    prefix = str(layer_root) + os.sep
    child_prefix = str(layer_root / "repair") + os.sep
    next_prefix = str(layer_root / "next") + os.sep
    for raw_path, actual in session_b._files.items():
        if raw_path.startswith(prefix) and not raw_path.startswith(child_prefix) and not raw_path.startswith(next_prefix):
            expected = pass_a_files.get(raw_path)
            if expected is not None:
                require(actual == expected, "审查计划或快照漂移")


def _require_no_unregistered_next(folder: Path, session: EvidenceSession, *, consumer: str) -> None:
    """核对当前待发布链各层不存在未登记 next 后继或 next/recheck.json，并记录显式否定事实。"""
    nxt = folder / "next"
    require(not nxt.is_symlink(), f"{nxt} 不得为 symlink")
    if nxt.exists():
        marker = nxt / "recheck.json"
        if marker.is_symlink() or marker.exists():
            require(False, "末端 next 留有未计入的验收标记")
        require(False, f"{folder} 已有未登记后继，须原入口续办")
    session.record_absence("no_next", str(nxt), consumer=consumer)


def _record_objects(repo, data, parent, left, head, root_head):
    """本轮已选出的固定端点只提供读取位置，计划、历史和每条边仍按原顺序实核。"""
    from mdf_core.workspace.gitutil import prefetch_review_objects

    if not data:
        return
    endpoints = [root_head]
    if parent:
        links = parent.get("rechecks", [])
        if not isinstance(links, list) or not all(isinstance(link, dict) for link in links):
            return
        endpoints.append(parent.get("head"))
        endpoints.extend(link.get("head") for link in links)
    refs = [data["start_commit"], left, head, *endpoints]
    if not all(is_oid(ref) for ref in refs):
        return
    policies = {ref: (None, ".mdf/manifest.yaml") for ref in refs}
    modules = {}
    ledger = f"changes/unreleased/{data['slug']}/delivery.json"
    for ref in [head, *endpoints]:
        policies[ref] = (None, ".mdf/manifest.yaml", "AGENTS.md")
        modules[ref] = (".mdf/modules.yaml", ledger) if ref != head else (".mdf/modules.yaml",)
    return prefetch_review_objects(repo, policies, modules)


def replay_chain(repo: Path, root: Path, *, left: str, head: str, expected_pointer: Any = UNSET, expected_clear: Any = UNSET,
                 session: EvidenceSession, aggregate_leaf: bool = True, write_summary: bool = False,
                 pure_memo: dict[Any, Any] | None = None, layer_hook: Callable[[LayerOutcome], Any] | None = None,
                 _pass_a_files: dict[str, Any] | None = None) -> ChainOutcome:
    """单轮（A 或 B）内完整正向归约 root -> repair* -> leaf，不做前缀回放。"""
    from . import local_context
    from .rechecks import last_parent

    repo_dir = Path(repo).resolve()
    root_dir = local_context.destination(repo_dir, root)
    require(not Path(root).is_symlink() and not root_dir.is_symlink(), f"{root} 不得为 symlink")
    session.record_dir_identity(root_dir.parent, consumer="entry", include_mtime=False)
    session.record_dir_identity(root_dir, consumer="full_root")
    session.record_git_attributes(consumer="git_facts")

    require(session.live_clean(lambda: git_is_clean(repo_dir), consumer="entry") and sha(repo_dir, "HEAD") == head, "审查计划或快照漂移")
    from mdf_core.workspace import clear_commits
    clear = session.live_clear("code_review", lambda: clear_commits.load(repo_dir, "code_review"), consumer="entry")
    if expected_clear is not UNSET and clear != expected_clear:
        raise local_context.ClearChangedError()
    data = delivery_of(repo_dir)
    delivery = attempt.identity(repo_dir, data) if data else None
    pointer = history.instance_pointer(repo_dir, data) if data else None
    if expected_pointer is not UNSET:
        require(json_equal(pointer, expected_pointer), "完整交付父轮已变化或断链")
    expected_parent = last_parent(repo_dir, data, pointer) if pointer and data else pointer

    saved = _saved_layer(root_dir, session, consumer="full_root")
    require(json_equal(saved["parent"], expected_parent), "完整交付父轮已变化或断链")

    first_repair = root_dir / "repair"
    require(not first_repair.is_symlink(), "修复目录不能是 symlink")
    has_child = first_repair.exists()
    if not has_child:
        session.record_absence("no_repair", str(first_repair), consumer="full_root")

    batch_error = _record_objects(repo_dir, data, expected_parent, left, head, saved["head"])
    if isinstance(batch_error, ReviewFrameError):
        batch_error = batch_error.defer(repo_dir)
    if session.phase == "A":
        current = local_context.verify_run(
            repo_dir, root_dir, historical=saved["head"] != head, aggregate=aggregate_leaf and not has_child,
            write_summary=write_summary, prefix=pure_memo, return_outcome=True,
        )
    else:
        current = replay_layer(repo_dir, root_dir, saved, session=session, historical=saved["head"] != head,
                               aggregate=aggregate_leaf and not has_child, write_summary=write_summary, pure_memo=pure_memo)
        _check_pass_b_layer_drift(root_dir, session, _pass_a_files)
    request = current.record["request"]
    require(current.record["left"] == left, "左端点已变化")
    require(not request["against"] and not request["single"] and request["frozen"] is None, "局部审查不得推进 clear")
    _require_no_unregistered_next(root_dir, session, consumer="full_root")
    if layer_hook is not None:
        layer_hook(current)

    layers, folder = [current], root_dir
    while current.record["head"] != head:
        prev_head = current.record["head"]
        require(ancestor(repo_dir, prev_head, head) and not rule_changes(repo_dir, prev_head, head, False), "修复窗历史或规则变化")
        next_dir = folder / "repair"
        require(not next_dir.is_symlink(), "修复目录不能是 symlink")
        if local_context.closing_only(repo_dir, prev_head, head) and not next_dir.exists():
            session.record_absence("no_repair", str(next_dir), consumer="repair")
            break
        _check_parent_stat_drift(repo_dir, current, session)
        saved_child = _saved_layer(next_dir, session, consumer="repair")
        session.record_dir_identity(next_dir, consumer="repair")
        tip = saved_child["head"]
        require(tip != prev_head and ancestor(repo_dir, prev_head, tip) and ancestor(repo_dir, tip, head), "修复窗端点不符")
        grandchild = next_dir / "repair"
        require(not grandchild.is_symlink(), "修复目录不能是 symlink")
        child_has_next = grandchild.exists()
        if not child_has_next:
            session.record_absence("no_repair", str(grandchild), consumer="repair")
        if session.phase == "A":
            child = local_context.verify_run(
                repo_dir, next_dir, historical=tip != head, aggregate=aggregate_leaf and not child_has_next,
                write_summary=write_summary, direct_parent=(current.record, current.report),
                prefix=pure_memo, return_outcome=True,
            )
        else:
            child = replay_layer(repo_dir, next_dir, saved_child, session=session, historical=tip != head,
                                 aggregate=aggregate_leaf and not child_has_next, write_summary=write_summary,
                                 direct_parent=(current.record, current.report), pure_memo=pure_memo)
            _check_pass_b_layer_drift(next_dir, session, _pass_a_files)
        require(child.record["left"] == prev_head and child.record["head"] == tip, "修复窗端点不符")
        _require_no_unregistered_next(next_dir, session, consumer="repair")
        if layer_hook is not None:
            layer_hook(child)
        layers.append(child)
        current, folder = child, next_dir

    tail_repair = folder / "repair"
    require(not tail_repair.is_symlink() and not tail_repair.exists(), "修复链末端与 HEAD 不符")
    session.record_absence("no_repair", str(tail_repair), consumer="repair" if len(layers) > 1 else "full_root")
    verdicts.require_pass(current.report)
    # 不能归属到具体对象或尚未消费的错误仍须在发布前拒绝。
    if batch_error:
        raise MDFError(batch_error, code="command_failed")
    session.record_edge("entry", str(root_dir), None, head=head)
    return ChainOutcome(
        layers=tuple(layers), leaf_dir=folder, leaf_record=current.record, leaf_report=current.report,
        expected_parent=expected_parent, pointer=pointer, delivery=delivery, pending_summary=current.pending_summary,
    )


def verify_chain_two_pass(repo: Path | str, root: Path | str, *, left: str, head: str, expected_pointer: Any = UNSET, expected_clear: Any = UNSET,
                          aggregate_leaf: bool = True, before_pass_b: Callable[[], Any] | None = None,
                          layer_hook: Callable[[LayerOutcome], Any] | None = None, entry_reads: bool = False) -> TwoPassChainOutcome:
    """只读两轮独立取证：Pass A 与 Pass B 各自独立发现、选父、验权与回放，绝不暴露会话。"""
    repo_dir = Path(repo).resolve()
    root_dir = Path(root)
    pure_memo: dict[Any, Any] = {}

    # 仅普通 Record 的入口与 A 属于同一只读阶段。B、恢复和幂等复核独立读取。
    with EvidenceSession(repo_dir, phase="A", two_pass=True, entry_reads=entry_reads) as session_a:
        pass_a = replay_chain(repo_dir, root_dir, left=left, head=head, expected_pointer=expected_pointer, expected_clear=expected_clear,
                              session=session_a, aggregate_leaf=aggregate_leaf, write_summary=False,
                              pure_memo=pure_memo, layer_hook=layer_hook)
        session_a.assert_obligations()

    if before_pass_b is not None:
        before_pass_b()

    with EvidenceSession(repo_dir, phase="B", two_pass=True) as session_b:
        pass_b = replay_chain(repo_dir, root_dir, left=left, head=head, expected_pointer=expected_pointer, expected_clear=expected_clear,
                              session=session_b, aggregate_leaf=aggregate_leaf, write_summary=False,
                              pure_memo=pure_memo, layer_hook=None, _pass_a_files=session_a._files)
        session_b.assert_obligations()
        originals = session_b.export_originals(head=head, delivery=pass_b.delivery)

    require(
        pass_b.leaf_dir == pass_a.leaf_dir
        and json_equal(pass_b.pointer, pass_a.pointer)
        and json_equal(pass_b.expected_parent, pass_a.expected_parent)
        and json_equal(pass_b.delivery, pass_a.delivery)
        and json_equal(pass_b.leaf_record, pass_a.leaf_record)
        and json_equal(pass_b.leaf_report, pass_a.leaf_report)
        and json_equal(pass_b.pending_summary, pass_a.pending_summary)
        and len(pass_b.layers) == len(pass_a.layers)
        and all(b.root == a.root and json_equal(b.record, a.record) for a, b in zip(pass_a.layers, pass_b.layers)),
        "审查计划或快照漂移",
    )
    require_same_evidence(session_a, session_b, exact=True, message="审查计划或快照漂移")
    return TwoPassChainOutcome(
        pass_a=pass_a, pass_b=pass_b, leaf_dir=pass_b.leaf_dir, leaf_record=pass_b.leaf_record,
        leaf_report=pass_b.leaf_report, pointer=pass_b.pointer, delivery=pass_b.delivery,
        pending_summary=pass_b.pending_summary, _originals=originals,
    )


def reverify_redispatch(repo: Path, raw: Path, root: Path, location: list, request: dict, context_file: str | None, *,
                        pass_a_session: EvidenceSession, pass_a_record: dict, pending: tuple[Path, dict] | None = None,
                        pure_memo: dict[Any, Any] | None = None) -> tuple[dict, dict]:
    """同请求重派的独立 Pass B 复核入口（兼作 Astra A→B 故障注入锚点）。"""
    from . import local_context
    from .rechecks import protect_write

    with EvidenceSession(repo, phase="B", two_pass=True, staging_parent=root.parent) as session_b:
        session_b.record_git_attributes(consumer="git_facts")
        require(local_context.dispatch_location(repo, raw, root) == location, f"{root} 派发期间目录变化")
        protect_write(root)
        data = delivery_of(repo)
        require(json_equal(attempt.identity(repo, data) if data else None, pass_a_record["delivery"]), "派发期间交付或合流尝试变化")
        current_active = attempt.active(repo, data) if data else None
        if pending is not None:
            require(json_equal(current_active, pending), "派发期间合流尝试变化")
            attempt.check_binding(repo, root, pass_a_record)
        else:
            require(not current_active or root.name == "repair", "请按在途合流原请求续办")
        ctx_b, record_b = prepare_layer(repo, root, request, context_file, session=session_b, saved=None, historical=False, pure_memo=pure_memo)
        require(json_equal(record_b, pass_a_record), "审查计划或快照漂移")
        checked = pure_memo.get(root) if pure_memo is not None else None
        verify_existing_pack(repo, root, ctx_b, record_b, session=session_b, checked=checked, historical=False, check_artifacts=True)
        require(not (root / "repair").exists() and not (root / "repair").is_symlink(), f"{root} 已有后继，须原入口续办")
        require(not (root / "next").exists() and not (root / "next").is_symlink(), f"{root} 已有后继，须原入口续办")
        session_b.record_absence("no_repair", str(root / "repair"), consumer="redispatch_target")
        session_b.record_absence("no_next", str(root / "next"), consumer="redispatch_target")
        session_b.record_edge(
            "redispatch_target", str(root), str(root.parent),
            left=record_b["left"], head=record_b["head"], dirty=record_b["dirty"],
        )
        session_b.assert_obligations()
        require_same_evidence(pass_a_session, session_b, exact=True, message="审查计划或快照漂移")
        originals = session_b.export_originals(head=record_b["head"], delivery=record_b["delivery"])

    # 返回前从真实磁盘与活态 Git 复核关键原件、外部日志、clear、绑定位置与工作区快照，避免 B 末段漂移逃逸。
    verify_originals(repo, originals, require_clean=not record_b["dirty"], message="返回前关键原件已变化")
    require(snapshot(repo) == record_b["snapshot_digest"], "落盘期间快照漂移")
    require(local_context.dispatch_location(repo, raw, root) == location, f"{root} 派发期间目录变化")
    protect_write(root)
    if pending is not None:
        attempt.check_binding(repo, root, record_b)
    return ctx_b, record_b
