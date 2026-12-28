---
category: Fixed
---

- 识别退出 `0` 但含有效 JUnit XML 明确失败（`failure`、`error`、suite 级或根级未归属错误）的测试结果并覆写旧绿灯；`--rerun-failed` 两条路径同步拦截明确失败且复跑通过不升绿。
- 统一 `verify`、`status`、`next`、`deliver`、`pr`、`merge` 的必测集合与空 diff 处理，区分旧缓存缺采集与已确认 `skipped`/`missing`：缺采集时交付流定向补跑一次所属完整 suite，未通过即列原因停止重复派发；Go 同名测试按包消歧，禁短名冒充通过。（#170）
