# B17 交付记录：回退 1<<31、4009 熔断、把命中率结构修对

## 先说结论边界

1. **代码路径与测试在本机全绿**：`go build ./...`、`go vet ./...` 退出码 0；
   `go test ./... -count=1` 连跑 3 次退出码 0（日志在 `.local-B17/run1.log`…`run3.log`）。
2. **没有任何“真机已验证生效”的新结论**。①/② 的真机行为要等你部署后看：
   - 默认 intents 应不再出现 `1<<31`；
   - 若再遇到 4009/未就绪，日志应出现“连续 3 次…已摘除 1<<24”，且退避不再涨到 60s；
   - `/usage` 的 work 命中率要拿部署后的真实数字和今天的 22.5% 比。
   本报告不写“预计提升 X%”。
3. **本报告只解释代码路径和测试证据**，不替真机下结论。

---

## 三个提交

| # | commit | 内容 |
| --- | --- | --- |
| ① | `9dd142b` | 默认不再声明 `1<<31`；按真机事实重写注释；修正“未 @ 群消息”自述语义 |
| ② | `c1c7e5e` | 4009/鉴权被拒/无 READY 的连续失败熔断；按级摘 intent；identify 退避封顶 5s |
| ③ | 本提交（代码 + 测试 + 本报告） | 时间索引/当前时间/心情移到历史之后；补齐群消息 stored 判定 |

报告随第 ③ 个提交一起入库（先提交代码，再写本文件并 amend 进同一提交）。

---

## ① 回退 `1<<31`

### 选择：保留配置项，但语义改成“显式实验开关”，默认 `false`

没有删掉常量与配置，理由：

- `qqbot.full_group_msg` 已经出现在 `config.example.yaml` 和 `core.QQBotConfig` 里，
  删掉会让旧配置的未知字段处理多一次迁移；保留成 **显式 true 才声明** 更小、更可逆。
- 以后如果平台真的开放 `1<<31`，还能用它做 A/B 对照；但默认绝不声明。
- 代码注释、示例配置、自述都改成实测事实，避免下一个人再把它当钥匙。

`adapter/qqbot.go`：

```go
// 实验位默认关闭: FeatureOn(nil)=true 的旧语义会把未授权的 1<<31 默认
// 声明出去, 真机实测会让 identify 被 4009 拒绝。这里只认显式 true。
c.fullGroupMsg.Store(cfg.FullGroupMsg != nil && *cfg.FullGroupMsg)
```

`config.example.yaml` 改为：

```yaml
full_group_msg: false              # 实验开关：identify 额外声明 1<<31。实测未授权会被 4009 拒绝并陷入退避；全量群消息请用管理端「接收所有消息」+ 1<<25
```

### `gateway.go` 注释改成实测事实

```go
// intentFullGroupMsg 只是 B16 引入的实验位, 不是接收未 @ 群消息的开关。
// 2026-12-10 真机实测(22:56-22:58):
//   - 只声明 1<<25 时收到 24 条 GROUP_MESSAGE_CREATE, 0 dropped, 连接就绪 1 次;
//   - 加声明 1<<31 后 identify 被直接拒绝, 日志连续出现「平台判定会话无效,
//     需要重新鉴权」, 退避 1→2→4→8→16→32→60s, 从未就绪。
// 全量群消息的实际打开方式是管理端「接收所有消息」开关, 事件仍走 1<<25。
// 未授权 intent 的后果是 4009 会话无效死循环, 不是 4014; 因此默认不声明,
// 仅在显式实验开关打开时才带上这一位。
```

同时把 `closeSessionTimeout = 4009` 的注释写明：真机里声明未授权 intent 走的是
**4009**，4014 一次都没出现。

### 自述语义必须一起改（否则 ① 会引入新的谎报）

B16 的 `DescribeGroupIntake` 把 `Declared` 定义成“声明了 1<<31”。默认关闭后，
如果不动它，自述会写“收不到（未声明全量群消息 intent）”，而真机明明靠 `1<<25`
收到了 24 条未 @ 群消息。这是错误的。

现在：

