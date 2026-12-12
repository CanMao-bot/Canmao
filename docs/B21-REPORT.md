# B21 报告：模型上下文窗口解析修复 + models.dev 目录 + 用量按调用类别分桶

任务书：`E:\Canmao\TASK-B21.md`。本文只写**跑过/核对过**的事实；
没有依据的一律写“未核实”，并在文末单列。

## 1. 三个已核实缺陷的修复

### 1.1 未收录模型不再显示 64000

- `services/ai/models.go`：`FetchFor` **不再**用 `contextOf` 回填 `ContextWindow`；
  未收录模型保持 0，由显示/运行时统一解析。
- 新增 `ai.default_context_window`（默认 `1048576`，可配置）。默认值来源：
  主人 2026-12-12 告知“现在新模型一律 1M 上下文”。
- `ai.context_window`（部署配置里现在是 65536）**已废弃**：不再参与解析，
  启动时打一行
  `[ai] ai.context_window=65536 已废弃，未收录模型改用 ai.default_context_window=1048576`。
  这是有意的语义变更：只要还读它，`config.yaml` 里那行 65536 就会继续把
  未收录模型伪装成事实。

### 1.2 错值不再喂给压缩

`inputBudget` 的兜底从写死的 `64000` 改成 `ai.default_context_window`；
`pinForLevel`/`ContextWindowFor`/`context.go` 全部走同一个 `resolveWindow`。
`context_test.go:120` 那条“未设置模型时 64000”的断言按新语义改写为：

- 只配废弃字段 `context_window: 64000` → 未收录模型仍取 1048576；
- `default_context_window: 65536` → 显示与运行时都是 65536（来源 default）。

未删除、未 `t.Skip`、未弱化其他断言。

### 1.3 显示与运行时同一个解析器

```go
// services/ai/models.go
func (r *ModelRegistry) resolveWindow(providerName, model string) (int, WindowSource)
```

顺序固定：**手动覆盖 → provider 上报（API 字段 / provider 级覆盖）→ models.dev →
内置表（含最长前缀匹配）→ 默认值**。`Render()`、`/model`、`ContextWindowFor`、
`inputBudget`、`pinForLevel` 都调用它；`ResolveWindow` 是给命令与测试的导出包装。
新增 `TestDisplayAndRuntimeAgree` 对同一模型同时断言
`ResolveWindow`、`resolveWindowInfo`、`ContextWindowFor`、`DescribeWindow`、`Render`
的值与来源一致。

来源标注（真机可见）：

```
上下文 1000000（手动）
上下文 1000000（provider）
上下文 1000000（models.dev:alibaba-token-plan）
上下文 131072（内置表）
上下文 1048576（默认）
非对话模型（不参与上下文压缩）
```

默认值在运行时被用到时打一行（每模型每进程一次）：
`[ai] context_window fallback model=… using=… source=default`。

## 2. models.dev 目录（§1.5）

### 2.1 实测数据（有证据）

本机 2026-12-12 经 `http://127.0.0.1:7890` 拉取 `https://models.dev/api.json`：

```
raw_bytes=6939470 providers=330 models=10090 parse_ms=83 cache_bytes=2713945 load_ms=42
```

（`go run ./.local.catalogcheck`，解析/落盘/回读本机实测；临时程序已删除。）
落盘是精简索引（provider→model→{context,output,modalities,tool_call,reasoning,cost}），
不是 6.9 MB 原始载荷；启动后台 42 ms 内可加载完。

字段核对（真实载荷）：

- `limit.context` / `limit.output`：10090 条全部存在，均为整数；
- `modalities.input|output`：可判定对话/非对话；
- `cost`：数值字段之外还存在 `tiers`(list) 与 `context_over_200k`(dict)，
  因此只解析 `input/output/cache_read/cache_write` 四个数值，其余不猜；
- 同一 id 可出现在多个 provider：4253 个 id 中 1284 个重复。

校正后的关键值（models.dev@2026-12-12）：

```
qwen3.8-flash  1000000      qwen4-max      1000000
qwen3.7-max    1000000      qwen3.8-max    1000000
qwen3.6-flash  1000000      qwen3.7-plus   1000000
glm-5.2        1000000      glm-5.4        1048576
deepseek-v4-pro 1048576(deepseek)   deepseek-v4-flash 1048576(deepseek)
deepseek-v4-flash-0731 1000000(alibaba)  deepseek-v4.1-flash 1000000(alibaba-token-plan)
kimi-k2 131072(llmgateway, 目录仅此一处)  kimi-k3 1048576(moonshotai)
```

