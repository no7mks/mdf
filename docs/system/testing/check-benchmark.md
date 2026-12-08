# 静态检查 Benchmark

## 复现

```bash
python internal/benchmark_check.py --baseline ed6d4d11cbe1543988f39eb605e3e99780ebc732 \
  --ig-repo ../integration-gate --ig-revision e230da1287cbe202cdeab2d2814d0d55e428553f
```

- 合成仓在 valid_repo fixture 上增加 200 份源码和 40 页事实，含一次 merge commit。
  两个分支分别变更一份源码及一页事实，再汇入同一目标。
- IG 使用指定 commit 的临时 checkout，依次提交 `src/ig_config.py` 与配置事实页的最小改动。
  兄弟仓库只用于读取 Git 对象。
- cold 每轮新建 checkout；warm 复用同一 checkout。两者均启动新 Python 进程，保留 OS cache。
- 每项 5 轮。JSON 输出原始 wall time、median、nearest-rank p95、Python 启动时间、扣除启动后的时间、findings 与退出码。

## 实测

单位为秒。每格为 median / p95，括号内为扣除 Python 启动时间后的数值。

| 输入 | 缓存 | 原 entry | entry | 原 branch quick | dev branch |
| --- | --- | --- | --- | --- | --- |
| 合成仓 | cold | 0.756/0.790 (0.741/0.776) | 0.230/0.256 (0.215/0.241) | 0.988/1.001 (0.974/0.988) | 0.330/0.336 (0.315/0.323) |
| 合成仓 | warm | 0.733/0.773 (0.719/0.759) | 0.233/0.237 (0.219/0.224) | 0.971/0.988 (0.958/0.974) | 0.310/0.315 (0.296/0.302) |
| IG | cold | 3.409/3.596 (3.397/3.584) | 0.252/0.254 (0.240/0.242) | 2.692/2.732 (2.680/2.719) | 0.505/0.519 (0.493/0.506) |
| IG | warm | 3.597/3.620 (3.585/3.608) | 0.247/0.254 (0.235/0.241) | 2.657/2.686 (2.645/2.675) | 0.475/0.480 (0.462/0.468) |

- entry 和 dev 退出 0，无 blocking finding。两档跳过 stale。原 entry 也退出 0，并报告 stale。
- 两个输入的 strict 新旧退出码均为 2，findings multiset 完全相同。
- closeout 与原 branch quick 均退出 2，固有 findings 相同，都是 `evidence.stale`。
  - 合成仓 1 项，`docs/system/interfaces/entry-000.md` 引用 `src/entry_000.py`。
  - IG 6 项，引用 `src/ig_config.py`。接口页为 `config-loader`、`errors`、`runner-scheduler` 与 `test-review`。
    用户指南页为 `load-configuration` 与 `use-result-delivery`。

## Issue #28 大规模 fact-audit

```bash
python -B internal/benchmark_check.py --large
python -B internal/benchmark_check.py --large --bloom
```

- 每次在临时仓库生成 12,352 个 tracked 文件、80 条 module ignore、3,201 份实现与 359 页事实。
  350 页各引用 6 个共享目录。两次 no-ff merge 分批改动 3,200 份实现，HEAD 为 merge。
- 每个 scope 启动独立 Python 进程。单基线使用初始 commit；双基线另设较新的 clear commit 并带 `--force`。
  两个基线间仅有非实现文件变化。两边都覆盖全部 3,200 个变更实现和 350 页事实。
- JSON 中 `seconds` 为 wall time。`stages` 和 `percent` 按解析范围、契约、结构、映射与覆盖排列。
  阶段用时来自 CLI stderr，精确到 0.1 秒。启动、快照与输出等开销不计入阶段，比例之和可小于 100%。
- 保留 2,100 条预期 stale，warning 为零。full 退出 2，branch 正常生成审阅 context，退出 0。
  `digest` 排除临时仓路径，保留顺序、消息与 base。程序另按完整 context 复算 `context_sha256`。
- `--bloom` 只在合成仓执行 `git commit-graph write --reachable --changed-paths`。MDF 不改写业务仓 commit-graph。
  复测旧 Core 时将两个 benchmark 脚本放入该修订副本的 `internal/`，使用同一 fixture 与 Python。

### Phase 0 与 Phase 1

实测环境为 macOS arm64、Python 3.14。下表单位为秒，阶段列括号内为 wall time 占比。
Phase 0 使用 `ba5c05d`，Phase 1 仅优化路径与覆盖，Bloom 在 Phase 1 上测量。各取一次。

