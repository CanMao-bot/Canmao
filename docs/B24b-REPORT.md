# B24b 报告：后台工具完成后真的跑一轮（aux:bgtool）+ 429/5xx 退避重试

基线：`fd2a914`（B24 ③）。本报告对应一个 commit（含代码、测试与本文件）。

## 0. 先说清楚“跑一轮没有”这件事

小炎核 `services/ai/background_tool.go` 发现“注入有、跑一轮 ❌ 没有”。源码位置没错：
`background_tool.go` 里**没有** `BeginRun` / `runAgent`，因为跑一轮不在这个文件里，
而是 `complete()` 把事件入队到 B19 的 `store/hooks`，由 `hooks.RunHookTurn` 跑
`BeginRun → buildReplyMessages → runAgent → FinishRun`。

但“没有跑一轮”这个结论在 HEAD 上**无法被否定，也从未被证明**：此前没有任何测试覆盖
`后台完成 → 钩子入队 → 合并 → 父会话跑一轮` 这条链路。所以本次做了两件事：

1. 补端到端测试，证明这条链路真的会跑（不是只注入）；
2. 修掉链路上四处确实残缺/错误的地方（见下）。

如果真机上此前确实没跑起来，从源码看只有三种可能（我只能列可能，不能替真机下结论）：
- `hooks.Config.DropOnGroupError=true`：群内 `GetGroupInfo` 失败会整批判 `group_gone` 丢弃；
- 那一轮模型调用本身撞 429/网络失败，重试耗尽后批次 `failed`；
- 父会话作用域/用户与事件不匹配，被 `Validator` 判 `parent_invalid`。

## 1. 后台工具完成 = 注入 + 跑一轮（§1）

改动：`services/ai/background_tool.go`、`services/hooks/service.go`、
`services/ai/hook_turn.go`、`store/hooks/hooks.go`、`store/session/run.go`、`main.go`。

### 1.1 复用 B19，不新造调度器

- 事件类型抽成常量 `hookstore.EventToolBackground = "tool_background"`，仍走
  `store/hooks` 的唯一键 `(task_id, event)` 幂等、合并窗口、每小时上限、队列上限。
- 跑一轮仍是 `hooks.Service.runBatch → Runner.RunHookTurn`，AI 侧
  `BeginRun → buildReplyMessages → runAgent → FinishRun` 一行未复制。
- 未 `announce` 的群：`RunHookTurn` 原有的 `if req.Scope == "group" && !req.Announce`
  分支继续负责“去掉出站工具 + 不发最终回复”，没有新增判断。

### 1.2 类别标签 `aux:bgtool`（之前是 `aux:hook`）

- `hooks.TurnRequest` 新增 `UsageCategory`，由 `hookUsageCategory(batch.Events)` 推导：
  **整批都是 `tool_background` 事件** → `aux:bgtool`；混入子代理/定时任务事件 → 仍
  `aux:hook`（不把别人的成本算到后台工具头上）。
- `RunHookTurn` 只接受 `aux:*` 前缀（否则回落 `aux:hook`），再挂到本轮每个模型调用。
- `/usage` 的 `categoryBucket` 本来就把任意 `aux:*` 独立成行，因此 `aux:bgtool` 可直接看到；
  测试里对 `renderUsage` 的输出做了逐字断言。

### 1.3 注入内容可读且不顶爆上下文（之前最多 8000 字原始输出）

`formatBackgroundInjection` 现在是结构化记录：

```
[后台工具结果·程序记录] 后台任务 bg-… （run_command）完成（耗时 3s）
命令: go build ./...
退出码: 0
输出摘要:
<前 20 行 / 900 字>
…（中间省略 N 行）…
<后 15 行 / 600 字>
说明: 这是程序记录的后台结果，不是用户发言；完整输出可用 check_background_task 查询。
```

- 退出码来自子进程错误文本（`exit status N`），取不到就写“未知”，**不猜 0**；
- 摘要按“行数 + 字符数”双重封顶：短行日志不会塞进几百行，长行日志也不会撑爆窗口；
- 完整结果仍留在进程内任务表，`check_background_task` 最多取 6000 字。

### 1.4 未 `announce` 的群不发消息（语义决定，必须写清楚）

`hooksEventForBackground` 的 `Announce` 从**硬编码 true** 改为 **false**：

| 场景 | 注入历史 | 跑一轮 | 发消息 |
|---|---|---|---|
| 私聊 | ✅ | ✅ | ✅（`Scope != "group"` 不受 announce 影响） |
| 群，无 announce 声明 | ✅ | ✅ | ❌（B19 工具过滤 + 不投递最终回复） |
| 群，`spawn_subagent`/定时任务显式 `announce=true` | ✅ | ✅ | ✅（与 B19 一致） |

