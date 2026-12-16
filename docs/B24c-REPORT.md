# B24c 报告：`spawn_subagent` 的终态（成功/部分/失败/超时）唤醒主 agent

基线：`77f290b`（B24b）。本报告对应一个 commit（含代码、测试与本文件）。

## 0. 先说清楚这条“真空档”原来是什么样

小炎定位到三行事实，我核过源码，结论一致：

- `services/hooks/service.go:179`：`TaskCompleted` 开头 `if t.Hook == nil { return }`
  → 不绑 `HookTarget` 就什么都不发生。
- `services/hooks/service.go` 的事件映射早就覆盖全部终态（`finished / partial /
  undetermined / failed / timeout`），**缺的不是映射，是绑钩子的人**。
- `HookTarget{}` 全仓只有 `services/ai/sched_agent.go` 一处构造；`services/ai/subagent.go`
  里 `Hook` 出现 0 次。所以 `spawn_subagent` 派出去的子代理：成功走 B13 `deliver()`
  推一条消息，失败/超时同样只是推一条，**模型不被唤醒**。B19 的“注入 + 跑一轮”实际上
  只对定时任务那条路生效。

本次只做一件事：把 spawn 接到 B19 的钩子链上，并处理“别和 B13 回投各说一遍”。

## 1. 改了什么（按任务书七条）

### 1.1 `spawn_subagent` 绑 `HookTarget`（父会话 = 发起者当前会话）

`services/ai/subagent.go`

- 新增 `(*Service).subagentHookTarget`：构造与校验沿用 `sched_agent.go` 那套——
  `ParentSession > 0`（`HookTarget.Valid()`）、父会话存在、`se.Scope` 与本次
  `sessionScope(ev)` 一致、群内 `se.GroupID` 一致；任一不满足就 **返回 nil 并留一行
  `[subagent] hook_skipped reason=…`**，退回 B13 回投语义，绝不把事件写进一个不确定的会话。
- 新增 `(*Service).currentSessionID`：本轮 run 的 `SessionID` → `core.UsageSession` →
  按作用域 `session.Lookup`。**只读不建**：派活时不顺手创建新会话。
- 深度：`depth > 0` 直接不绑（manager 的 `Spawn` 本来就会以 `ErrHookScope` 拒绝
  子代理自设钩子；这里提前不绑，嵌套调用行为不变）。

### 1.2 🔴 不与 B13 回投重复说话

`services/subagent/manager.go`：完成处（`runTask`）新增一条程序侧不变量：

```go
hooked := snap.Hook != nil && sink != nil
if notify && status != StatusCanceled && !hooked {
    m.deliver(t)
}
```

- 绑了钩子 → 不再 `deliver()`：钩子那一轮本身就是对外输出，两条都发等于同一终态说两遍。
- `sink == nil`（钩子服务没接线）→ 仍走回投，宁可照旧推一条，也不让结果消失。
- **没绑钩子的调用方完全不变**（B13 向后兼容）：`TestTaskWithoutHookStillDelivers`、
  `TestEnableDeliveryWithNilHookFallsBackToDelivery` 守着这条。

### 1.3 🔴 前台/后台三种情况分开处理

| 情况 | 行为 | 实现位置 |
|---|---|---|
| `background=true` | 派发时绑钩子；终态唤醒跑一轮 | `subagentHookForSpawn(true, hook)` |
| `background=false`，前台窗口内完成 | **不绑钩子**，结果直接回工具输出；主 agent 本来就在跑，不额外触发一轮 | `subagentHookForSpawn(false, hook)`（返回 nil） |
| `background=false`，前台超时转后台 | **在转后台的同一步**补绑钩子 | `Manager.EnableDeliveryWithHook(id, hook)` |

`EnableDeliveryWithHook` 的三条语义：

- 任务仍在跑 → 绑钩子 + `notify=true`，返回 `finished=false`；
- 任务恰好已终态 → **不绑钩子、不回投**，返回 `finished=true`，调用方把结果直接交给模型
  （钩子事件已经错过，绑了也不会跑；只保留一次输出）；
- `h == nil` → 完全等价于旧的 `EnableDelivery`（行为一字不变）。

前台窗口默认仍是 90 秒。为了能测“超时转后台”，`Service` 加了一个未导出字段
`foregroundWait`（0 = 90 秒），只有测试会设它——不是为了改生产行为。

### 1.4 🔴 failed / timeout 必须唤醒，注入内容带失败摘要

- `services/subagent/subagent.go`：`RunResult` 与 `Task` 各加两个字段
  `ErrorKind`（失败类别短标签）、`Progress`（失败前已完成什么），manager 在快照里带出来。
  这样钩子不用解析错误文本猜原因，展示层也不用猜。
