"""deliver intent 的持续推进、subagent 分派与 worktree 核验约束。"""
from conftest import skill_dir
from mdf_test_support import *  # noqa: F403


def workflow(name):
    return (skill_dir("mdf") / "references" / f"{name}.md").read_text()


def deliver_contract():
    return workflow("deliver") + workflow("deliver-policy")


def test_deliver_continues_within_scope_and_preserves_evidence():
    text = deliver_contract()
    for rule in (
        "只完成当前一个交付", "阶段完成 ─", "2 Select",
        "不结束 deliver", "需要用户决定时暂停", "已有有效确认继续适用",
        "步骤 5 必须取得 close-out 的实际成功结果", "不会被 close-out 删除的主 worktree",
        "不重放已经发生的发布操作", "release/hotfix 包含 publish 的 tag 与发版推送",
        "角色已集成并清理时读取 owner 的两路证据",
        "尚未存在本次交付时委托", "references/start.md",
        "不可恢复的死硬阻塞仍停止", "位置参数至多一个", "自动分辨",
        "已有在途交付则报告错误并停止", "不续办、不重新 start",
        "不 start、不改绑", "记入本次剩余开发工作",
                "--qa-strategy", "--dev-strategy", "--review-strategy",
        "--design-model", "--design-review-model", "--write-tests-model", "--implement-model", "--code-review-model",
        "--roster", "已有交付再带 `--roster` 则停止", "原样转交细项",
        "不得把其他 intent 的模型写入本路任务",
        "口语描述", "可多个模型", "现场解析",
    ):
        assert rule in text
    for name, key in (
        ("write-tests", "write-tests"),
        ("implement", "implement"),
        ("code-review", "code-review"),
    ):
        body = workflow(name)
        assert f"含 `{key}`" in body
        assert "不得写入其他 intent 的模型" in body
        assert "按口语描述现场解析" in body
        assert "可多个模型" in body
    assert "不新增 deliver CLI、交付阶段 gate 或统一 workflow 状态文件" in text
    for name in ("start", "design", "write-tests", "implement", "converge", "code-review", "close-out"):
        assert f"references/{name}.md" in text
    for name in ("start", "design", "write-tests", "implement", "converge", "code-review"):
        assert "deliver 内部委托时完成后返回调用方" in workflow(name)
    assert "非 yolo 须先取得本 intent 的独立用户确认" in workflow("close-out")
    assert "低 confidence 返回 deliver 步骤 6" in workflow("close-out")
    assert "yolo 无 confidence 限制" in workflow("close-out")
    assert "直接执行本步骤" in workflow("close-out")
    assert "不得将普通 next 自动升级为 deliver" in workflow("next")
    help_text = workflow("help")
    assert "$mdf deliver" in help_text
    assert "$mdf deliver --stop-at close-out" in help_text
    assert "$mdf deliver --yolo" in help_text
    assert "$mdf deliver prp-0001" in help_text


def test_deliver_until_is_exclusive_and_checked_before_every_dispatch():
    text = deliver_contract()
    for rule in (
        "`--until <intent>` 与 `--stop-at <intent>` 是同一个 option",
        "exclusive，不执行该 intent", "默认 local 与 PR mode 均无截止点，直到交付的最后一个阶段完成",
        "先核 until，再核本节确认；被截止的 intent 不询问、不执行",
        "`--yolo` 未显式指定 until 时无截止点；显式 until 仍生效",
        "缺值、未知 intent、重复指定", "写入或 start 之前完成解析",
        "多词 intent 须作为单个值传入", "不适用该路径的 intent 报参数错误",
        "可选阶段未启用时仍保留其顺序位置", "每次 Select、内部委托和并行分派前先核边界",
        "until implement 时可完成 write-tests，不启动 implement",
        "人工与 adhoc 的替代选择表同样受边界约束",
        "已到或超过截止点则只核验并报告", "until start 时仅解析与只读检查",
        "到 until 仅表示本次范围完成，不声称交付已收口",
        "不勾选被排除 intent", "不自动调用 next 或另开 deliver 越过截止点",
    ):
        assert rule in text
    table = text.split("| 交付路径 |", 1)[1].split("\n\n", 1)[0]
    assert "start（联调时内部 integrate）→ design → write-tests / implement → converge" in table
    assert "catch-up → consolidate → merge/pr → publish → close-out" in table
    assert "catch-up → consolidate → publish → merge/pr → close-out" in table
    assert "多词 intent 须作为单个值传入" in text
    assert "until fact update 可完成前置 audit，需要 update 时先停住" in text
    assert "audit 无须修复时也在 update 的顺序位置停住" in text
    assert "不把到达截止点当作 fact 已通过，不代勾 fact" in text
    for name in ("manual-feature", "adhoc", "adhoc-close-out", "close-out"):
        assert "until" in workflow(name), name