- `Declared` 表示“已声明群消息事件 intent（1<<25）”，不再等价于“收得到”；
- 只有 `Received`（本进程真的收到过未 @ 消息）才是硬证据；
- 已就绪但没收到过时，自述写“未知（取决于管理端「接收所有消息」开关，需实际收到才能确认）”。

测试 `TestRuntimeSelfDescriptionReportsGroupMessageIntake` 同步增加了
“已声明且就绪但没收到过 → 未知”这一例，既有的“未声明/未就绪/未声明适配层”断言都保留。

### 测试

`adapter/gateway_intents_test.go`：

- 默认 intents = `0x3000000`（`1<<25|1<<24`），不含 `1<<31`；
- 显式 `true` 才含 `1<<31`；显式 `false` 与 nil 都不含；
- 4014 的分级顺序保留 B16 语义：显式声明了实验位时，第一次先摘 `1<<31`，
  第二次才摘 `1<<24`；默认没声明实验位时，第一次 4014 直接摘 `1<<24`，不空转。

---

## ② 4009 / INVALID_SESSION 熔断

### 失败怎么定义

“identify 已发出，但本次会话没有收到 READY”算一次失败。覆盖：

- 平台回 4009（`closeSessionTimeout`）或 4004（鉴权被拒）；
- 平台发 `op=9 INVALID_SESSION` 帧；
- 握手成功、identify 发出后平台既不回 READY 也不关连接（15s 读超时）；
- 4014 也计入连续失败（但它有自己的即时分级摘除，见下）。

连不上网关（拨号/Hello 失败）不计入：那不是 intent 问题。
`failureCounted` 保证同一个会话只计一次，`closeReason` 与 `runSession`
不会双计。

### 降级顺序

连续失败计数每满 **3 次** 摘一级，进程内不恢复：

```text
第 3 次  → 摘 1<<24(群成员事件)
第 6 次  → 摘实验位 1<<31
第 9 次  → 已无可摘，保持 1<<25 裸跑，继续重试
```

`adapter/gateway.go` 的 `noteIdentifyFailure()` 实现；`multi` 状态只在
`atomic.Bool` 上 true→false，不会一摘一恢复来回抖。

会话结束时统一由 `endSession()` 读取 `identifySent/readySeen` 再计数。
这个读取必须在 `sess.run(ctx)` 返回之后：identify 是在 run 里发出的，
提前读永远是 false，会让 READY 超时/握手后无 READY 的失败完全不计入熔断。
`TestEndSessionReadsFlagsSetDuringRun` 守住这个顺序。

与 4014 的关系：

- **4014** 是平台明确拒绝 intent，保留 B16 的“先摘实验位、再摘 1<<24”；
- **4009/鉴权/无 READY** 不点名是哪一位，按任务书顺序“先 1<<24、再实验位”。
  默认配置下 `1<<31` 本来就没声明，所以第 3 次摘 `1<<24` 是第一步实际动作。

### 退避封顶

`nextDelay()` 对 `gatewayIdentifyError` 使用 **5s 上限**：

```go
var identifyErr *gatewayIdentifyError
if errors.As(err, &identifyErr) {
    wait := c.backoff.current()
    if wait > identifyRetryMax { wait = identifyRetryMax }
    c.backoff.grow()
    return wait
}
```

所以即使最小声明（裸 `1<<25`）仍然失败（例如凭据错/平台故障），
bot 也会每 ≤5s 继续尝试，不会“无限退避起不来”。
机器人被下架/封禁仍保持 5 分钟长退避，不受这个上限影响。

### 就绪日志

收到 READY 时清零连续失败、重置退避，并打一行当前生效 intents：

```text
[adapter] 事件连接已就绪: <name>, 当前 intents=0x3000000 [1<<25(群@/单聊), 1<<24(群成员)]
```

降级时也打当前 intents。定向测试的原始输出里可以看到第 4 次 identify 的位：

```text
[adapter] 连续 3 次 identify 未就绪, 已摘除群成员事件 1<<24; 当前 intents=0x82000000 [1<<25(群@/单聊), 1<<31(实验:全量群消息)]
```

### 测试

`adapter/gateway_circuit_test.go`：