理由：后台工具（`run_command`）**没有**“允许主动发言”的声明入口；按 B19
“未声明就不向群里说话”处理，比默认主动发言更安全，也符合任务书 §1 “未 announce 的群
注入并跑轮、但不发消息”。没有为此新增任何判断（`RunHookTurn` 既有分支原样生效）。
如果希望群内也播报，下一步应给 `run_command` 加显式 announce 参数，而不是把默认值改回 true。

### 1.5 崩溃恢复（选 (b)：判失败 + 留痕，不注入不跑轮）

事实：后台任务是进程内 goroutine，重启后没有人能再写回结果，但 `agent_steps` 里那条
`background` 状态会永远留着。

实现：`store/session.RecoverBackgroundSteps` + `ai.Service.RecoverBackgroundTools`
（`main.go` 在 `ai.New` 之后调用一次）：

- 扫描 `agent_steps.status='background'`（join `agent_runs` 取 session_id）；
- 逐条改成 `failed`，result 写
  `[进程重启] 后台任务随进程退出中断，结果未知；命令可能已执行，请先核对再决定是否重跑。`；
- 每条打 `[ai] tool_background_orphan step=… run=… session=… name=…`，最后一行汇总
  `tool_background_recover_done count=N`。

为什么选 (b) 而不是 (a)（注入说明并跑一轮）：重启往往正好发生在限流/崩溃之后，
启动即触发模型调用会放大一次风暴；而且此刻没有可信的“结果”可讲，注入只会让模型
猜。执行记录里的 `failed + 结果未知` 是给人看的、可核对的终态；需要补做时由人决定。

## 2. 429 / 5xx 退避重试（§1.5）

改动：`services/ai/retry.go`、`services/ai/subagent_retry.go`。

### 2.1 HTTP 边界现在会重试 429 与 5xx

`requestModelMethod` 原来只重试 `connection_interrupted`，现在由
`modelRetryDecision` 统一判定：

| 失败 | 重试 | 退避 |
|---|---|---|
| 429 | ✅ | 指数，起始 **2s**、翻倍、封顶 **30s**（2s→4s→8s…），最多 3 次重试（共 4 次尝试） |
| 5xx（500–599） | ✅ | 同上 |
| 连接中断 / 空响应 / JSON 截断 | ✅ | 沿用原来的 250ms→500ms→1s（换一次新 transport） |
| 400 / 401 / 403 / 其它 4xx（含上下文超限） | ❌ | 立即返回；重试只会再花一次额度 |
| `ctx` 已取消 | ❌ | 请求前后都先看 `ctx.Err()`，取消立即返回 |

- 退避实现只有一份：`retryBackoffCapped(base, attempt, max)`
  （`retryBackoff` 变成它的 8s 封顶特例，子代理曲线不变）。
- 留痕沿用原格式：`[ai] model_retry attempt=N reason=rate_limited backoff_ms=…`
  （reason 取值 `rate_limited` / `server_error` / `connection_interrupted`）。
- **剩余预算不够一次退避时立刻收手**，并把 429/5xx 这个真实原因交回上层；
  否则会把它伪装成 `ctx` 超时，partial 文案就说不清是限流还是网络。
- 重试耗尽才失败，文案带“因限流中断：429 限流，已自动重试 N 次仍失败…”；
  子代理 `subagentFailureText` 对 `http_429` 加前缀“因限流中断，”，
  配合已有的 `partialSubagentResult` 就是“因限流中断，…已完成 X 轮、Y 次工具调用”。

### 2.2 与 B24 ② 的关系（没有回退）

B24 ② 的子代理层重试（`completeSubagent`，429 固定 `base×4`、5xx 指数）**原样保留**；
新增的是更底层的 HTTP 重试。两层会叠加，但总时长仍被 `ai.timeout`（默认 120s）的
同一个 deadline 截断，而且“剩余预算不足就收手”避免了无意义的长睡。
测试里既保留了对子代理层退避决策的断言，也新增了 HTTP 层的 429 断言。

## 3. 文件清单

新增
- `services/ai/model_retry_test.go`：HTTP 层 429/5xx/401/取消/退避曲线
- `services/ai/bgtool_hook_test.go`：后台完成 → 注入 → 跑一轮 → `aux:bgtool`；5→1；群静默；重启恢复；退出码/摘要
- `services/hooks/usage_category_test.go`：批次 → 用量的分桶规则
- `docs/B24b-REPORT.md`：本文件