def test_deliver_decisions_use_confidence_without_low_score_fallback():
    text = deliver_contract()
    for rule in (
        "所有 deliver 默认启用本策略", "独立 intent 与普通 next 不受影响",
        "默认用 Jev `score` 计算 confidence", "有限数，范围 `[0,1]`",
        "无 Jev、认证/调用失败或结果缺失、越界、非有限数",
        "由主 Agent 计算并记录 confidence",
        "Jev 有效评分低于阈值时不得改用主 Agent 重新打高分",
        "`confidence >= 0.8` 自动确认", "`confidence < 0.8` 进入步骤 6",
        "无法形成有效评分时也进入步骤 6", "新证据、范围或方案变化时重新评分",
        "subagent 的新 decision 同样适用", "`--yolo` 无 confidence 限制：不要求评分",
        "内部 clarify、manual slug、Gitflow 收口与收尾删除 worktree",
        "squash 默认按其契约自主分析执行，不增加逐次计划确认",
        "人工实际工作仍须由用户完成并显式勾选", "不增加固定 Gitflow 确认关口",
        "不覆盖用户明令禁止、关键事实缺失、外部条件与验收要求",
    ):
        assert rule in text
    for name in ("start", "design", "implement", "converge", "clarify", "close-out"):
        assert "confidence 策略" in workflow(name), name
    assert "不为 squash 的常规执行额外设置 confidence 确认" in workflow("squash")
    assert "非 yolo 的 deliver decision 请求用户确认" in workflow("common")


def test_deliver_policy_is_inherited_before_nested_intents_and_decisions():
    policy = workflow("deliver-policy")
    deliver = workflow("deliver")
    assert "references/deliver-policy.md" in deliver
    assert "references/deliver-policy.md" in workflow("common")
    for rule in (
        "边界包括嵌套 intent", "禁止用父 intent 包装来执行被排除的 intent",
        "until integrate 允许 start 建树", "until verify 也排除 converge、code-review",
        "manual 的 until fact audit 允许 fact update 对齐并提交事实页",
        "不把该返回当作失败，不重试或换另一入口继续",
        "所选 decision 满足目标与约束的 confidence", "不拿偏好或质量分替代",
        "低 confidence 不得交给其普通用户询问循环或强行自裁定",
        "子 intent/subagent 向 deliver 步骤 6 交出未决与精确 resume 位置",
    ):
        assert rule in policy
    assert "不打开通道或启动 poll" in workflow("start")
    assert "不进入 Audit、不自勾 fact update" in workflow("fact-update")
    assert "until write-tests 时两路都不分派" in policy
    assert "用原始分数比较，不四舍五入抬过阈值" in policy
    assert "任一路到 until" in deliver
    assert "先等其他已派写入者完成或暂停到可交接点" in deliver
    assert "也不作为 deliver 的 confidence decision" in workflow("fact-audit")
    assert "用户确认后 resume 同一 subagent" in deliver
    assert "端点、方案或范围已变化则重新评分" in deliver
    assert "只拒绝 squash 等可选操作时按原 intent 跳过" in deliver
    assert "步骤 3 的 Gitflow 关口" not in deliver
    assert "不排除 converge 内部的 smart" not in policy
    assert "close-out 尚未实际完成" in deliver
    assert "其后阶段按实际 Git 结果续办" in workflow("pr")


def test_deliver_public_contract_has_no_obsolete_mode():
    root = skill_dir("mdf")
    paths = [root / "SKILL.md", *sorted((root / "references").rglob("*.md"))]
    repo = root.parent.parent
    paths += [repo / "README.md", repo / "GLOSSARY.md"]
    paths += list((repo / "docs/system/interfaces").glob("mdf-cli*.md"))
    for path in paths:
        assert "--auto-pilot" not in path.read_text(), path
    for body in ((root / "SKILL.md").read_text(), workflow("help"), workflow("help-topics")):
        assert "deliver [<target>] [--until <intent>] [--yolo]" in body
        assert "--stop-at" in body