- `TestThreeIdentifyFailuresDropMemberEventIntent`：3 个独立会话各计一次失败后，
  下一次 `identifyIntents()` = `0x82000000`，确认少了 `1<<24`；
- `TestSixIdentifyFailuresDropExperimentalIntent`：再 3 次后只剩 `1<<25`；
- `TestBareIntentKeepsRetryingAfterMoreFailures`：9 次以后仍是 `1<<25`，
  `nextDelay` 仍返回 >0（不会永远不再尝试）；
- `TestReadyResetsIdentifyFailureStreak`：READY 后计数清零，重新从第 3 次才摘；
- `TestIdentifyFailureBackoffIsCapped`：连续 20 次 identify 失败的退避都在
  `(0, 5s]`；bot 不可用仍是 5 分钟；
- `TestFinishSessionCountsOnlyUnreadyIdentify`：拨号失败不计数、同一会话不双计、
  READY 后正常断线清零。

---

## ③ 把命中率结构修对

### 请求形状（改后）

```text
[0]      system prompt（稳定段：persona / 覆盖 / mode / 片段 / 身份 / 自述 / 安全 / 沟通 / skills）
[.]      [前情摘要]（低频）
[.]      [长期记忆·背景参考]（低频）
[.]      历史消息（user / assistant / tool）                 ← 隐式前缀缓存的主体
[.]      动态块（system，一条）：
           [历史消息时间索引]（若 msg_timestamp 开启）
           [你当前的心情]（若 mood 开启且非 code 模式）
           === 当前时间 ===（分钟粒度）
[.]      [群聊最近消息·背景参考]（B16 注记，仍在历史之后）
[末]     本轮用户消息
```

**稳定前缀 = 动态块之前的全部消息**（system + 摘要 + 记忆 + 历史）。
动态块、群聊注记、本轮问题都不落库，也不参与“上一轮已发送前缀”。

### 两处点名的问题

1. `context.go` 的 `[历史消息时间索引]` 原来 append 在 `history...` **之前**，
   且每轮增长。现在先 `msgs = append(msgs, history...)`，再把索引放进动态块。
2. `service.go` 的 `=== 当前时间 ===` 原来在 `runtimeSystemPrompt` 里，秒级
   `now.Format("2006-01-02 15:04:05")`。现在移到 `currentTimeBlock()`，位置在
   历史之后，粒度降到 **分钟**（`2006-01-02 15:04`）。秒级对回答时间问题没有意义，
   只会让同一分钟内的两次调用也产生分歧。

### 额外搬了一处：当前心情

B15 ④ 的原方案把“当前时间、心情、发送形态变动、会话类型”都列进动态页脚；
B15 报告还明确写了“把时间挪走之后，心情就是下一个断点”。如果只搬时间索引和
当前时间、把心情留在 system prompt，生产上 `scheduleMood` 每轮 `delta≠0` 就
`Apply`，system prompt 仍会每轮变，历史仍然一个 token 都命中不到——③ 就白做。

所以这次把心情也移到动态块（`moodBlock`），位置在历史之后、当前时间之前。
这是 B15 ④ 方案的一部分，不是额外功能；`TestMoodSegmentChangesOnlyOnStateTransition`
已改成在完整请求上断言，并新增“心情不许出现在 system prompt”与“时钟前进只改
当前时间行、不改心情”的断言。

### 没有每轮 `Complete` 前重贴页脚

B15 ④ 的方案里有一个可选项：`runAgent` 每轮 `Complete` 前把页脚重贴到末尾。
本次**没有**这么做，理由：

- 页脚在 `buildReplyMessages` 里已经固定在“历史之后、用户问题之前”；
  `runAgent` 的工具循环只会在用户问题之后追加 assistant/tool，页脚不会跑到历史之前。
- 如果每次 `Complete` 都把页脚删掉再贴到末尾，它会跨过新追加的 tool 消息，
  同一轮内反而制造新的前缀分歧；而当前时间是分钟粒度，工具循环几分钟内的
  时间误差对回答“现在几点”没有实质影响。
- 页脚不落库这一条不变：它只在 `buildContextMessages` 里现拼，`session.Messages`
  一行都不改。

