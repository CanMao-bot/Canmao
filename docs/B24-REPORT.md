# B24 报告：工具后台化 + 子代理单次失败不终止 + 播报不阻塞

三个 commit（第三个含本报告）：

| # | commit | 内容 |
|---|---|---|
| ① | `b862c1f` | `run_command` 超阈值自动转后台；`check_background_task`；结果回投；并发上限/超时/退出策略 |
| ② | `7ce0288` | 子代理模型调用退避重试；失败保留进展输出 `partial`/`undetermined`；上下文先截断再压缩；终态区分 |
| ③ | 本 commit | 播报与公开正文移出发送循环（独立 worker + `sendMu`）；测试；报告 |

## 做了什么

### ① 长工具自动后台化（`b862c1f`）

- `services/ai/background_tool.go`（新增）
  - `toolBackgroundManager`：有界并发（`ai.tool_background_max`，默认 4）、进程内任务表、终态查询、完成后回投。
  - 阈值 `ai.tool_background_seconds`：默认 20 秒，**负数=关闭**；0 按默认 20 处理。
  - 只对白名单工具生效（当前仅 `run_command`）；**子代理路径永远同步**（它必须拿到结果才能继续循环），短命令也完全同步。
- `services/ai/executor.go`
  - 通过阈值的工具调用：回调在独立 goroutine 继续跑，执行器立即返回
    `task_id=bg-…`，并提示模型用 `check_background_task` 查询、不要重复执行。
  - 槽位满时不排队、不无界起任务：该次调用**继续同步等待**（打 `[ai] tool_background capacity=full`）。
  - 工具级超时/取消保持原终态（`timeout` / `canceled`）；完成时把 `agent_steps` 从 `background` 收尾成 `succeeded`/`failed`，重复调用保护仍能拿回真实结果。
- 结果不丢：
  - 完成时先写回会话历史（`[后台工具结果·程序记录]` 的 system 记录，含参数摘要、错误、结果）；
  - 配置了 B19 钩子服务时，再排一个 `tool_background` 事件让父会话跑一轮继续处理；
  - 历史写入与钩子入队都失败会打日志；进程退出只记录仍在运行的数量（`main.go` 调用 `StopBackgroundTools`），执行记录保留 `background` 状态，**不伪造完成**。
- `check_background_task`：可按 `task_id` 查终态，或列出最近 10 条；只读、低风险。
- `core/config.go` / `config.example.yaml`：新增三个可调项（后台阈值、并发上限、子代理重试次数/退避基数）。

### ② 单次失败不再作废子代理（`7ce0288`）

- `services/ai/subagent_retry.go`（新增）
  - 子代理唯一模型调用入口 `completeSubagent`：**429 / 5xx / 网络中断 / 请求超时 / 空正文** 先退避重试。
  - 429 用固定更长退避（`base×4`，且不低于 200ms）；5xx/网络/空正文用指数退避；4xx（鉴权/参数）不重试。
  - **任务级取消/超时立即返回，不重试**（测试锁死：取消后只发生 1 次模型调用）。
  - 重试次数 `ai.subagent_retry_attempts`（默认 2，即最多 3 次调用）、基数 `ai.subagent_retry_base_ms`（默认 800）。
- `services/ai/subagent.go`
  - `runSubagentLoop` / `runSubagentGoal` 全部改走 `completeSubagent`。
  - 重试耗尽后**不再返回 error 把任务作废**：保留已完成的轮次、工具调用与最近结果，输出
    `partial`（“停在哪一步 / 已完成什么 / 缺什么”）；零进展时输出 `undetermined`。
  - 工具调用数超预算、轮数用尽后收尾调用失败，也同样输出 partial，而不是丢光进展。
  - `prepareSubagentContext` 改为降级顺序：**压缩到阈值 → 截断工具结果（标注“已截断，原长度 N”）→ 再压缩 → 仍超限才终止**。压缩失败（例如摘要也撞 429）不再终止任务，改为截断后继续；截断与压缩都写日志并进入最终结果。