- `services/ai/subagent_retry.go`：新增 `subagentErrorKind(err)`，把失败归到
  `超时（墙钟预算耗尽）/ 已取消（调用方中断）/ 被拒绝（权限或策略）/ HTTP 429 限流 /
  服务端 5xx / … / 执行错误`。`subagentRunner.Run` 是所有失败路径的唯一收口，在这里补齐类别。
- `services/ai/subagent.go`：`runSubagentLoop` / `runSubagentGoal` 的取消/超时返回带上
  `Progress: prog.describe()`（“已完成 N 轮、M 次工具调用（最近一步：…）”），
  不再只剩一个 `ctx.Err()`。
- `services/hooks/service.go`：`hookPayload` 改成结构化正文：

  ```
  终态: 失败（failed）
  任务: <≤200 字，单行>
  错误类别: HTTP 429 限流
  已完成: 已完成 2 轮、3 次工具调用（最近一步：run_command）
  摘要: <≤400 字>
  错误: <单行、清洗后、≤400 字>
  已有产出: <≤4000 字>
  ```

  - 原始错误**只留第一行**（`oneLine`）：请求体转储、堆栈、长 JSON 一律不进注入；
  - 清洗不复制：`hooks.Service.SetSanitizer(redactSensitive)`，由 `ai.SetHookService`
    把 B22 那一份原样注入进来；本包不写第二套正则；
  - `ErrorKind` 缺失时写“未标注（执行器没有给出失败类别，不要据此猜原因）”，不猜；
  - `Progress` 缺失时写“无可复用的进展（任务在产出结论前终止）”，不让父会话以为有产出。

### 1.5 `cancelled` 是否唤醒：**选「不唤醒」**

`StatusCanceled` 不再映射成 `cancelled` 事件入队，而是留一行日志后返回：

```go
s.cfg.Logf("[hook] skipped task=%s event=cancelled parent=%d reason=user_cancelled", …)
```

理由：用户主动取消之后再跑一轮只会白烧额度；留日志是为了事后能区分“没唤醒”与“没收到事件”。
测试 `TestCancelledTaskIsNotEnqueuedButLogged` 断言落库为 0 条、`Accepted=0`、日志含
`task=… user_cancelled`。

### 1.6 类别标签仍是 `aux:hook`

spawn 的钩子事件是 `finished/partial/undetermined/failed`，`hookUsageCategory` 按原规则
（整批都是 `tool_background` 才记 `aux:bgtool`）落到 `aux:hook`。子代理自身的模型调用仍在
`subagent` 桶，定时任务仍在 `aux:sched`。测试断言用量聚合里
`aux:hook.Calls=1`、`aux:bgtool` 无样本、`subagent.Calls=1`，并对 `renderUsage` 输出
逐字断言 `aux:hook：调用 1 次`。

### 1.7 防风暴沿用 B19

没有新增任何合并/限额逻辑：5 个失败任务各自入 `store/hooks`，`RunOnce` 一轮合并成一次
`RunHookTurn`。`MaxBatch`、每会话/全局每小时上限、队列上限、崩溃恢复三态一条没动。
未 `announce` 的群仍是 `RunHookTurn` 既有分支（去掉出站工具 + 不投递最终回复）。

### 1.8 新增的工具参数 `announce`（唯一一处参数面变化）

`spawn_subagent` 增加 `announce`（boolean）。**群聊默认 true**，私聊无影响：

- 理由：群里的派活是回应群里那条消息，按 B13 一直都会回报结果；若默认 false，
  群里会“醒了但不说话”，等于把原有行为悄悄取消；
- 需要静默的内部任务显式 `announce=false`（仍注入、仍跑一轮、一条群消息都不发，B19 语义）；
- `background_tool.go` 里 B24b 留下的注释 `要群里播报请用 spawn_subagent(announce=true)`
  现在有了对应入口。

工具描述同步改为“子代理结束时（成功、部分完成、失败、超时都算）会唤醒本会话跑一轮”，
并去掉了原先“完成后结果会主动推送”的说法。

## 2. 行为变化（必须让接盘的人知道）

1. **后台 spawn 不再走 B13 回投**：私聊与 `announce=true` 的群里，用户看到的仍是一条消息，
   但那条来自钩子轮的最终回复，而不是 `subagentDelivery` 的格式化推送。报告长度判定
   （长结论走 `reports/*.md` 附件）仍由钩子轮的 `deliverFinalReply` 负责，
   `formatSubagentTask` 的“推送失败已写入记忆层”那行不会再出现在子代理推送里。
2. **群内 `announce=false` 时群里看不到结果**（注入 + 跑一轮仍在进行，历史里也有）。
   这是任务书 §1.7 要求的语义，不是链路没跑。
