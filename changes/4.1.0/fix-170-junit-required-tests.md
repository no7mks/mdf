---
category: Fixed
---

- 识别退出 `0` 但含有效 JUnit XML 明确失败（`failure`、`error`、suite 级或根级未归属错误）的测试结果并覆写旧绿灯；`--rerun-failed` 两条路径同步拦截明确失败且复跑通过不升绿。
- 统一 `verify`、`status`、`next`、`deliver`、`pr`、`merge` 的必测集合与空 diff 处理，区分旧缓存缺采集与已确认 `skipped`/`missing`/`failed`：新一轮完整 suite 直接替换本轮采集值（不沿用旧 `passed`），缺采集时交付流定向补跑一次所属完整 suite，未通过（含明确失败）即列实际测试名与状态并停止重复派发；Go 同名测试按完整包身份消歧（不从短 `classname` 推断其他包，并保留测试名含 `::` 的字面精确匹配）。（#170）