- `services/subagent/*`
  - `StatusPartial` / `StatusUndetermined` 加入终态；`RunResult.Outcome` 让 Runner 表达“部分完成”。
  - Manager 分别计数 `Stats.Partial` / `Stats.Undetermined`，两者都**继续回投**（不会被当成失败静默丢弃），也不会被重复派发去重逻辑误判。
- `services/ai/subagent_delivery.go`、`services/hooks/service.go`
  - 推送/记忆层统一显示“部分完成 / 无法判定”；钩子事件新增 `partial` / `undetermined`，父轮次能区分“真成功”与“只做了一半”。
- 兼容性说明：goal 任务原有的 `GoalUndetermined` 仍保持 `StatusSucceeded`（B18 语义不变，判定在 `Verdict`）；新增的 `StatusUndetermined` 只用于“提前结束且零进展”的新路径。

### ③ 播报与公开正文不阻塞（本 commit）

- `services/ai/progress.go`
  - `Note` / `ToolStarted` / `ToolFinished` / 计时器只做**黑名单 + 配额/节流判定**，然后入队；真正的网络发送由独立 worker 完成。
  - `sendMu` 继续串行化“发送 + 写历史”，发送顺序 = 历史顺序；`msg_id` + 递增 `msg_seq` 语义未动。
  - 配额语义保持“**不发**”：命中配额/节流/黑名单时直接拒绝，不留在队列里等轮次结束。
  - `Stop` 先发完已接受的播报再返回，避免历史缺条或排在最终结论之后。
- `services/ai/qq_message.go`
  - 模型正文（`publishToolProgress`）也送进同一个 worker：既不在模型循环里等网络，也与进度播报共用 `sendMu`，避免并发分配 `msg_seq` 造成乱序。
  - 没有播报器的轮次（如钩子轮次）仍走原有同步路径，行为不变。
- 测试写法：仓库的 `tools/testpolicy` 禁止“墙钟轮询/耗时阈值”断言。新测试改成用 channel/任务完成信号同步；`progress_async_test.go` 用“发送函数卡在 release 上时 Note 仍返回”证明非阻塞，不比较耗时。

## 验收命令输出

最终树（包含本报告前最后一次代码改动 = `main.go` 退出日志；报告本身不影响代码）：

```
$ go build ./...
exit=0（无输出）

$ go vet ./...
exit=0（无输出）

$ go test ./... -count=1     （最终树连续 3 次）
RUN5: exit=0，31 个包 ok，无 FAIL   （.local-b24-run5.log）
RUN6: exit=0，31 个包 ok，无 FAIL   （.local-b24-run6.log）
RUN7: exit=0，31 个包 ok，无 FAIL   （.local-b24-run7.log）
RUN8: exit=0，31 个包 ok，无 FAIL   （.local-b24-run8.log，提交后整洁树复跑）
```

过程中的两次失败与处理（如实记录；失败那两次的日志已被后续重跑覆盖）：

- 最初一次全量测试在 `tools/testpolicy` 失败：新测试用了 `time.Sleep + time.Now` 轮询和 `time.Since` 阈值。已改成 channel/完成信号同步，**不是**加 allowlist 绕过。
- 随后 `TestBackgroundConcurrencyCapFallsBackToSync` 首次尝试失败。定位是**测试自身的调度假设**：两条真实长命令争 1 个槽位，在整机高负载时第一条完成后的 `agent_steps` 写入被 SQLite 锁拖慢，第二条的同步返回超过测试给的 2 秒窗口；不是后台逻辑错误。改成“测试直接占住唯一槽位 + 单条长命令”后不再依赖两条命令的时序竞争。
- 两次修正都只改测试与退出日志，没有放宽任何行为断言；最终树连续 3 次全绿。

## 改的文件

### ①（`b862c1f`）
- `services/ai/background_tool.go`（新增）：后台任务管理、查询工具、结果回投、退出策略。
- `services/ai/background_tool_test.go`（新增）：句柄/短命令/并发上限/取消/超时/策略。
- `services/ai/executor.go`：阈值内同步、超阈值交后台、槽位满同步等待、step 状态收尾。
- `services/ai/service.go`：注册 `check_background_task`、保存钩子服务、后台管理器字段。
- `services/ai/hook_turn.go`：`SetHookService` 同时保存给后台工具用。
- `core/config.go`、`config.example.yaml`：后台阈值/并发上限与子代理重试配置。