如果以后确实需要“工具循环中途刷新时间”，应该单独做“页脚跟随末尾”的实验，
并同时接受同轮缓存前缀变短；本次不混进来。

### 新增/更新的测试（`prompt_prefix_test.go`）

- `TestSystemPromptDoesNotChangeWhenClockAdvances`：
  时钟 +1 分钟，`systemPrompt` 逐字节相同；
- `TestClockAdvancesLeaveStablePrefixByteIdentical`（新增断言 1）：
  - +1 秒：分钟粒度下**整个请求**逐字节相同；
  - +1 分钟：从 system prompt 到历史结束**逐条消息逐字节相同**，只有动态块变；
- `TestAppendedTurnKeepsPreviousStablePrefixStrictPrefix`（新增断言 2）：
  追加一轮 user/assistant 历史后，上一次的稳定前缀仍是新请求的**严格前缀**，
  且严格前缀之后的第一条必须是新历史（不是上一轮的动态块）；
- `TestDynamicFooterNeverPersisted`：
  时间索引/心情/当前时间只出现在请求里，`ses.Messages` 条数与内容不变；
- `TestPrefixFixtureCoversEveryAssemblySegment`：
  保留原来“每段都必须真的进 prompt”的逐段点名；去掉“当前时间在 system prompt”
  这一项，新增“当前时间不得在 system prompt、但必须出现在历史之后”的断言；
- `TestMoodSegmentChangesOnlyOnStateTransition`：
  改为在完整请求上验证心情段，时钟前进时只允许当前时间行变化。

B15 原来的 `TestPromptDivergesOnlyAtCurrentTimeWhenClockAdvances` 证明的是
“当前时间是第一处断点”这个**缺陷**。按任务书要求刻意改掉它：替换成上面
`TestSystemPromptDoesNotChangeWhenClockAdvances` + `TestClockAdvancesLeaveStablePrefixByteIdentical`，
断言更强（从“只有一行变”变成“system prompt 完全不变 / 稳定前缀逐字节不变”），
不是删掉或弱化。

`timeutil_test.go` 同步更新：当前时间仍在、仍按配置时区渲染，但位置改为
`buildContextMessages` 的历史之后；`TestHistoryIndexUsesConfiguredTimezone`
新增“索引必须排在历史之后”的断言。

### 关于命中率数字

本报告不写“预计提升 X%”。真实提升只能由你部署后拿 `/usage` 的 work 命中率
和今天的 22.5% 对比。代码能保证的是：**历史之前不再有每次调用都变的内容**
（心情/时间/索引都已移走），历史本身在追加轮次后仍是严格前缀。

---

## ④ 群消息 `stored` 判定缺口

### 它到底在哪个分支

原来的这一行在 `Handle` 里：

```go
if ev.IsGroup() && s.groupAIEnabled(ev.GroupID) {
    stored := s.recordGroupMsgFrom(...)
    log.Printf("[ai] group_msg_context group=%s mentioned=%t stored=%t", ...)
    ...
}
```

在它之前还有两个早退：

1. `ev.IsGroup() && !s.perm.BotEnabled(ev.GroupID)` → 群 bot 未启用，直接 return；
2. `ev.IsGroup() && !s.groupAIEnabled(ev.GroupID)` → 群 AI 未启用，非命令直接 return。

所以“收到了，但群 bot/群 AI 没启用”时，AI 层一行都没有。真机上 `[ai]` 只有
1 行、这条一次没出现，最可能就是落在这两个分支之一（群 AI 未启用时 @ 也不会
回复，和“0 误回复”不矛盾）。

另有一条更早的路径：`community` 服务对“群 bot 未启用”的群消息会直接
`return true` 消费掉，AI 的 `Handle` 根本不会执行。这种情况下在 AI 层加日志
也补不到。

### 修法：AI 层每个分支都判定 + core 兜底

`services/ai/service.go` 的 `Handle` 现在在入口建一个只打一次的 `logIntake`，
并在每个早退分支写原因：