3. **绑了钩子的任务在 dedup 窗口内的行为变了**：`delivery` 永远为空，所以
   `reusableLocked` 会把“同一 scope + 同一 task”的重派一直判成“已存在相同任务”，
   直到 `DedupTTL` 到期。结果是“不会重复派发”，代价是“相同任务重派会被拒一次”。
   我没有伪造一个 `Delivery{Pushed:true}` 去绕开它：宁可少派一次，也不要因为假回投
   让同一终态真的说两遍。若真机上觉得碍事，正确的改法是在 `Task` 上记录“钩子已交付”，
   而不是复用 `Delivery`（本次不动，属可选的下一步）。
4. `cancelled` 事件不再产生（见 §1.5）。

## 3. 改了哪些文件

生产代码：

- `services/ai/subagent.go`：hook target 解析、`announce`、前台窗口、`EnableDeliveryWithHook`、
  `Progress/ErrorKind` 收口、工具描述。
- `services/ai/subagent_retry.go`：`subagentErrorKind`。
- `services/ai/hook_turn.go`：`SetHookService` 顺带注入 B22 清洗器。
- `services/ai/service.go`：`foregroundWait`（测试可设，默认 90 秒）。
- `services/subagent/subagent.go`：`RunResult/Task` 的 `ErrorKind`、`Progress`。
- `services/subagent/manager.go`：快照带两个新字段、`hooked` 不重复回投、
  `EnableDeliveryWithHook`。
- `services/hooks/service.go`：取消不唤醒 + 日志、`SetSanitizer`、结构化失败摘要。

测试（新增 3 个文件，21 个顶层用例）：

- `services/ai/spawn_hook_test.go`：后台/前台/超时三态、失败与超时唤醒、5 个失败合并、
  未 announce 的群、嵌套与跨群不绑、真实执行器的超时类别与进展、类别分类表。
- `services/subagent/hook_delivery_test.go`：绑钩子只交 sink 不回投、无钩子仍回投、
  前台窗口内不绑、超时补绑、转换瞬间已终态只一次输出、快照带失败事实。
- `services/hooks/cancel_payload_test.go`：取消不入队但有日志、失败摘要不含原始错误/凭据、
  超时标签与事件名。

没有改 `store/hooks`、没有新表、没有第二套调度器；没有 `t.Skip`；没有删改既有断言。

## 4. 有证据

全部来自本机实测。

| 命令 | 结果 |
|---|---|
| `go build ./...` | exit=0 |
| `go vet ./...` | exit=0 |
| `go test ./... -count=1` 第 1 次 | exit=0（31 个包 `ok`） |
| 同上第 2 次 | exit=0 |
| 同上第 3 次 | exit=0 |

新增用例单独跑：`services/ai` 17 条 `--- PASS`（11 个顶层 + 6 个子用例）、
`services/subagent`+`services/hooks` 10 条 `--- PASS`，全绿。

### 任务书条目 → 测试