### ②（`7ce0288`）
- `services/ai/subagent_retry.go`（新增）：429/5xx/网络/超时/空正文分类与退避；取消不重试。
- `services/ai/subagent_resilience_test.go`（新增）：429 重试、连续失败 partial、超大结果截断、压缩后仍超限才终止、取消不重试、退避分类。
- `services/ai/subagent.go`：模型调用入口、partial 结论、上下文降级、goal 同步改造。
- `services/ai/subagent_delivery.go`：partial/undetermined 的推送与记忆层文案。
- `services/ai/goalaudit_test.go`：适配 `runSubagentGoal` 新签名（断言未改）。
- `services/subagent/subagent.go` / `manager.go`：新终态、Outcome、计数与回投。
- `services/subagent/partial_test.go`（新增）：partial/undetermined 是终态且必须回投。
- `services/hooks/service.go`：partial/undetermined 钩子事件。

### ③（本 commit）
- `services/ai/progress.go`：入队 + worker + 配额判定 + Stop 排空。
- `services/ai/qq_message.go`：公开正文走同一 worker。
- `services/ai/progress_async_test.go`（新增）：发送阻塞时 Note 仍返回、并发顺序、配额不排队、Stop 排空。
- `services/ai/progress_test.go`、`progress_note_test.go`、`responsiveness_test.go`：适配异步发送（等待完成信号），断言未放宽。
- `main.go`：退出时记录仍在运行的后台工具数量。
- `docs/B24-REPORT.md`：本报告。

## 有证据

| 任务书要求 | 证据（测试 → 断言） |
|---|---|
| 超阈值立刻返回句柄 | `TestAutoBackgroundReturnsHandleThenInjectsResult`：1 秒阈值后拿到 `bg-…`；任务状态 `running` |
| 结果稍后可查、完成回投 | 同上：`check_background_task` 取回 `bg-output-中文`；会话历史最后一条是 `[后台工具结果·程序记录]` 且含 task_id |
| 短命令行为不变 | `TestShortCommandStaysSynchronous`：20ms 命令原样返回，结果里没有 `task_id`，后台任务表为空 |
| 并发上限生效 | `TestBackgroundConcurrencyCapFallsBackToSync`：测试占住唯一槽位，长命令仍同步等待、不创建后台任务，释放后返回同步结果 |
| 取消/超时有终态 | `TestBackgroundTaskCanceledByContext`（`canceled`）、`TestBackgroundTaskTimesOut`（`timeout`），都通过任务完成信号查询终态 |
| 429 不终止且重试 | `TestSubagentRetries429AndContinues`：第 1 次 429、第 2 次成功，`calls=2`，结果不是 partial |
| 连续失败 → partial 且写明进展 | `TestSubagentConsecutiveFailuresReturnPartialWithProgress`：先执行 1 次工具，再连续 429；`Outcome=partial`，结论含“已完成 1 轮”“1 次工具调用”“缺：”和工具结果标记 |
| 超预算截断后继续 | `TestSubagentOversizedToolResultIsTruncatedAndLoopContinues`：200000 字符结果被截断，第二次请求体含“已截断/原长度 200000”，任务继续完成，最终结果含 `【上下文处理】` |
| 压缩后仍超限才终止 | `TestPrepareSubagentContextTerminatesOnlyAfterDegrade`：先压缩（notes 含“压缩”），无工具可截断，最终 `errors.Is(err, errSubagentContextOverflow)` |
| 取消不重试 | `TestSubagentCancelIsNotRetried`：取消后返回 `context.Canceled`，模型调用次数为 1 |
| 429 与 5xx 区分 | `TestSubagentRetryDecisionClassifiesFailures`：429 固定 400ms、500/503 指数基数、401 不重试、空正文/解析失败重试 |
| partial/undetermined 是终态且回投 | `services/subagent/partial_test.go`：两种状态 `Terminal()` 为真，`Delivery.Pushed` 为真，`Completed` 不增加 |
| 播报不阻塞模型循环 | `TestProgressNoteDoesNotBlockModelLoop`：发送函数卡在 `release` 时，3 次 `Note` 仍全部返回；放行后 3 条发完 |
| 并发顺序正确不重复 | `TestProgressConcurrentEnqueueKeepsOrderAndNoDuplicates`：20 条并发入队，发送顺序=历史顺序，无重复 |
| 配额是“不发”不是“排队” | `TestProgressQuotaDropsInsteadOfQueueing`：群配额 1，后续 Note 返回 false，队列与 pending 均为 0 |
| Stop 不丢已接受的播报 | `TestProgressStopDrainsAcceptedSends`：Stop 前入队 3 条，Stop 返回后 3 条都发完且历史顺序一致 |
| B9 msg_seq 继续绿 | `adapter/progress_seq_test.go` 在最终 3 次全量测试中均通过 |