```text
[ai] group_msg_context group=G1 mentioned=false stored=false reason=group_bot_disabled
[ai] group_msg_context group=G1 mentioned=false stored=false reason=group_ai_disabled
[ai] group_msg_context group=G1 mentioned=false stored=false reason=command_group_ai_disabled
[ai] group_msg_context group=G1 mentioned=false stored=false reason=control
[ai] group_msg_context group=G1 mentioned=false stored=false reason=whoami
[ai] group_msg_context group=G1 mentioned=false stored=true  reason=recorded
[ai] group_msg_context group=G1 mentioned=false stored=false reason=not_recorded_empty_or_command_or_duplicate
```

正文一律不打印；只写群标识、@判定、是否入库、原因。

`core/bot.go` 增加兜底：群消息被**非 AI 服务**消费、或被 `EventPolicy` 拦下时，
补一行：

```text
[core] group_msg_intake group=G1 mentioned=false stored=false reason=handled_by_community
[core] group_msg_intake group=G1 mentioned=false stored=false reason=blocked_by_community
```

AI 服务实现 `LogsGroupIntake() bool { return true }`，所以它自己处理时不会重复打
`[core]` 行。这样每条进入 core 的群消息至少有一条判定：

- AI 看到了：`[ai] group_msg_context stored=true/false reason=...`
- 被别的服务截走/被策略拦下：`[core] group_msg_intake stored=false reason=...`

测试：

- `services/ai/group_intake_log_test.go`：群 bot 未启用、群 AI 未启用、群 AI 已启用
  三个分支各恰好一行；空正文/控制命令的原因可区分；日志不含正文。
- `core/dispatch_test.go`：非 AI 服务消费时打 `handled_by_community`；
  自报 `LogsGroupIntake` 的服务不重复打；私聊不打。

---

## 验收命令输出

环境（只作用于验收进程）：

```cmd
set GOPROXY=https://goproxy.cn,direct
```

### build / vet

```text
$ go build ./...
BUILD_EXIT=0
$ go vet ./...
VET_EXIT=0
```

### `go test ./... -count=1` 连续三次

```text
$ cmd /v:on /c "go test ./... -count=1 > .local-B17\run1.log 2>&1 & echo RUN1_EXIT=!ERRORLEVEL!"
RUN1_EXIT=0
$ cmd /v:on /c "go test ./... -count=1 > .local-B17\run2.log 2>&1 & echo RUN2_EXIT=!ERRORLEVEL!"
RUN2_EXIT=0
$ cmd /v:on /c "go test ./... -count=1 > .local-B17\run3.log 2>&1 & echo RUN3_EXIT=!ERRORLEVEL!"
RUN3_EXIT=0
```

三次 `services/ai` 用时：

```text
.local-B17/run1.log:ok  	gobot/services/ai	24.204s
.local-B17/run2.log:ok  	gobot/services/ai	25.486s
.local-B17/run3.log:ok  	gobot/services/ai	26.908s
```

`findstr /c:"FAIL" run1.log run2.log run3.log` 无输出。

### adapter 定向测试

```text
--- PASS: TestThreeIdentifyFailuresDropMemberEventIntent (0.01s)
--- PASS: TestSixIdentifyFailuresDropExperimentalIntent (0.00s)
--- PASS: TestBareIntentKeepsRetryingAfterMoreFailures (0.00s)
--- PASS: TestReadyResetsIdentifyFailureStreak (0.00s)
--- PASS: TestIdentifyFailureBackoffIsCapped (0.00s)
--- PASS: TestEndSessionReadsFlagsSetDuringRun (0.00s)
--- PASS: TestFinishSessionCountsOnlyUnreadyIdentify (0.00s)
--- PASS: TestIdentifyIntentsExcludeExperimentalFullGroupMessageByDefault (0.00s)
--- PASS: TestIdentifyIntentsIncludeFullGroupMessageOnlyWhenExplicitlyEnabled (0.00s)
--- PASS: TestIntentsDisallowedDowngradesInStages (0.00s)
--- PASS: TestIntentsDisallowedSkipsUndeclaredFullGroupMessage (0.00s)
--- PASS: TestCloseReasonsAdjustSessionState (0.00s)
```

### AI / 前缀 / 可观测定向测试