def test_verify_failure_requires_evidence_before_escalation():
    policy = workflow("deliver-policy").split("### 自动裁定与 confidence", 1)[1].split("### 返工预算", 1)[0]
    for rule in (
        "单条测试失败或首个修复方案与旧接口或外部契约不兼容，均不构成 `hard_blocker`",
        "不得据此交回用户决策或中止 `--yolo` 交付",
        "从 `objectives.md`、PRP 或设计、测试代码与 Git 历史查明原验收目标和不变式",
        "排查所有不削弱验收且不改动无关外部契约的路径",
        "修复实现", "保留旧接口，用当前权威状态或快照核对同等或更强的不变式",
        "仅当上述路径均已实证排除，且继续推进必然变更超范围外部契约或削弱验收",
        "非 yolo 才转步骤 6", "`--yolo` 按 `hard_blocker` 挂起",
        "普通模式预算耗尽时按对应返工原因码挂起", "「已排除死胡同」逐项列出已证伪的假设与依据",
    ):
        assert rule in policy


def test_resuming_verify_keeps_goal_active_while_repairs_remain():
    recovery = workflow("deliver-policy").split("### 挂起与恢复", 1)[1].split("### Owner", 1)[0]
    goal = workflow("deliver").split("### Goal\n", 1)[1].split("\n### ", 1)[0]
    for section in (recovery, goal):
        assert "保契约路径尚未穷尽且满足任一条件（普通模式未触线或有效 yolo 委托）" in section
        assert "不得将 Goal 标记为 `blocked`" in section
        assert "自动续办" in section
        assert "不得仅凭同一份失败报告标记 `blocked`" in section
    assert "compaction 恢复" in recovery
    assert "补查原验收目标" in recovery and "继续实测并修复" in recovery
    assert "核查剩余保契约修复路径" in goal


def test_delegated_verify_may_align_probes_with_existing_acceptance():
    handling = workflow("verify").split("### 执行与失败处理", 1)[1].split("\n### ", 1)[0]
    permissions = workflow("delivery-contract").split("各 intent 对测试与验证门槛的权限", 1)[1].split("\n### ", 1)[0]
    for section in (handling, permissions):
        for rule in (
            "独立调用", "改测须用户批准", "deliver 委托", "原验收目标",
            "不削弱覆盖且不改动外部契约", "测试探针或验证方式",
            "[deliver-policy](deliver-policy.md) 裁定并记录依据",
            "削弱验收、放宽门槛或变更外部契约仍须用户明确批准",
        ):
            assert rule in section
    assert "判为不可修或请用户决定测试或接口语义前" in handling
    assert "排查修复实现或对齐过时测试探针的路径" in handling
    assert "`--yolo` 由主 Agent 自裁定并记录理由" in handling
    assert "严禁借此删减断言、降低验收门槛或伪造绿灯" in handling


def test_deliver_requires_independent_subagents_and_verified_worktrees():
    text = workflow("deliver")
    for rule in (
        "必须分别交给 subagent，不由主 Agent 串行代做",
        "两路已有一条运行时", "不得重复创建执行者",
        "worktrees.qa", "worktrees.dev", "规范化后的 owner、qa、dev 路径必须两两不同",
        "worktree-check --repo <角色绝对路径> --owner <owner绝对路径>",
        "--design-commit <固定设计提交>", "--handoff",
        "主 Agent 分派前，以及 qa/dev 首次操作时运行内部 CLI",
        "不得假设 subagent 继承主 Agent cwd", "不悄悄降级串行",
        "不在任一路仍运行时执行 converge 或删除角色 worktree",
        "tests（qa）或 implementation（dev）内容是否已提交", "同一可写 worktree 不并发派工",
        "不以 gate 文件是否存在判定阶段完成",
        "code-review 内部按其契约的本轮应派人数启动独立 subagent",
        "design 与 converge 不走步骤 4",
        "由各 intent 自行启动恰好 1 个 owner",
        "仅一路未完成走步骤 3",
        "禁止把主 Agent 会话切离 owner",
        "禁止 `move_agent_to_root`",
        "用角色绝对路径操作，不切会话根",
        "仅 Cursor 主 Agent 可按",
        "横幅随绑定的 worktree 更新",
    ):
        assert rule in text


def test_deliver_requires_separate_user_confirmation_before_pr_and_closeout():
    policy = workflow("deliver-policy")
    for rule in (
        "非 yolo 在进入 pr、close-out 前分别取得用户明确确认，不以高 confidence 自动通过",
        "走 pr 的交付需要两次独立确认。走 merge 的交付只需 close-out 入口确认。",
        "调用 deliver 本身不代替入口确认；pr 的确认不授权后续 close-out",
        "pr 确认发生在候选材料准备、push、创建或更新 PR/MR、轮询之前",
        "同一范围的返工、重试或中断恢复复用已有有效确认",
        "用户未确认或拒绝进入时保留现场并暂停",
        "`--yolo` 跳过这两个入口确认",
        "普通、manual、adhoc 及 PR 恢复路由",
    ):
        assert rule in policy
    assert "核 pr 入口确认（yolo 跳过）" in workflow("pr")
    assert "不能复用 pr 的入口确认" in workflow("close-out")