## 自检清单（AGENTS.md §10）

1. 是否自己跑过全部验收命令？**是**（build/vet 各 1 次，最终树 `go test ./...` 连跑 3 次）。
2. 有没有输出是推测而非实测？**否**；报告里的数字都来自 `.local-b24-run5/6/7.log`。
3. 有没有改任务书范围外的文件？**没有**；只改了 `services/ai`、`services/subagent`、`services/hooks`、`core/config.go`、`config.example.yaml`、`main.go` 退出日志与测试/报告。未碰 `E:\canmao-rehearsal\`、`config.yaml`、`providers.json`、`prompts/`。
4. 有没有删/弱化断言？**没有**。既有测试只做了两类适配：等待异步发送完成（`waitIdle`/channel）、`runSubagentGoal` 新签名多传一个 `subagentProgress`；断言文本与阈值未放宽。两次测试失败都是改测试的同步方式，不是加 allowlist 或 `t.Skip`。
5. 报告里的数字/文件名是否真实存在？**是**（commit、日志、测试名均可在仓库中核对）。

## 不能确认

- **真机未验。** 本报告不声称“已验证生效”。以下三项只有小炎能算数：
  1. 派一个会撞 429/超时的子代理，确认返回 `partial` 而不是 `task_failed`，且结论里有进展；
  2. 跑一条 40 秒命令，确认超过 20 秒阈值后拿到 `task_id`，稍后 `check_background_task` 能取回结果；
  3. 长任务期间播报是否即时出现、发送变慢时轮次是否不被拖住。
- 后台工具是**进程内**的：进程退出即丢失，执行记录保留 `background` 状态；不会跨重启恢复。这是明确的“丢弃 + 留痕”策略，不是“保证完成”。
- 自动后台化目前只覆盖 `run_command`（任务书的最小集合）。`opencode_task`/`browser` 等仍同步，避免扩大行为变更面。
- 429 的退避是固定倍数（base×4，最低 200ms），没有解析 `Retry-After`；真实平台若给出更长的 Retry-After，仍会按本地配置重试。
- 上下文降级里的“压缩”仍依赖摘要模型；摘要调用失败时只截断工具结果，不再终止任务，但也不会生成新的历史摘要（会在结果与日志里注明）。
- 播报的“已接受”不等于“网络已成功”：`Note` 返回 true 表示已入队且占用配额，最终发送失败只记 `progress_delivery_failed`，不会回滚配额或重试。
- 公开正文改为经 worker 发送后，`publishToolProgress` 的返回时机不再同步；`responsiveness_test.go` 已改为等待消息到达（2 秒上限），断言内容未变。

## 建议（不在本次范围内）

- 若要覆盖 `opencode_task`/`browser` 的后台化，建议单独评估它们的结果结构与取消语义，不要直接复用 `run_command` 的句柄文案。
- 可考虑让 429 解析 `Retry-After` 并作为退避下限；本次为保证可预测性没有引入。
- `publishToolProgress` 与工具内部的发送仍未完全串行（例如工具自身发文件/截图）；若真机出现 `msg_seq` 乱序，下一步应在适配层按 target 加发送串行锁，而不是继续在 ai 层堆队列。