| 版本与范围 | wall | 解析范围 | 契约 | 结构 | 映射与覆盖 |
| --- | --- | --- | --- | --- | --- |
| Phase 0 full | 87.654 | 17.5 (19.96%) | 2.6 (2.97%) | 0.1 (0.11%) | 67.1 (76.55%) |
| Phase 0 branch | 129.781 | 55.3 (42.61%) | 2.5 (1.93%) | 0.1 (0.08%) | 63.2 (48.70%) |
| Phase 0 双基线 | 252.404 | 101.5 (40.21%) | 6.5 (2.58%) | 0.2 (0.08%) | 130.2 (51.58%) |
| Phase 1 full | 4.737 | 0.6 (12.66%) | 3.6 (75.99%) | 0.1 (2.11%) | 0.0 (0%) |
| Phase 1 branch | 9.373 | 0.7 (7.47%) | 3.4 (36.28%) | 0.1 (1.07%) | 0.0 (0%) |
| Phase 1 双基线 | 19.597 | 1.6 (8.16%) | 7.1 (36.23%) | 0.4 (2.04%) | 0.0 (0%) |
| Bloom full | 4.618 | 0.7 (15.16%) | 3.4 (73.63%) | 0.2 (4.33%) | 0.0 (0%) |

- Phase 0 的两段热路径共 84.6 秒，占 96.52%，超过校准下限 85%。
  Phase 1 full 为原来的 5.40%，两段合计约为原来的 0.71%，分别低于 10% 和 2%。
- Bloom full 超过 2.630 秒（基线的 3%），契约超过 1.895 秒（Phase 1 full 的 40%）。
  因此启用有界批量 history。按路径跟随首个 TREESAME parent，未定案路径回退 `git log -1`。
- cProfile 在双基线优化中仍观察到约 188 万次 module match。主要规则为目录前缀，
  不经过 `Path(path).name`，保留 match 语义，在单次审阅中复用归属与排除结果。

### Phase 3 复测

按相同规模连续新建三个合成仓，每轮依次运行 full、branch、双基线。单位为秒。

| 范围 | 第 1 轮 | 第 2 轮 | 第 3 轮 | median | 四阶段用时 |
| --- | --- | --- | --- | --- | --- |
| full | 1.796 | 1.793 | 1.772 | 1.793 | 0.6 / 0.9 / 0.1 / 0.0 |
| branch | 2.063 | 2.036 | 2.006 | 2.036 | 0.2 / 0.9 / 0.1 / 0.0 |
| 双基线 | 2.146 | 2.119 | 2.097 | 2.119 | 0.2 / 0.9 / 0.1 / 0.0 |

- full 为 Phase 0 的 2.05%，比 Phase 1 再降 62.15%。双基线为 full 的 1.182 倍、单基线的 1.041 倍。
  三轮均通过 1.2 和 1.3 的比例门槛。耗时受机器负载、文件系统与 Git 启动开销影响。
- full 的 audit 摘要与 Phase 0 一致。固定提交时间后，三轮同一 scope 的 context 指纹一致，
  branch 与双基线的 audit 摘要也相同。双基线保留独立 clear_state，两个 scope 的 context 指纹不同。
- 另在相同 dirty checkout 对照 Phase 0 与当前代码的 full、paths、branch、against、quick 和 strict。
  排除工具与规则本身的内容和相应指纹后，输出及退出码一致。每个版本各自重算并验证完整 context 指纹。
- clean branch 仅在文件内容、mode 与 HEAD 完全一致且通过路径及配置检查时复用 checkout。
  不满足条件时使用隔离工作区。两个基线共用右侧快照，分别计算 diff 与受影响页。

### 带 MDF 本地产物的复测

`--large` 现在会在 `.mdf/cache/`、`.mdf/reports/`、`.mdf/tmp/`、`.mdf/logs/` 下各写入一个 ignored 文件。
这四个目录不影响 clean checkout 复用。遇到其他 ignored 目录仍回退到隔离快照。

| 范围 | 第 1 轮（秒） | 第 2 轮（秒） | 第 3 轮（秒） | median（秒） |
| --- | --- | --- | --- | --- |
| full | 1.865 | 1.782 | 1.788 | 1.788 |
| branch | 2.075 | 2.065 | 2.013 | 2.065 |
| 双基线 | 2.130 | 2.121 | 2.076 | 2.121 |

双基线中位数为 full 的 1.186 倍、单基线的 1.027 倍。三轮均满足两个比例门槛。
各范围的 audit 摘要与加入本地产物前相同。