def test_catch_up_contract_forbids_full_reruns_and_reticking_baseline():
    integration = workflow("incremental-integration")
    for term in ("禁止退勾已通过的基线步骤", "禁止全量重跑", "verify smart", "incr-cr", "incr-fa", "incr-consolidate"):
        assert term in integration
    assert "merge/pr 内部" in integration
    assert "在 pr 内部执行" in workflow("pr")
    assert "catch-up 未勾" in workflow("deliver") and "consolidate 未勾" in workflow("deliver")


def test_catch_up_examples_match_cli_arguments():
    import shlex
    from mdf_core.cli import build_parser
    text = workflow("incremental-integration")
    commands = []
    for block in re.findall(r"```bash\n(.*?)\n```", text, re.S):
        for line in block.replace("\\\n", "").splitlines():
            if line.strip():
                commands.append(build_parser().parse_args(shlex.split(line)[2:]))
    assert [c.command for c in commands] == ["incremental-integration", "verify", "consolidate", "incremental-integration"]
    assert commands[1].scope == "smart" and commands[1].test and commands[1].report_file
    assert commands[2].incremental and commands[3].complete


def test_sync_and_catch_up_own_incremental_acceptance():
    sync = workflow("catch-up")
    integration = workflow("incremental-integration")
    assert "远端同名" in sync and "catch-up-verification-report.json" in sync
    assert "本步骤内" in sync and "[x]" in sync
    assert "target 合回工作分支" in integration and "merge/pr 内部" in integration
    assert "github-flow feature / bugfix" in integration

def test_rework_limits_and_suspend_handoff():
    policy = workflow("deliver-policy")
    for phrase in ("连续 10 轮无进展", "单阶段累计 16 轮", "单阶段累计 20 轮", "跨阶段累计 24 轮",
                   "压缩次数不触发熔断", "pr-watch", "integrate poll", "hub wait", "comments_updated",
                   "不消耗返工预算", "Goal 保持 active", "熔断原因", "已完成项", "已通过证据",
                   "已排除死胡同", "当前阻塞点与恢复锚点", "rework_same_failure", "rework_stage_budget",
                   "session_rework_budget", "context_unrecoverable", "wait_timeout", "hard_blocker"):
        assert phrase in policy
    for name in ("deliver", "next"):
        assert "*-suspend-<slug>.md" in workflow(name) and "摘要不作 gate" in workflow(name)
    assert "primary_worktree/.mdf/logs/<时间戳>-suspend-<slug>.md" in workflow("common")

def test_retries_use_shared_allowances_and_current_attempt_authority():
    policy = workflow("deliver-policy")
    assert "互不重叠" in policy and "阶段与会话" in policy
    assert "未用额度" in policy
    header = workflow("dispatch-header")
    assert "slot_quota=" in header and "payload.decision" in header
    for name in ("hub", "worker"):
        assert "payload.decision" in workflow(name) and "本 attempt" in workflow(name)
    for name in ("fix", "implement"):
        assert "同一失败连续无进展未满十轮" in workflow(name)
        assert "所属阶段尚有预算" in workflow(name)
    integrate = workflow("integrate")
    assert "不把控制权交回用户" not in integrate
    assert "没有 Goal 设施时" in integrate and "同样适用挂起条件" in integrate


def test_effective_yolo_delegation_and_charge_boundaries():
    policy = workflow("deliver-policy")
    for phrase in ("正常通过阶段", "仅 `deliver --yolo` 及其有效委托链免业务返工轮数限制",
                   "github-flow + pr 转入该入口的 fix", "普通 deliver、独立 intent", "切回普通模式按累计实耗判断",
                   "保留实耗、失败签名、预留归属与结算", "不得将数字止损改称", "独立只读补审最多两次",
                   "实际所属阶段计费", "独立 incremental-integration 用常规档", "独立 audit 只读"):
        assert phrase in policy
    assert "原地 `fix --yolo` 沿用普通模式返工配额" in workflow("fix")
    assert "仍按普通返工配额" in workflow("reconcile")
    assert "仅有证据续办原 `deliver --yolo` 委托期间" in workflow("next")
    assert "普通模式连续十轮无进展或累计 16 轮" in workflow("bug-close")
    assert "普通模式连续十轮无进展" in workflow("converge")
    for name in ("hub", "worker", "dispatch-header"):
        assert "unlimited" in workflow(name) and "缺额度按 0" in workflow(name)
    repair = workflow("code-review-repair")
    for phrase in ("必填 JSON boolean", "不补值、不迁移", "max(limit, used) + 1", "两次均不扣业务轮次"):
        assert phrase in repair
