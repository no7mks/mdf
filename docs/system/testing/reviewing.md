# 审查分片测试

本 suite 覆盖 `reviewing` 的容量、Git 路径隔离、分配和边界路由。

- `tests/unit/reviewing/` 核对容量边界、dirty 分层、binary、精确移动、快照测量和大路径集。
- `tests/e2e/reviewing/` 通过 CLI 进程核对独立单人审查、固定版本与本地容量标记。
- delivery 的 test_review_integration.py 从真实分叉验证冻结范围、材料间隔、历史链、Hub 复领与两种完成入口。
- delivery 的 `review/test_review_skip.py` 验证验父后不占 next、旧项分页、并发重试和合流绑定。
- delivery 的 test_review_recheck.py 验证 Verify Recheck 父链、交付材料与 PRP 证明、合流空 next 衔接。
- delivery 的 `review/test_review_recheck_reject.py` 与 `review/test_review_recheck_chain.py` 覆盖材料拒绝、repair、规则重审与已验合流后续办。
- delivery 的 `review/test_review_reentry.py` 验证重复绑定、未完工重派、并发竞争、两阶段旧项、超大 Git 证据和 Hub 完整载荷。
- delivery 的 `review/test_review_merge_history.py` 验证连续两次合回时，未绑定完成与正常绑定都从已验端点续审，缺失边界或伪造回执仍拒绝。
- delivery 的 `review/test_review_testing_replay.py` 验证升级后历史重放沿用旧轮选集，新 repair 纳入测试说明页，篡改与规则变化仍拒绝。
- github_flow 的 `test_support_archive_freeze.py` 验证已审发布交付的自动归档可通过首次冻结，夹带改动与不符的归档仍拒绝。
- gitflow 的 test_boundary_pages.py 模拟 reviewer backend，验证 CI controller 每页单独调用和总覆盖。
- test_sharded_ci.py 对照本地与 CI 逐轮回放的 2B 义务。test_review_packets.py 验证验父、空路径旧项和完整交付 Record。
- 跨流程用例归入 delivery 的本地回执与 Hub、gitflow 的 CI 发布与独立旁路、github_flow 的合流与同步。

运行及报告复用遵循[测试约定](conventions.md)。