| 要求 | 测试 → 断言 |
|---|---|
| §1.1 spawn 绑 HookTarget（父会话=发起者会话） | `TestBackgroundSpawnWakesParentExactlyOnce`：`done.Hook.ParentSession == 本轮会话 id`；`TestNestedSpawnDoesNotBindHook`（顶层绑、depth=1 不绑）；`TestHookTargetRejectsMismatchedGroup`（群标识不符不绑） |
| §1.2 同一终态只产生一次对外输出 | `TestHookBoundTaskIsHandedToSinkInsteadOfDeliver`（sink 1 次、deliver 0 次）；`TestBackgroundSpawnWakesParentExactlyOnce`（私聊只发 1 条消息、模型调用正好 2 次 = 子代理 1 + 钩子 1）；`TestTaskWithoutHookStillDelivers`、`TestEnableDeliveryWithNilHookFallsBackToDelivery`（B13 对未绑钩子调用方不变） |
| §1.3 后台 → 绑钩子 + 终态唤醒 | `TestBackgroundSpawnWakesParentExactlyOnce`：`Stats.Rounds=1/Fired=1`，父会话出现一条钩子注入 |
| §1.3 前台窗口内完成 → 不额外跑一轮 | `TestForegroundSpawnInWindowRunsNoExtraTurn`（模型调用 1 次、`Rounds=0`、`aux:hook` 调用 0、`drainSent` 为空）；`TestForegroundCompletionInWindowBindsNoHook`（派发时 `Hook==nil`、sink 空） |
| §1.3 前台超时转后台 → 从转换点补绑 | `TestForegroundTimeoutConvertsToHookTurn`（返回“已自动转为后台执行”、`done.Hook != nil`、`Rounds=1`、只发 1 条）；`TestEnableDeliveryWithHookBindsHookOnlyAfterTimeout`（转换前无钩子、转换后 sink 收到 1 次、deliver 0 次）；`TestEnableDeliveryWithHookOnFinishedTaskDoesNotDoubleOutput`（转换瞬间已终态 → 不绑不回投，`finished=true`） |
| §1.4 失败/超时唤醒，带失败摘要 | `TestFailedSubagentWakesParentWithDigest`（注入含 `event=failed`、`终态: 失败（failed）`、`错误类别: 执行错误`、`已完成: 已完成 1 轮…`；不含 `sk-live-…`、不含第二行转储；含 `<REDACTED:bearer:`）；`TestTimeoutSubagentWakesParent`（`终态: 超时（timeout）`）；`TestSubagentTimeoutCarriesKindAndProgress`（**真实执行器**超时：注入含 `错误类别: 超时（墙钟预算耗尽）` 与 `已完成: 已完成 0 轮…`）；`TestFailedPayloadCarriesDigestWithoutRawError`（payload 去掉凭据、去掉第二行、≤2000 字）；`TestSubagentErrorKindClassification`（6 类） |
| §1.5 cancelled 不唤醒 + 留日志 | `TestCancelledTaskIsNotEnqueuedButLogged`（落库 0 条、`Accepted=0`、日志含 `user_cancelled`） |
| §1.6 标签 `aux:hook` 且 `/usage` 可分别看到 | `TestBackgroundSpawnWakesParentExactlyOnce`：`aux:hook.Calls=1`、`aux:bgtool` 无样本、`subagent.Calls=1`，`renderUsage` 含 `aux:hook：调用 1 次` |
| §1.7 5 个失败 → 只跑 1 轮 | `TestFiveFailedSubagentsMergeIntoOneTurn`：5 个任务都是 `StatusFailed`，模型调用 1 次、`Rounds=1/Fired=5`、只发 1 条消息 |
| §1.7 未 announce 的群注入并跑轮但不发消息 | `TestSpawnHookStaysSilentInUnannouncedGroup`：模型调用 2 次（子代理 + 钩子轮）、`drainSent` 为空、`Fired=1`（不是 dropped）、注入仍落进父会话历史 |
| 不许弱化既有断言 | 未改任何既有测试文件；`go test ./...` 三次全绿（含 B9/B13/B19/B21/B22/B23/B24①②③/B24b 全部用例） |

## 5. 不能确认

- **真机未验，我不写“已验证生效”。** 需要小炎自己跑：派一个注定失败的子代理
  （跑必然非零退出的命令），确认主会话被唤醒并主动报告/重派，而不是只推一条消息就没下文。
  本机所有证据止于进程内测试与日志。
- **“失败”这条主路径在测试里用 fake runner 触发**：`TestFailedSubagentWakesParentWithDigest`
  与 `TestFiveFailedSubagentsMergeIntoOneTurn` 的 `StatusFailed` 来自测试注入的失败执行器
  （带凭据的错误文本），真实执行器的失败**类别**与**进展**由
  `TestSubagentTimeoutCarriesKindAndProgress` 覆盖（超时路径）。也就是说：
  “真实模型返回 401/参数错”这类失败，代码路径与超时同源（都在 `subagentRunner.Run`
  收口），但我没有用真实 HTTP 401 端到端跑过一条 spawn → 失败 → 唤醒。
- **“注定失败的子代理”在你的实现里可能表现为 `partial` 而不是 `failed`**：B24 ② 的语义是
  单次模型调用失败不再作废任务。若子代理跑完命令后模型自己总结“失败了”，任务终态往往是
  `succeeded/partial`（事件名 `finished/partial`），注入里的“失败”信息来自模型的自述而非
  程序判定。要让程序侧判失败，得用 `task_mode=goal` + 验收检查失败，或让它超时。
  这不是缺陷，是 B24 ② 的既定语义，但会直接影响真机那一眼看到的是什么。
- **群聊默认 `announce=true`** 是我的产品判断（见 §1.8），任务书没规定默认值。
  若你希望默认静默，改一行即可（`announce := scope == "group"` → `false`）。
- **dedup 窗口变长**（§2.3）只做了推理与手工推演，没有专门测试；它不影响任何既有断言。
- 钩子轮次同样受 B19 的每会话每小时 6 轮上限约束：短时间连续失败很多次时，后面的失败
  会被 `hourly_limit_session` 丢弃（这是防风暴的本意，不是本次能改的）。
- 钩子轮自己也可能调用 `spawn_subagent`（钩子轮里 spawn 照样绑钩子）。我没有加链条上限，
  只依赖 B19 的小时上限与合并窗口兜底；如果真机出现“唤醒 → 又派 → 又唤醒”的循环，
  需要下一个任务加一条显式禁令（本次不做，避免扩大范围）。