```text
--- PASS: TestGroupContextInjectedAfterHistoryByteIdenticalPrefix (0.11s)
--- PASS: TestGroupMessageContextLogsEveryAIBranch (0.12s)
--- PASS: TestGroupMessageContextLogsNotRecordedReason (0.09s)
--- PASS: TestPromptPrefixStableWhenUsageChanges (0.11s)
--- PASS: TestPrefixFixtureCoversEveryAssemblySegment (0.09s)
--- PASS: TestSystemPromptDoesNotChangeWhenClockAdvances (0.08s)
--- PASS: TestClockAdvancesLeaveStablePrefixByteIdentical (0.08s)
--- PASS: TestAppendedTurnKeepsPreviousStablePrefixStrictPrefix (0.08s)
--- PASS: TestDynamicFooterNeverPersisted (0.10s)
--- PASS: TestMoodSegmentChangesOnlyOnStateTransition (0.11s)
--- PASS: TestCurrentTimeUsesConfiguredTimezone (0.00s)
--- PASS: TestCurrentTimeInjectedAfterHistoryWithConfiguredTimezone (0.00s)
--- PASS: TestCurrentTimeHonorsConfiguredTimezone (0.00s)
--- PASS: TestHistoryIndexUsesConfiguredTimezone (0.00s)
```

原始日志在本机未提交的 `.local-B17/adapter-targeted.log`、`ai-targeted.log`。

---

## 改的文件

### ① `9dd142b`

```text
 adapter/gateway.go                | 19 +++++++++++-----
 adapter/gateway_intents_test.go   | 47 +++++++++++++++++++++++----------------
 adapter/qqbot.go                  | 30 +++++++++++++++++--------
 adapter/qqbot_test.go             |  3 +++
 config.example.yaml               |  2 +-
 core/bot.go                       |  8 ++++---
 core/config.go                    |  6 ++---
 services/ai/group_context_test.go |  2 ++
 services/ai/runtimeinfo.go        | 16 +++++++-------
 9 files changed, 84 insertions(+), 49 deletions(-)
```

- `adapter/gateway.go`：`1<<31` 注释改成实测事实；4009 注释写明不是 4014。
- `adapter/qqbot.go`：实验位只认显式 true；`DescribeGroupIntake` 语义修正。
- `adapter/gateway_intents_test.go`：默认不含实验位；显式开关才含；4014 顺序保留。
- `adapter/qqbot_test.go`：4014 顺序测试显式打开实验位。
- `config.example.yaml` / `core/config.go`：默认 `false` 与实测说明。
- `core/bot.go`：`GroupIntake` 字段语义修正。
- `services/ai/runtimeinfo.go` / `group_context_test.go`：自述按“Received 才是硬证据”改写并补测试。

### ② `c1c7e5e`

```text
 adapter/gateway.go              | 148 ++++++++++++++++++++++++++++++++++++++-
 adapter/gateway_circuit_test.go | 160 +++++++++++++++++++++++++++++++++++++++++
 2 files changed, 306 insertions(+), 2 deletions(-)
```

- `adapter/gateway.go`：连续失败计数、3/6/9 分级摘除、READY 清零与 intents 日志、
  identify 退避 5s 封顶、READY 15s 超时、单会话去重计数。
- `adapter/gateway_circuit_test.go`：新增的 6 条熔断/退避测试。

### ③ 本提交

```text
 core/bot.go                          |  22 ++++
 core/dispatch_test.go                |  89 ++++++++++++++
 services/ai/context.go               |  29 +++--
 services/ai/group_intake_log_test.go | 125 ++++++++++++++++++++
 services/ai/prompt_prefix_test.go    | 217 +++++++++++++++++++++++++++++++----
 services/ai/service.go               |  93 ++++++++++-----
 services/ai/timeutil.go              |  13 +++
 services/ai/timeutil_test.go         |  71 ++++++++----
 8 files changed, 582 insertions(+), 77 deletions(-)
```

（`docs/B17-REPORT.md` 本身随同一次提交入库，不计入上表。）