### 2.2 代理：绝不读环境变量

`store/modelsdev.Fetch` 自己构造 `http.Transport{Proxy: nil}`，只有显式
`FetchOptions.Proxy` 才设置 `ProxyURL`；**没有** `ProxyFromEnvironment`。
代理优先级：`ai.models_dev.proxy` → 当前 provider 的 `Proxy` → 直连。
默认值 20s 硬超时（`ai.models_dev.timeout_seconds`），任何失败都返回错误并由调用方降级。

回归测试 `TestFetchIgnoresEnvironmentProxy`：把 `HTTP_PROXY/HTTPS_PROXY/http_proxy/https_proxy`
全部指向 `http://127.0.0.1:1`，仍然从本地 httptest 服务成功拉取。
`TestFetchTimeout` 断言慢服务返回 `context.DeadlineExceeded`。

### 2.3 不阻塞启动、不每次请求拉取

- `StartCatalog` 只做参数赋值 + `go runCatalog(...)`，立即返回；
  `TestCatalogStartDoesNotWaitForFetch` 用“服务端挂住请求”的方式证明：
  后台请求已经发出时 `StartCatalog` 已返回，且解析立刻可用（内置表）。
- 启动先读磁盘缓存；缓存新鲜（默认 24h，`refresh_hours` 可配）则不拉取；
  之后按 ticker 刷新。正常解析只读内存索引。
- 失败保留旧缓存并打 WARN：`[ai] modelsdev fetch_failed err=… keep_cache=true`。
- `/models refresh` 手动重拉（同样 20s 超时、失败保留旧缓存）。
- `TestCatalogTimeoutDegradesResolution`：超时后解析仍是内置表值，不 panic。

### 2.4 匹配规则（写死并测）

1. provider 名映射：`ai.models_dev.providers` 显式表 → 目录同名 key → 内置别名
   （`token-plan→alibaba-token-plan`、`qwen→alibaba`、`moonshot→moonshotai`、`zhipu→z-ai` 等）；
2. 模型 id 精确匹配；
3. 去 `vendor/` 前缀再匹配；
4. 以上任一步在“全局按 id 查找”时命中多个 provider → **取 context 较小值**，
   来源标注具体 provider（`models.dev:crossmodel`）。
   provider 映射命中时以该 provider 为准（它是本地端点的权威来源）。

`TestCatalogSameModelSmallerWins` 用 `crossmodel=1000000` / `liquid=1048576`
证明取 1000000 且 Detail=crossmodel。`TestBuiltinPrefixAndNonChat` 覆盖前缀命中/不命中，
且 `gpt-4` 不会前缀误配 `gpt-4office`（前缀后必须是分隔符）。

### 2.5 两个顺手收益

- **非对话模型**：目录 `modalities.output` 不含 `text` 判非对话；
  目录不可用时用 `wan*` / `qwen-image-*` / `qwen-audio-*` 前缀兜底。
  列表显示“非对话模型”，`resolveWindow` 返回 0，不参与上下文压缩。
- **`limit.output` 校验 `ai.max_tokens`**：当前模型输出上限小于 `max_tokens` 时，
  `/model list` 末尾提示
  `⚠️ ai.max_tokens=16384 超过 <model> 的输出上限 <n>（models.dev:<provider>），请下调配置`。
  目录不可用时不提示（没有依据就不提示）。

### 2.6 成本估算（附带）

`/usage` 的 Top model 之后新增一段：

```
成本估算（models.dev 公开牌价 USD/1M tokens，非账单；仅已知 token 的样本）：
  合计 ≈ $0.0123（已核价 N 个模型；未核价 M 个，token 不完整 K 个，未计入）
```

规则（宁可少算也不编）：

- Prompt/Cached/Completion 三项都已知才计入；
- **同名模型跨 provider 牌价不一致、或任一 provider 缺价时不计价**（聚合表没有 provider 维度）；
- 缓存价缺失时按输入价计（偏高的上限）；
- `tiers` / `context_over_200k` 不解析；缓存写入未单独计价。

## 3. 用量按调用类别分桶（§5）

### 3.1 辅助调用清单（程序侧逐个标注）

| 类别 | 发起位置 |
|---|---|
| `main` | `service.go Handle` 主回复链路入口 |
| `aux:compact` | `context.go summarizeChunk`（自动/手动压缩、回合内归纳） |
| `aux:mood` | `service.go SetMoodManager` 的情感判断闭包 |
| `aux:persona` | `service.go SetPersonaManager` 的人设自省闭包 |
| `aux:interject` | `interject.go draftInterjection`（旁听插话判断） |
| `aux:command_review` | `command_review.go`（AI 命令审核） |
| `aux:vision` | `vision.go describeImages`（caption 模式识图转述） |
| `aux:note` | `notes.go noteModel.Complete`（自动笔记 / `/笔记`） |
| `subagent` | `subagent.go runSubagentTask`（内部子代理独立对话） |