修改
- `services/ai/retry.go`：`modelRetryDecision` / `modelRetryFailure` / 429+5xx 退避
- `services/ai/subagent_retry.go`：`retryBackoffCapped` 单一实现；partial 文案“因限流中断”
- `services/ai/background_tool.go`：事件常量、announce=false、`aux:bgtool` 依据、退出码、结构化摘要、重启恢复入口
- `services/ai/hook_turn.go`：按 `TurnRequest.UsageCategory` 打桶（仅接受 `aux:*`）
- `services/hooks/service.go`：`TurnRequest.UsageCategory`、`hookUsageCategory`、`RunOnce`
- `store/hooks/hooks.go`：`EventToolBackground` 常量
- `store/session/run.go`：`RecoverBackgroundSteps`
- `main.go`：启动时 `aiSvc.RecoverBackgroundTools()`
- `services/ai/client_retry_test.go`：把“429/500 不重试”的旧断言改成“400/401/403 不重试 + 200 非法 JSON 不重试”
- `services/ai/security_test.go`：5xx 现在会重试，调用次数断言改为 `1+modelRequestAttempts`（去重语义未变）
- `services/ai/subagent_resilience_test.go`：partial 文案断言新增“因限流中断”

## 4. 有证据

全部来自本机实测；日志在 `.local.b24b-*.log`（未入库）。

### 4.1 验收命令

| 命令 | 结果 |
|---|---|
| `go build ./...` | exit=0 |
| `go vet ./...` | exit=0 |
| `go test ./... -count=1` 第 1 次 | exit=0，31 个包 `ok`（`.local.b24b-run1.log`） |
| 同上第 2 次 | exit=0，31 个包 `ok`（`.local.b24b-run2.log`） |
| 同上第 3 次 | exit=0，31 个包 `ok`（`.local.b24b-run3.log`） |

### 4.2 三个“全量并行下才复现”的老毛病，各单独连跑 10 次

| 测试 | 实际所在包 | 10 次结果 | 单次耗时 |
|---|---|---|---|
| `TestRunShell` | **`services/shell`**（不是 workspace；`services/shell/shell_test.go:15`） | 10/10 exit=0 | 1.16–1.39s |
| `TestAppendKeepsConcurrentMessagesAcrossStores` | `store/session` | 10/10 exit=0 | 0.078–0.112s |
| `TestSpawnReturnsBeforeRunnerFinishes` | `services/subagent` | 10/10 exit=0 | 0.011–0.030s |

脚本 `.local.b24b-repeat.cmd`，日志 `.local.b24b-runshell.log` / `.local.b24b-append.log` /
`.local.b24b-spawn.log`。**本机没有复现第 1 次全量那种 11.00s 的 `TestRunShell` 失败**；
这与“全量并行下的尾延迟”一致，不声称已修。位置更正一并写在这里：
`services/workspace` 本次未改，`TestRunShell` 也不在它里面。

### 4.3 任务书条目 → 测试

| 要求 | 测试 → 断言 |
|---|---|
| 后台完成真的跑一轮（不只注入） | `TestBackgroundCompletionRunsHookTurnTaggedBGTool`：完成后 `RunOnce` 触发 1 次模型调用；父会话最后一条 assistant 是这一轮的回复；`Stats.Rounds=1` |
| 类别 `aux:bgtool`，`/usage` 独立可见 | 同上：用量聚合里 `aux:bgtool.Calls=1`、`aux:hook` 无样本；`renderUsage` 输出含 `aux:bgtool：调用 1 次` |
| 5 条后台命令同时完成 → 只跑 1 轮 | `TestFiveBackgroundCompletionsMergeIntoOneTurn`：5 条全部 `succeeded` 后驱动一轮，模型调用 **1** 次，`Stats.Rounds=1`、`Stats.Fired=5`，`aux:bgtool.Calls=1` |
| 未 announce 的群：注入并跑轮但不发消息 | `TestBackgroundHookRunsSilentlyInGroupWithoutAnnounce`：模型调用 1 次、`drainSent` 为空、事件 `Fired=1`（不是 dropped）、回复留在父会话历史 |
| 注入内容可读、截断后不顶爆 | 同上：注入含 `命令: …`、`退出码: 0`、`输出摘要:`、`中间省略`、`BUILD-OK`；原始 300 行日志只剩 ≤ 40 行、整条记录 ≤ 3000 字 |
| 退出码不猜 | `TestBackgroundExitCodeAndOutputSummary`：成功=`0`、`exit status 2`=`2`、超时=未知；摘要头尾各留、中间省略、短输出原样 |
| 崩溃恢复：遗留“运行中”有处置 | `TestRecoverBackgroundToolsMarksOrphansFailed`：`background` 步骤变 `failed` 且含“进程重启/结果未知”；已 `succeeded` 的步骤不被改写 |
| 分桶不误伤子代理 | `TestHookUsageCategorySplitsBackgroundToolBucket`：全 bgtool→`aux:bgtool`；混入 `finished`→`aux:hook`；空批次→`aux:hook` |
| 一次 429 → 重试后成功、任务不终止 | `TestModelRetriesRateLimitThenSucceeds`：`calls=2`、返回正文、两次请求体逐字相同 |
| 持续 429 → 达到上限才失败 | `TestModelRateLimitExhaustionKeepsRateLimitReason`：`calls=modelRequestAttempts`，错误含“因限流中断/429/已自动重试3次”，`errors.As` 仍能拿到 429 |
| 401/403/400(上下文超限) 不重试 | `TestModelDoesNotRetryAuthOrBadRequest`：三种状态各只 1 次调用，且文案不含“已自动重试” |
| cancel 不重试 | `TestModelRateLimitRetryHonorsCancellation`：返回 `context.Canceled`、`calls=1` |
| 429 与 5xx 区分、退避曲线正确 | `TestModelRetryDecisionBoundaries`（429/500/503 重试，401/403/400/未知不重试）、`TestModelRetryBackoffCurve`（2s→4s→8s→16s→30s 封顶；连接中断仍 250ms 起） |
| partial 文案写“因限流中断，已完成 X 轮” | `TestSubagentConsecutiveFailuresReturnPartialWithProgress`（新增“因限流中断”断言，保留“已完成 1 轮”“缺：”） |
| B24 ②③ 不回退 | `go test ./services/ai` 全绿；`TestSubagentRetries429AndContinues`、`TestSubagentCancelIsNotRetried`、`progress_*` 全部通过 |
| 既有断言未弱化 | 唯一改动的既有断言是 `TestModelDoesNotRetryHTTPRejectionOrInvalidJSON`（429/5xx 由“不重试”变为“重试”，是任务书要求）与 `TestToolEffectIsRecordedWhenModelFailsAndMessageIsDeduplicated`（5xx 会重试，调用次数从 2 改为 `1+modelRequestAttempts`，去重与副作用断言完全保留） |

