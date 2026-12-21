# 长历史 strict benchmark

2026-12-22，Owner 调整了 [Issue #74 Final](https://github.com/no7mks/mdf/issues/74#issuecomment-7909089838) 的性能验收。
每格按执行顺序取最早的 3 对 A/C，分别比较 wall time 和 Git 启动数的 median。
取消独立 A/A、20 对采样、噪声和漂移重跑。保留 fixture 资格、逐端完整结果校验、反例和独立 audit。
检查长历史是否明显提速、Git 启动是否减少，以及短历史和小仓有无明显退化。
Core 不创建 commit-graph，不调整业务仓配置。

## 复跑

在有完整历史的 MDF checkout 根目录运行。使用 macOS 或 Linux、Python 3.14 和 Git 2.54。
保持其他重负载暂停。不要用 Python 的 `-O`，采集器用 assertion 核对输入和输出。

```bash
# macOS 的 /usr/bin/git 为启动器，改用同一 toolchain 的 Git。
if [ "$(uname)" = Darwin ]; then export PATH="$(dirname "$(xcrun --find git)"):$PATH"; fi
out=$(mktemp -d)
python internal/strict_fixture.py "$out"
python internal/benchmark_strict.py "$out" setup
python internal/strict_qualify.py "$out"
python internal/benchmark_strict.py "$out" pilot
```

1. 用 `inputs.json` 复查路径、页面、引用和 SHA。两份 `*-oracle.json` 记录逐路径结果、拓扑行号与各预算回放。
2. 查看 `pilot` 的 stdout、stderr、RunLog 和 `probe.json`。两份 `*-classes.json` 分列有向 pair 与实际启动。
3. 使用已提交的 HEAD 生成 C，运行 CLI 反例与独立对照。只补缺口时可加
   `--scenarios pair --modes reuse` 等选项。输出目录必须是新目录，以免覆盖历史样本。

```bash
python internal/benchmark_strict.py "$out" candidate
python internal/strict_cases.py "$out"
python internal/benchmark_strict.py "$out" compare
```

- `compare/<场景>-<模式>/` 下的 `environment.json` 保存版本及输入。
  每格执行 AC、CA、AC。各轮 `sample.json` 的 timestamp 记录实际完成顺序。
- 每个 CLI 进程都用独立的 `python -I`。临时 venv 通过 `.pth` 装轻量探针，记录 Popen 启动和预取调用。
  原版与候选都在同一解释器下预编译，保留进度输出、日志写入和过期清理。
- 每端从本地源 clone，禁用 hardlink、自动维护与自动 GC。新建组每轮换 clone，复用组提前建好，每轮核验。
  两组均保留 OS cache。每轮把 logs 和 reports 移到 clone 外，#28 每次补齐四类 ignored 文件。
- 单次计时从启动到收齐进程输出。连续 B/T 另含两端 JSON 解析与多重集差分。
  `outer` 包括 checkout。`groups` 来自原生进度，精度为 0.1 秒。后四组并行，evidence 含预取，不能累加。
- 四个场景、两种 checkout 共 60 次 strict，含长历史 36 次。
  每端单独与预期完整多重集及 exit 比对。另存 `cases/` 的 CLI 反例和各自输出。

## 本次测量

- C 为 `b17c39e71c7f458b6df24eda49c9b7d6775039f0`，已合入 `6a8df597`。#75 更新了 CLI parser。
  早期候选 `1bcfa3f` 的数据单独保留，不混入本表。
- 新 C 的单次 T 新建组、T07 复用组和 #28 复用组取已有 A/C 的前 3 对。其余五格各补 3 对。
  #28 复用组此前触发 p95 漂移。中断的 A/A、其他轮次和失败校准均保留在原始记录中。
- Apple M2 Pro、10 核、macOS arm64、APFS、Python 3.14.3、Apple Git 2.54.0。
  直接使用 Command Line Tools 的 Git。strict 每个并行组维持至多 4 个 worker。
- 长历史和 #28 各 1 个 pack，只有长历史启用 commit-graph 与 Bloom。T07 为 loose objects。三者均无 MIDX。
- 下面按场景列秒数，Git 计数只含 strict。每端另有新建 4 次或复用核验 2 次 Git，复用组首次准备另计 4 次。

| 场景 | checkout | A 三轮 | C 三轮 | median A → C | 耗时变化 | Git 启动 A → C |
| --- | --- | --- | --- | --- | ---: | ---: |
| 单次 T | 新建 | 26.520 / 25.732 / 24.396 | 6.745 / 6.806 / 6.621 | 25.732 → 6.745 | -73.8% | 8782 → 19 |
| 单次 T | 复用 | 27.113 / 25.898 / 23.538 | 7.116 / 6.847 / 6.446 | 25.898 → 6.847 | -73.6% | 8782 → 19 |
| 连续 B/T | 新建 | 48.033 / 50.179 / 47.395 | 13.505 / 13.147 / 13.184 | 48.033 → 13.184 | -72.6% | 17560 → 38 |
| 连续 B/T | 复用 | 47.350 / 47.499 / 47.330 | 13.114 / 12.879 / 12.757 | 47.350 → 12.879 | -72.8% | 17561 → 38 |
| T07 | 新建 | 0.532 / 0.315 / 0.343 | 0.308 / 0.293 / 0.290 | 0.343 → 0.293 | -14.8% | 10 → 10 |
| T07 | 复用 | 0.282 / 0.258 / 0.261 | 0.300 / 0.265 / 0.258 | 0.261 → 0.265 | +1.7% | 10 → 10 |
| #28 | 新建 | 1.960 / 1.863 / 2.047 | 2.034 / 2.056 / 1.925 | 1.960 → 2.034 | +3.7% | 10 → 10 |
| #28 | 复用 | 1.707 / 1.683 / 1.683 | 1.761 / 1.717 / 1.940 | 1.683 → 1.761 | +4.6% | 10 → 10 |

长历史逐端 median 如下。各端独立取值，连续时长以外部计时为准。

| 场景 | checkout | 端 | CLI 秒 | 预取秒 | log -1 | merge-base | 全部 Git |
| --- | --- | --- | --- | --- | ---: | ---: | ---: |
| 单次 T | 新建 | T | 25.732 → 6.745 | 0.057 → 0.319 | 5435 → 0 | 3329 → 0 | 8782 → 19 |
| 单次 T | 复用 | T | 25.898 → 6.847 | 0.048 → 0.332 | 5435 → 0 | 3329 → 0 | 8782 → 19 |
| 连续 B/T | 新建 | B | 24.100 → 6.625 | 0.047 → 0.321 | 5431 → 0 | 3329 → 0 | 8778 → 19 |
| 连续 B/T | 新建 | T | 23.932 → 6.614 | 0.044 → 0.321 | 5435 → 0 | 3329 → 0 | 8782 → 19 |
| 连续 B/T | 复用 | B | 23.769 → 6.547 | 0.045 → 0.342 | 5431 → 0 | 3329 → 0 | 8779 → 19 |
| 连续 B/T | 复用 | T | 23.729 → 6.283 | 0.045 → 0.320 | 5435 → 0 | 3329 → 0 | 8782 → 19 |

- 采样开始时的 1 分钟系统负载范围为 5.58–9.61。两类短历史的 Git 启动均为 10 次。
- 长历史每端的 rev-list、diff-tree、status 各启动 1 次，cat-file 为 0。其他为 3 次 rev-parse、3 次 ls-files、1 次 show。
  ls-tree 分别由 lock 校验和并发 fingerprint 读取触发，重复读取计入总数。
- C 的 B、T 预取均命中全部 5,661 项，分别请求 2,501 和 2,504 次 parent diff。
  A 每端请求 128 次，未决路径全部触发单查。两端逐项查询合计从 17,524 降至 0。
- 长历史四格均明显提速。#28 两格均略慢，T07 复用组略慢。四格 median 均在原短历史退化参考范围内。

样本量小且未清空 OS cache。T07 新建组 A 首次用时 0.532 秒。
这些结果只描述本机合成输入，不能推断生产环境的 600 秒 timeout 已消除。

### 正确性及独立 audit

- 验证 stdout schema、所有组的 `(code, path, message, severity)` 多重集、`ok`、数量及 exit。
  缺省 path 单独表示，保留重复次数，另算 T 减 B。20 组 CLI 反例两端一致，含 warning、异常和移除豁免。
- T07 无 finding、exit 0。#28 共 8 个 commit、2 个 merge，exit 2、2,100 条 stale、0 warning。
  本次使用公开 synthetic fixture，未运行依赖外部 IG 的原 T07 入口。
- 在 A、C 的完整 Skill 副本各运行一次 `python -B internal/benchmark_check.py --large`。
  三项 audit 各自的 digest、exit 及 2,100 条 stale、0 warning 均一致。
  branch 与双基线的完整 context 哈希跨版本不同，各版本内部复算通过。

| #28 audit | A 秒 | C 秒 | exit |
| --- | ---: | ---: | ---: |
| full | 3.743 | 3.739 | 2 |
| branch | 4.338 | 4.358 | 0 |
| 双基线 | 4.561 | 4.608 | 0 |

## 输入和选择依据

- 开发起点为 `a4a32200b17e09a16313f0253d902f92b27f599b`。A 固定为 `f6617949c47f83c38456d064673c86155cc95867`。
- B 为 `a1d6d0d0b5b8926c63f97f3e301aac931f547cd0`，共 2,500 步，exit 0，无 finding。
- T 为 `371b5dbaa5d95fcf63891b3c25ef9abaa5227328`，共 2,502 步，exit 2。
  仅 `item-000.md` 和 `item-001.md` 各报一条 stale，分别引用 `src/ignored/19/990.py` 和 `991.py`。
- 固定编号分配 350 页、5,300 个独立路径和 9,500 条 content 引用。含原始 fixture 共 359 页、5,303 个独立路径、
  9,509 条引用与 5,661 个去重查询。原始 9 条引用的文档与 evidence 同提交，新增引用中无同提交项。

| 拓扑深度 | B 路径数 | T 路径数 | A 同步预算 | B 命中 / 未决 | T 命中 / 未决 |
| --- | ---: | ---: | ---: | ---: | ---: |
| 1–128 | 230 | 228 | 128 | 230 / 5431 | 226 / 5435 |
| 129–256 | 180 | 182 | 256 | 410 / 5251 | 409 / 5252 |
| 257–512 | 254 | 254 | 512 | 1013 / 4648 | 1012 / 4649 |
| 513–1024 | 591 | 588 | 1024 | 1603 / 4058 | 1599 / 4062 |
| 1025–2048 | 2250 | 2248 | 2048 | 3852 / 1809 | 3846 / 1815 |
| >2048 | 1795 | 1800 | — | — | — |

| 关系 | B 引用 / pair / 启动 | T 引用 / pair / 启动 |
| --- | ---: | ---: |
| evidence 在先 | 8510 / 1659 / 1659 | 8508 / 1657 / 1657 |
| 文档在先，lock 匹配 | 640 / 485 / 970 | 640 / 485 / 970 |
| 不可比，fingerprint 相同 | 350 / 350 / 700 | 350 / 350 / 700 |
| 文档在先，无豁免 | 0 / 0 / 0 | 2 / 1 / 2 |

三类专用引用每类覆盖 350 个不同 pair。不可比项在首父分支改动后还原，另一分支更新文档。
两父都 TREESAME，逐路径跟随首父。A 两端均实测启动 3,329 次 ancestry 查询。
另有一条失配 lock，仅关联本来就 fresh 的引用。

- 本 fixture 中，A 在 128 的预算下命中 B 的 230 项和 T 的 226 项。预算增至 2,048 后，两端仍有 1,809 和 1,815 项未决。
- C 未显式指定预算时，在拓扑步数或 parent diff 请求数首次达到 128 后，若需继续查询，
  用 `min(4096, max(128, 未决普通路径数))` 一次性确定两项各自的总上限。
- 本例的未决数均超过 4,096，因而两项上限均为 4,096。实际遍历在 B 的第 2,500 步和 T 的第 2,502 步结束。
  显式预算、路径跟随、浅历史和未决查询的回退规则保持原样。
