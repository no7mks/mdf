# 变更记录

## Unreleased

- feature、bugfix、release、hotfix 在 consolidate 后执行全库 strict 校验，local 和 PR 交付前核对候选 HEAD。

- 新增 `check` 四档静态检查。入口仅核对控制面。历史对象及 evidence 问题由写后与收口检查报告。
- 将常用静态检查迁至 `check`。IG 保留 `validate --level strict` 与 `fact audit --against <sha> --quick`。
- 事实审阅在本轮范围内复用收口静态规则。参考型主题叶可声明 `doc_style: reference`。