- `services/ai/service.go`：`Handle` 的 stored 判定覆盖早退分支；`runtimeSystemPrompt`
  移除时间与心情；新增 `moodBlock`；`LogsGroupIntake`。
- `services/ai/context.go`：时间索引移到历史之后；动态块（索引/心情/当前时间）
  统一追加在历史之后。
- `services/ai/timeutil.go`：`currentTimeBlock`，分钟粒度。
- `core/bot.go` / `core/dispatch_test.go`：非 AI 消费/策略拦截的兜底日志。
- `services/ai/prompt_prefix_test.go` / `timeutil_test.go` / `group_intake_log_test.go`：
  新增与更新的断言。

未改 `config.yaml`、`providers.json`、`E:\canmao-rehearsal\`、B7/B8/B9/B11–B16
既有语义（`shouldRespond` 未动、B16 群聊注记仍在历史之后、页脚不落库）。
未 push。

---

## 未完成 / 卡住

1. **①/② 的真机行为未验证**。本机连不上 QQ 平台，只能保证代码路径与单测：
   - `1<<31` 默认不声明是确定的；
   - 4009 熔断的计数/摘除/退避是确定的；
   - 平台是否真的按预期在 3 次后接受更小的 intents，要等真机日志。
2. **④ 的生产分支未从真机日志逐行确认**。我按代码路径定位到两个 AI 早退分支
   和 community 消费路径；新日志（`reason=group_ai_disabled` /
   `group_bot_disabled` / `handled_by_community`）会在下次部署后直接区分。
   如果真机仍只有 `inbound` 没有 `[ai]`/`[core] group_msg_intake`，那说明事件
   根本没进 core dispatch，需要另查适配层 `emit` 与 `Dispatch` 之间的队列。
3. **provider 是否接受“历史之后的 system 动态块”**：B16 已记录同一风险
   （注记也是历史之后的 system）。常见 OpenAI 兼容实现接受任意位置 system，
   但没有逐家实测；若某家拒绝，退路是把动态块并入最后一条 user 消息尾部
   （语义差一点，兼容性最好），本次没做这个降级。
4. **`runAgent` 中途不刷新时间**：见 ③ 的理由。长工具循环里模型看到的是本轮
   开始时的分钟时间，不是每次 `Complete` 的即时时间；这是刻意的缓存取舍。

## 建议（不在本次范围）

- 部署后先 grep 三行：
  `事件连接已就绪: .*intents=`、`连续 .* 次 identify 未就绪`、`group_msg_context`。
  如果出现“连续 3 次…已摘除 1<<24”，说明熔断按预期工作；如果裸 `1<<25`
  仍连续失败，那是凭据/平台问题，不是 intent。
- `/usage` 对比时，至少攒够与今天同量级的 work 调用；单次波动不足以判断。
- 如果命中率仍不理想，下一个断点按 B15 的表顺序查：`runtimeSelfDescription`
  里的发送形态/会话就绪状态翻转、`env` 群名变化、skills 热加载、摘要/记忆变化。
  这些都不是每轮变化，但会一次性打断前缀。

---

## 自查清单

1. **我是自己跑过全部验收命令吗？** 是。build/vet/3 次全仓测试的命令行、退出码、
   `services/ai` 用时都在上面；定向测试也贴了 PASS 行。
2. **有没有任何一处输出是推测而非实测？** 没有把推测写成实测。真机行为、
   provider 兼容性、`/usage` 提升都明确标为“未验证/待部署”。
3. **有没有改任务书范围外的文件？** 没有。改动文件全部列在上面；`core/bot.go`
   的兜底日志属于 ④ 的可观测缺口，不是顺手重构。未碰 `config.yaml`、
   `providers.json`、`E:\canmao-rehearsal\`。
4. **有没有删/弱化任何断言？** 没有。B15 的
   `TestPromptDivergesOnlyAtCurrentTimeWhenClockAdvances` 按任务书要求刻意替换，
   新断言更强；其余既有断言保留或加强（例如自述增加了“已就绪但没收到过”分支）。
5. **报告里的每个数字/文件名都真实存在吗？** 是。commit、文件、测试名、日志路径、
   退出码都来自本机实际执行；`.local-B17/` 下的日志未入库。