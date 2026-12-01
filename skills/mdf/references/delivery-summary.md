# 交付总结

在 consolidate 整理 close-out 材料时，将交付总结直接写入 owner 的 `delivery-summary.md`。

- 使用 [总结正文模板](../assets/templates/delivery-summary.md)，记录 feature（含人工 feature）、bugfix、release 或 hotfix 的实际交付。
  - 填写全部七节，替换模板占位符。提交前回读最终文件，逐项核对相对证据链接。
- feature / bugfix：`changes/unreleased/<slug>/delivery-summary.md`。
- release / SemVer hotfix：先写 `changes/unreleased/<semver>/delivery-summary.md`。
- slug hotfix：先写 `changes/unreleased/<slug>/delivery-summary.md`，归档后沿用版本目录。
  - `release-closeout` 随材料搬入 `changes/<semver>/delivery-summary.md`。
- feature / bugfix 的总结随 child Change 进入 `changes/<version>/<slug>/`。
  - Markdown 相对链接由 CLI 随材料与对象 archive 改写；搬迁后核对链接仍有效。
- 每节使用实际结果、具体路径和理由；“完成开发 / 测试通过”不能替代完整记录。
- 内容要求如下；未执行的阶段明确写跳过原因，无法取得的历史证据如实标记缺失。

| 内容 | 必须记录 |
| --- | --- |
| 范围与结果 | 交付 kind、完整对象 ID、起点、目标、非目标、约束与实际验收结果 |
| 完整过程 | start、design、开发 / 测试、converge、审查、验证、hook、fact、close-out 的实际顺序 |
| 执行细节 | 参与者、并行分工、交接、失败、修复、重试、暂停与续办，以及阶段产物链接 |
| 设计决策 | 问题、候选、选择、理由、代价、确认依据；未采用方案与不需要 design 的理由 |
| 开发与测试 | 实现行为、关键路径、边界 / 错误处理、验收与 testcase 映射、未覆盖项 |
| 偏差与变更 | 计划与实际、原因、影响、接受记录、遗留风险、Bug / follow-up；无偏差也明确记录 |
| 审查与证据 | 各轮问题、裁定、修复复核、命令、suite、结果、报告路径与事实文档更新 |
| 收口与后续 | 集成 / 冲突处理、对象 outcomes、版本决策、目标分支 / tag / push 计划、后续事项 |

- Gitflow 前记录已完成过程与待执行收口；不得提前声称合并、tag 或 push 成功。
  - Gitflow 结果以实际命令及宿主最终报告为证据；总结链接 Change 和已有收口证据。
- 总结不替代 objectives 进度账本、当前事实文档、ADR 或测试报告。
- 汇总后新增的对象 outcomes、收口结果、偏差及补审补测证据，在 Gitflow 前补入同一份总结并提交。
  - 已收口 release / hotfix 续办复用已归档总结，不覆盖已开始发布的源提交。