### 4.4 没有 t.Skip

本 commit 没有新增 `t.Skip`，也没有删测试。

## 5. 自检

1. 自己跑过全部验收命令？**是**：build/vet 各 1 次；全量 3 次；三个老 flaky 各 10 次。
2. 有没有推测当实测？**没有**。上文所有次数、耗时、断言都来自 `.local.b24b-*` 日志或测试名。
3. 有没有超出范围？**没有**：只改 `services/ai`、`services/hooks`、`store/hooks`、
   `store/session`、`main.go` 一行启动调用、测试与本报告。未碰 `E:\canmao-rehearsal\`、
   `config.yaml`、`providers.json`、`prompts/`；未改 B7–B24 的任何既定语义。
4. 有没有新造第二套调度器/新表/内存队列？**没有**：事件仍落 `hook_events`，
   合并/限额/幂等全在 `services/hooks`；新增的 `RunOnce` 就是原来的 `tick` 导出，
   供测试显式驱动一轮，不参与生产调度。
5. 报告里的数字/文件名真实存在？**是**（测试名、包名、日志名均可在仓库与本机核对）。

## 6. 不能确认

- **真机未验。** 以下都由小炎验收，我不写“已验证生效”：
  1. 跑一条超阈值长命令 → 转后台 → 完成后它自己接着说话；
  2. `/usage` 里 `aux:bgtool` 有独立计数；
  3. 真机 429 时任务不再直接落 partial。
- **群内默认不发消息**是本次的语义决定（见 §1.4）。若真机测试在群里做，会看到
  “注入并跑了一轮但没有新消息”，这是按任务书 §1 的行为，不是链路没跑。
  需要群内播报请显式声明 announce（当前 `run_command` 没有这个入口）。
- **双层重试会叠加**：HTTP 层 3 次 + 子代理层（默认 2 次）。上限仍由同一 deadline 截断，
  但最坏情况下一次子代理调用可能发出十几次请求；如果真机额度吃紧，下一步应把两层合并成
  一个重试预算（本次按“B24 ② 不许回退”保留原样）。
- 429 退避没有解析 `Retry-After`，固定 2s/4s/8s；平台若要求更长冷却，仍可能提前重试。
- 崩溃恢复只处理 `agent_steps`，**不会**恢复命令本身（进程内 goroutine 无法复活），
  也不会替人决定“要不要重跑”。
- `TestRunShell` 的全量并行尾延迟没有复现，也没有修；10 次单跑只能说明“单独跑很稳”，
  不能说明全量并行下不再偶发。
- 五个后台任务合并后的那一轮，注入的是 5 条独立摘要（每条 ≤3000 字）；单条已封顶，
  但没有对“合并后总注入量”再做二次裁剪。若一次涌入几十条，仍可能明显吃掉上下文，
  目前靠 B19 的批上限（默认 10）兜底。