类别只存在于 context 值，由程序在调用点写死，模型无法填写；未知/未标注为
空串。`normalizeUsageCategory` 只接受 `[a-z0-9:_.-]`、长度 ≤48 的短标签。

### 3.2 存储与迁移

- `core.ModelUsage` 新增 `Category`；`usage_calls` 新增
  `category TEXT NOT NULL DEFAULT ''`。
- schema `user_version` 1 → 2：v1 库走 `ALTER TABLE … ADD COLUMN`，
  旧行保持空串；新库直接建带列的表。
- 新增 `usage.ByCategory` 分组；`Aggregate.Key` 承载类别。
- 空串与任何未识别标签在展示层统一归“未知类别”，**绝不并入 main**。
- `/usage` 每个 mode 分桶：主对话 / 辅助（按用途，按次数排序）/ 子代理 / 未知类别 / 总计；
  “总计”与各桶求和逐项对账。自述仍只指向 `/usage`，不读取任何桶的数字。

### 3.3 测试

- `store/usage.TestUsageCategoryBuckets`：主/辅/子代理/旧行四桶分开，
  主桶命中率不被 190-token 辅助调用稀释，总计可对账。
- `store/usage.TestUsageV1MigrationPreservesRowsAsUnknownCategory`：
  手工建 v1 库 → 升级 → 旧行仍是空类别，新行 main 单独成桶，`user_version=2`。
- `services/ai.TestUsageCommandSeparatesAuxFromMain`：真实 `/usage` 输出断言
  `主对话 调用 2 次` / `80.0%` / `aux:note：调用 2 次` / `未知类别：调用 1 次` / `总计 6`。
- `services/ai.TestUsageCostEstimateUsesOnlyUnambiguousPrices`：牌价不一致的模型不计价。

## 4. 验收

### 4.1 有证据

```
$ go build ./...      exit=0
$ go vet ./...        exit=0
$ go test ./... -count=1   连跑 3 次
```

3 次结果完全一致：除 `services/ai` 的 5 个**提示词内容**测试外，所有包 `ok`
（含新增的 `store/modelsdev`、`store/modelwin`、`tools/testpolicy`）。

这 5 个失败与本任务无关，且在本任务开工前就存在：

```
--- FAIL: TestFinalPromptRulesAppearOnce
--- FAIL: TestShippedPromptsAreLocalized
--- FAIL: TestPromptToolNamesAreRegistered
--- FAIL: TestPromptContainsNewDisciplines
--- FAIL: TestSecurityClausesLiveOnceInFinalPrompt
```

证据：在 `HEAD=85c20a8` 的**干净 worktree**（无任何 B21 改动）里跑
`go test ./services/ai/`，得到同一组 5 个 FAIL。失败内容是
`prompts/work.md` 缺少 `不复述计划`、`ask_user` 询问纪律等文本，
而 `prompts/` 下有 09:13 生成的 `work.md.bak-1212-0913` / `work.md.draft`
（不是我创建的，也不是我改的）。**我没有修改 `prompts/` 下任何文件**。
需要主人决定是否恢复提示词内容；恢复后这 5 条应转绿。

新增/改写的测试覆盖任务书 §2 的 1–9 条：

| 任务书 | 测试 |
|---|---|
| 1 未收录显示默认、不含 64000 | `TestRenderUnlistedModelUsesDefaultNot64000` |
| 2 四种来源标注 | `TestRenderShowsEverySource` |
| 3 显示/运行时一致 | `TestDisplayAndRuntimeAgree` |
| 4 ctxByProvider 覆盖 | `TestProviderOverrideWinsBothPaths` |
| 5 同名取较小值 | `TestCatalogSameModelSmallerWins` |
| 6 前缀/非对话 | `TestBuiltinPrefixAndNonChat`、`TestCatalogModalitiesMarkNonChat` |
| 7 `/model ctx` 持久化 | `TestManualWindowPersistsAcrossRestart`、`TestModelContextCommandSetsPersistentOverride` |
| 8 默认值可配置 | `TestDefaultContextWindowIsConfigurable`、`TestCompactThreshold` |
| 9 目录不可用降级 | `TestCatalogTimeoutDegradesResolution`、`TestCatalogStartDoesNotWaitForFetch`、`TestRefreshFailureKeepsPreviousCatalog`、`TestFetchIgnoresEnvironmentProxy`、`TestFetchTimeout` |

### 4.2 不能确认（真机由主人做）

- **真机 `/model list`**：`qwen3.8-flash` 是否显示 `（models.dev:…）` 取决于本机
  能否连到 models.dev。代码默认“显式代理 → 当前 provider 的代理 → 直连”，
  **不读** `HTTP_PROXY/HTTPS_PROXY`。若当前 provider 没配代理且直连不通，
  会降级为 `（内置表）1000000`（数值仍对，但来源不是 models.dev）。
  必要时在 `config.yaml` 加：
  ```yaml
  ai:
    models_dev:
      proxy: http://127.0.0.1:7890
  ```
  （我没有改 `config.yaml`。）
- **断网降级真机表现**、`/model ctx` 重启后仍在：单测已覆盖，真机待主人复跑。
- **models.dev 直连可达性**：本机只验证了经 `127.0.0.1:7890` 的拉取。
- **价格单位**：按 models.dev 公开字段理解为 USD / 1M tokens；未与账单核对。
- **环境提示**：在全新的 `git worktree`（`core.autocrlf` 把 `store/memfile/testdata`
  签出成 CRLF）里跑全量测试，`store/memfile` 的字节级断言
  `TestStatusFilterOnlyTouchesFrontmatter` 会失败（期望 LF，实际 `\r\n`）。
  主工作区（LF）连跑 3 次都没有该失败；这是签出/换行符的历史问题，不是 B21 改动。
- **`config.yaml` 的 `context_window: 65536`**：现在被忽略（启动会打提示）。
  是否删除该行由主人决定。

### 4.3 内置表里“未核实”的条目

以下条目在 models.dev@2026-12-12 目录中找不到对应 id（或只有非主 provider），
保留 B7 旧值并在代码注释里标注“未核实”，**没有凭印象改**：

`deepseek-chat`、`deepseek-reasoner`、`deepseek-v3`、`gpt-4o`、`gpt-4o-mini`、
`gpt-4-turbo`、`gpt-4`、`gpt-3.5-turbo`、`claude-3-5-sonnet`、`claude-3-opus`、
`claude-sonnet-4`、`claude-opus-4`、`qwen-max`、`qwen-turbo`、`glm-4`、
`glm-4-plus`、`moonshot-v1-32k`、`gemini-1.5-pro`、`mistral-large`、
`llama-3.1-405b`。

`kimi-k2` 目录中只有 `llmgateway=131072` 一处，已标注来源；`qwen-turbo` 目录里
没有 alibaba 条目（只有 qiniu-ai），保留旧值。

## 5. 与任务书的三处偏差（有意）

1. **`ai.context_window` 直接废弃**，没有“显式设置时仍优先”。原因见 1.1：
   部署配置里就有 `context_window: 65536`，保留它会复现本次缺陷。
2. **commit 拆分**：任务书 §6 写两个，口述要求三个。实际三个，但
   “models.dev 数据层”与“解析器/来源标注”不可拆（`resolveWindow` 直接调用
   `catalogModel`，拆开任一侧都编译不过），因此：
   - ① `01f090d` 解析器 + 默认值 + 来源标注 + models.dev 数据层/缓存；
   - ② `8947976` `/model ctx` 持久化 + `/models refresh` + 启动接线 + 示例配置；
   - ③ 调用类别分桶 + 测试 + 本报告。
3. **同名跨 provider 的“取较小值”只在全局按 id 查找时生效**；provider 名映射
   命中时以映射到的 provider 为准。理由：映射是本地端点的权威来源，
   全局最小值只用于“不知道该信哪个 provider”的情况。

## 6. 文件清单

新增：

- `store/modelsdev/`：目录解析、落盘、拉取（显式代理、超时）
- `store/modelwin/`：`/model ctx` 的手动覆盖存储（原子写）
- `services/ai/modelsdev.go`：目录缓存、后台循环、provider 映射、价格查询
- `services/ai/window_test.go`、`modelctx_test.go`、`core/modelsdev_config_test.go`

修改：

- `core/config.go`、`core/model_usage.go`
- `services/ai/models.go`、`context.go`、`commands.go`、`usage.go`、`usage_capture.go`、
  `service.go`、`subagent.go`、`interject.go`、`command_review.go`、`vision.go`、`notes.go`
- `store/usage/usage.go`
- `main.go`、`config.example.yaml`
- 测试：`context_test.go`、`usage_test.go`、`store/usage/usage_test.go`
