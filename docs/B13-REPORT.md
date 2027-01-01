# B13 报告：子代理附件化 / 播报入历史 / 抑制原因日志 / SQLITE_BUSY 调查

- 日期：2026-12-10
- 任务书：`E:\Canmao\TASK-B13.md`
- 纪律：四个 commit；只 `git add` 自己列的文件；未 push；未碰 `E:\canmao-rehearsal\`、`config.yaml`。
- 提交：
  - `49d4c49` fix(ai): 子代理回投复用长汇报附件链路…（①）
  - `0e01697` feat(ai): 播报发送成功后写入本轮会话历史…（②）
  - `2394012` chore(ai): 四条播报抑制分支各打一行结构化日志…（③）
  - 第四个提交：本报告（④ 调查结论 + 全部验收证据）。

## ① 子代理回投接上「长汇报转 .md 附件」

### 1.1 根因（按任务书，未重复定位）

`services/ai/subagent_delivery.go` 原来自己 `formatSubagentDelivery(t, 2000)` →
`push()` → `core.SplitMessageChunks(text, 1800)` → `TextSegment` 直发；
全文件不引用 `deliverFinalReply`。所以长结论只能变成多条 1800 字纯文本，
只有推送**失败**时才 `saveFallback` 落记忆层。

### 1.2 做法：抽出唯一实现，主回复与子代理共用

`services/ai/report.go`：

- 新增 `replyRoute`（`ev` / `group` / `groupID` / `userID` / `failure`）。
  事件路径带 `ev`，保留 `bot.Reply` 的引用与分段语义；子代理路径只有作用域。
- `deliverFinalReply(ctx, ev, reply)` 现在只是
  `deliverReply(ctx, routeForEvent(ev), reply, nil)` 的一层薄壳。
- `deliverReply` 是**唯一**的「阈值判定 → `reports/*.md` 落盘 → 上传 → 短摘要」
  实现：`needsReportFile` / `writeReportFile` / `reportExtension` /
  `shortConclusion` / `reportAttachmentWarn` / `rememberReportFailure` 全部复用，
  没有第二份平行判定。`summaryFn` 只影响摘要文案，不影响是否转附件。
- `uploadReport` / `sendReportText` / `rememberReportFailure` 改成接收 `replyRoute`，
  事件路径行为不变（仍走 `qqMessageTargetFor` + `sendQQMessage`）。

`services/ai/subagent_delivery.go`：

- `Deliver` 保留原有的「群主动消息闸门 → 目标校验 → 失败降级记忆层」三段结构。
- 正文投递改为
  `deliverReply(runCtx, routeForScope(...), formatSubagentDelivery(t, 0), subagentDeliverySummary)`：
  - 长结论 → 附件 + 一条短摘要；
  - 短结论 → 仍直发文本（`route.reply` 保持原来的 1800 字分段直发），不发附件；
  - 作用域路径的发送错误通过 `route.failure` 回传，失败仍走 `saveFallback`。
- `subagentDeliverySummary` 的摘要只含：`[后台子代理<状态>] <id>`、`结论:`（或 `原因:`）、
  `产出文件:`——**不靠截断正文冒充摘要**；完整输出进 `.md`。
- `subagent.Task` 补 `ActorID`（`manager.snapshot()` 一并复制）。理由：回投要在
  **子代理执行时的同一个工作区**里写 `reports/`；群工作区由群标识决定，但
  `workspace.Scope` 要求事件里有真实身份，缺发起人时用机器人自身标识占位，
  不伪造普通用户。`Task` 快照里的 `ActorID` 不会被 `formatSubagentTask` 输出，不新增泄漏面。

### 1.3 行为对照

| 场景 | 旧行为 | 新行为 |
|---|---|---|
| 长子代理结论 | 多条 1800 字纯文本 | `reports/*.md` + 1 条短摘要（结论+产出文件+附件名） |
| 短子代理结论 | 1 条文本 | 1 条文本，**不发附件** |
| 附件上传失败 | 不适用 | 摘要 + `附件发送失败，完整报告已保存: <path>`，文件保留，WARN + 记忆层 |
| 平台推送失败 / 群不允许主动消息 | `saveFallback` | 不变：仍 `saveFallback`，`Delivery.FallbackPath` 非空 |

### 1.4 测试（真实输出）

```text
$ go test ./services/ai -count=1 -run "Progress|Subagent" -v
--- PASS: TestProgressNoteQuotaIsStricterInGroups (0.01s)
--- PASS: TestProgressNoteRemovesEmptyTalkAndTruncates (0.00s)
--- PASS: TestProgressTrackerRespectsMaxAndThrottle (0.00s)
--- PASS: TestProgressTimerBroadcastsWhenNothingHappened (0.01s)
--- PASS: TestProgressFailureBypassesThrottleButHonorsMax (0.00s)
--- PASS: TestProgressFactsDescribeActionWithoutToolIdentifier (0.00s)
--- PASS: TestProgressBroadcastTextNeverContainsToolLogs (0.00s)
--- PASS: TestSentProgressIsWrittenIntoSessionHistory (0.07s)
--- PASS: TestSuppressedProgressNeverEntersHistory (0.00s)
--- PASS: TestConcurrentProgressHistoryKeepsSendOrder (0.01s)
--- PASS: TestFinalReplyDoesNotRepeatSentProgress (0.06s)
--- PASS: TestLongSubagentReportGoesThroughAttachment (0.07s)
--- PASS: TestShortSubagentDeliveryStaysPlainText (0.17s)
--- PASS: TestSubagentAttachmentFailureKeepsContentAndPath (0.07s)
--- PASS: TestSubagentContextExcludesMainSessionHistory (0.08s)
--- PASS: TestSubagentToolWhitelist (0.08s)
--- PASS: TestSpawnFromSubagentIsRejectedByDepth (0.08s)
PASS
ok  	gobot/services/ai	0.749s
```

新增断言要点：

- `TestLongSubagentReportGoesThroughAttachment`：`uploads==1`、`texts==1`（不再是多条
  1800 字）、摘要不含正文段落且 `len([]rune(text))<=500`、摘要含 `结论:` 与
  `产出文件:`、`.md` 文件内容含完整输出且上传的文件名就是它。
- `TestShortSubagentDeliveryStaysPlainText`：`texts==1 && uploads==0`，`reports/` 下无文件。
- `TestSubagentAttachmentFailureKeepsContentAndPath`：附件失败仍 `Pushed=true`（正文已送达）、
  本地报告完整、降级正文含 `附件发送失败` 与路径、日志含
  `WARN report_attachment_failed` 与 `40093002`。
- 既有 `TestPushFailureFallsBackToScopedMemory`（三条失败路径）与
  `TestPushSuccessDoesNotWriteFallback` 未改断言，继续 PASS。

## ② 播报写入本轮会话历史

### 2.1 缺口与实现

任务书的纠正照做：播报是**边跑边发**的（`progress.go` 的 ticker 与
`ToolStarted`/`ToolFinished`），缺的是**对 session 没有任何写入**。

- `startProgress` 从 `runContextKey` 取本轮 `run.SessionID`，给 tracker 装
  `record`：`s.session.Append(id, []Message{{Role:"assistant", Content:"[已播报给用户] "+text}}, 0)`。
  `progressHistoryMark = "[已播报给用户] "`。
- `emit`：四道闸（泄漏/停止/配额/节流）之后，在**同一个 `sendMu` 临界区**内
  `send` 成功 → `remember`。因此历史顺序 = 真实发送顺序，且不会重复。
- `Stop()` 在关闭 `stopCh` 后**再取一次 `sendMu`**：等在途的那条「发送+落历史」结束才返回，
  避免它在 `FinishRun` 读完会话之后才写，造成历史缺条或排在最终结论之后。
- 被 `progressTextLeaks` / `stopped` / 配额 / 节流拦掉的一律不写（`remember` 只在发送成功后调用）。
- `progress_seq_test.go`（B9 的 msg_id/seq 复用）未改，继续 PASS；播报正文不进入
  `deliverFinalReply` 的入参，长度阈值仍只按最终汇报正文算。

### 2.2 测试

- `TestSentProgressIsWrittenIntoSessionHistory`：真实 `Service` + 真实 session store +
  真实 `run`，`Note()` 播报后 `Store.Get` 读到
  `role=assistant`、含 `[已播报给用户]` 与播报正文；再用
  `buildContextMessages(stored, "")` 断言**下一轮 messages 里看得到**。
- `TestSuppressedProgressNeverEntersHistory`：泄漏 / 节流 / 配额 / stopped 四种抑制，
  历史条数始终等于发送条数。
- `TestGroupQuotaSuppressesBothSendAndHistory`：群 `group_max_per_turn=1`，第二条
  既不发送也不写历史。
- `TestConcurrentProgressHistoryKeepsSendOrder`：16 个 goroutine 并发 `emit`
  （发送里插入 200µs 延迟放大窗口），断言 `sent` 与 `history` **逐条同序**、无重复。

## ③ 四条抑制分支的结构化日志

`emit` 里四条静默 return 现在各打一行（不带播报正文）：

```text
[ai] progress_suppressed reason=leak
[ai] progress_suppressed reason=stopped
[ai] progress_suppressed reason=quota
[ai] progress_suppressed reason=throttle
```

原 `reason=tool_log_leak` 按任务书统一为 `reason=leak`（`docs/B11-REPORT.md:45`
描述的是 B11 当时的日志名，属历史记录，未回改）。
测试日志里可直接看到四种原因各出现一次：

```text
2026/12/10 07:51:16 [ai] progress_suppressed reason=leak
2026/12/10 07:51:16 [ai] progress_suppressed reason=throttle
2026/12/10 07:51:16 [ai] progress_suppressed reason=quota
2026/12/10 07:51:16 [ai] progress_suppressed reason=stopped
```

## ④ SQLITE_BUSY：隔离复现失败，但全量并行下**复现成功**

### 4.1 干净环境下的隔离复现（任务书要求的第一步）

```text
$ tasklist | findstr /i "go.exe compile.exe link.exe"
（无输出）
```

第一次出现的 `go.exe`（PID 56856）已核实是我自己上一条 `go env` 的瞬时进程，
复查时机器上没有其它 Go 测试/构建。

```text
$ go test ./store/session -count=30
ok  	gobot/store/session	46.998s
```

```text
$ cmd /v:on /c "go test ./store/session -count=30 & echo SESSION30_EXIT=!ERRORLEVEL!"
ok  	gobot/store/session	45.686s
SESSION30_EXIT=0
```

**隔离 30 轮 ×2 全绿，未复现。**

### 4.2 复现：全量测试并行负载下，同一失败形态再次出现

第一次跑验收 `go test ./... -count=1` 时命中（这是改动后第一次全量，非压测命令）：

```text
[session] 已迁移 3 条旧会话记录
[session] 已迁移 2 条旧会话记录
--- FAIL: TestAppendKeepsConcurrentMessagesAcrossStores (5.35s)
    session_tx_test.go:439: b-0: database is locked (5) (SQLITE_BUSY)
FAIL
FAIL	gobot/store/session	6.782s
```

与 B12 报告里的失败**逐字同形**（同一测试、同一 `b-0`、同一 `session_tx_test.go:439`）。

说明：那一次我用 `& echo EXIT=%ERRORLEVEL%` 回显退出码，`%ERRORLEVEL%` 在命令行解析时就展开，
回显不可信；该轮的判定以日志里的 `FAIL` 行为准。后续验收命令改用
`cmd /v:on ... !ERRORLEVEL!`。

随后做的两组定向实验：

| 实验 | 命令 | 结果 |
|---|---|---|
| 双进程负载 | `go test ./... -count=1` 与 `go test ./store/session -count=10` 同时跑 | 两边输出全是 `ok` 行，无 FAIL（`session` 25.772s） |
| 定向压测 | 全量在跑的同时 `go test ./store/session -count=300 -run TestAppendKeepsConcurrentMessagesAcrossStores -v` | 300 个 `--- PASS`，`findstr "--- FAIL"` 无命中 |

### 4.3 抓到的具体对象

- **哪个 Store 实例**：`b`（`openTwoStores` 的第二个实例），失败在第 0 条消息
  （`errCh` 里拼成 `b-0`）。
- **哪个文件路径**：两个 Store **共用同一个目录**——`session_tx_test.go:322-337`
  `openTwoStores(t, dir)` 收的是同一个 `dir := t.TempDir()`，两次 `New(dir)` 打开的是
  同一个 `session.db`（各自一个 `MaxOpenConns(1)` 连接池）。
- **具体 SQL**：`Store.Append` 每次尝试是「读快照 + 条件写」两条语句，报错可能来自任一条：

  ```sql
  SELECT id, scope, group_id, user_id, title, summary, mode, messages, created_at, updated_at, revision
    FROM sessions WHERE id=?           -- getByIDLocked
  UPDATE sessions SET messages=?, updated_at=?, revision=revision+1
    WHERE id=? AND revision=?           -- CAS 写
  ```

  `Append` 只把 driver 错误原样返回（`return nil, err`），**没有把 SQL 文本包进错误**，
  所以仅凭这条 `SQLITE_BUSY` 无法区分是 SELECT 还是 UPDATE 被挡。
- **busy_timeout 的设置有据可查，但「这一条等了几秒」没有单独测到**：
  `store/schema/pragma.go` 的 `BusyTimeoutMS=5000`，`PRAGMA busy_timeout` 在 sqlite C 层
  就是 `sqlite3_busy_timeout(db, N)`（`modernc.org/sqlite@v1.56.0/lib/sqlite.go:10343`），
  `pragma_test.go` 也读回 `5000`。但那一次测试只打印了**整个用例**的 5.35s：
  它既可能是 `b` 等满 5s 才报错，也可能是 `b` 立即报错、5.35s 来自另一个 goroutine
  在重负载下的 12 次提交。**这两者没有被区分开**，所以不能据此断言「pragma 生效且等满」。

### 4.4 结论三栏

**已证实**

1. 失败形态：`Append` 路径上的 `SQLITE_BUSY`，实例 `b`、第 0 条，测试耗时 5.35s，
   包耗时 6.782s；与 B12 记录逐字同形。
2. 该测试是「同一 `session.db` + 两个 Store 实例（两个连接池）」的结构
   （`openTwoStores` + 同一个 `t.TempDir()`），不是各用各的临时目录。
3. `busy_timeout=5000` 在连接上是**设置过且能读回**的（`pragma_test.go`；driver 把该 PRAGMA
   落到 `sqlite3_busy_timeout`）。但失败那次 `b` 实际等待了多久没有单独计时。
4. 只在**全量并行负载**下出现；隔离 30 轮 ×2、双进程 10 轮、定向 300 轮均未出现。
5. `store/session` 本次**一行未改**（四个 commit 的文件清单里没有它）。

**未复现**

- 隔离 `go test ./store/session -count=30`（两次：46.998s / 45.686s，exit=0）。
- 双进程并行 10 轮（25.772s，全 ok）。
- 定向 `-count=300`（300 PASS，0 FAIL）。
- 所以「只要跑 30 轮就能稳定复现」这个说法不成立。

**假设（未证实）**

- 假设 A（写锁被拖过 5s）：持锁方不是某条长事务——本包最长的写事务是
  `GetCurrent`/`Create`/`Switch` 的 `BEGIN IMMEDIATE`（只做几次读写），`Append` 的
  UPDATE 是单语句自动提交，按代码路径没有能占住写锁 5 秒的地方；更可能是一次提交
  在机器级 IO/CPU 饥饿下被拖过 5s（当时全量并行跑着 `services/ai`、`store/memfile`、
  `services/shell` 等 fsync 密集型用例）。能解释「只有全量时偶发」，但没抓到持锁连接的调用栈。
- 假设 B（`b` 的连接上没有 busy handler，立即失败）：`PRAGMA busy_timeout` 是**每连接**设置，
  若该连接曾被回收/重建，新连接会退回 0。测试只打印总耗时，无法排除这一条。
- 两条假设都**未证实**；没有抓到失败瞬间的临时目录路径（`t.TempDir()` 进程退出后未保留）。

### 4.5 为什么这次没有改代码

任务书给的三条修法都不对症，且会引入副作用，所以**没有动手**：

- `busy_timeout` 挪进 DSN：它解决的是「新开的连接没带 busy handler」。假设 B 若有证据，
  这条确实对症；但现在没有证据（隔离/定向压测都读回 5000 且不复现），而假设 A 下它完全无效。
  在拿到「失败时连接上的 busy_timeout 是 0」之前，改 DSN 属于顺手重构。
- 在该测试里显式串行化：会把「跨 Store 并发追加不丢更新」这一被测语义直接抹掉，属弱化测试。
- 捕获 BUSY 重试：正是任务书禁止的做法，会把问题藏起来。

也没有新增任何 `t.Skip`、没有改 `session_tx_test.go`、`pragma_test.go`。

## 五、验收

### 5.1 `go vet` / 空白检查

```text
$ go vet ./...
VET_EXIT=0

$ git diff --check
DIFFCHECK_EXIT=0
```

### 5.2 全量测试连跑 3 次

```text
$ cmd /v:on /c "go test ./... -count=1 ... & echo RUN1_EXIT=!ERRORLEVEL!"
RUN1_EXIT=0

$ cmd /v:on /c "go test ./... -count=1 ... & echo RUN2_EXIT=!ERRORLEVEL!"
RUN2_EXIT=0

$ cmd /v:on /c "go test ./... -count=1 ... & echo RUN3_EXIT=!ERRORLEVEL!"
RUN3_EXIT=0
```

三次日志中 `findstr /c:"FAIL" /c:"SQLITE_BUSY"` 均无命中。第 3 次的关键行：

```text
ok  	gobot/adapter	1.287s
ok  	gobot/services/ai	42.875s
ok  	gobot/services/file	3.921s
ok  	gobot/services/subagent	0.130s
ok  	gobot/store/session	1.501s
```

（此前 §4.1 已单独复跑 `store/session -count=30` exit=0。）

### 5.3 既有断言一条没弱化

- `services/file/access_test.go`：未修改（本次四个 commit 的文件清单里没有 `services/file`）。
- `adapter/progress_seq_test.go`、`services/ai/progress_test.go`、`progress_leak_test.go`、
  `report_test.go`、`store/session/pragma_test.go`：文件未改，随包 PASS。
- 只新增测试，没有删/改任何既有断言，没有 `t.Skip`。

### 5.4 改的文件

- `services/ai/report.go`（+104/−18）：`replyRoute` + `deliverReply`，`deliverFinalReply` 变薄壳，
  上传/摘要/失败降级按 route 复用（①）。
- `services/ai/subagent_delivery.go`（+105/−46，重写）：回投走 `deliverReply`，长结论转附件、
  短结论直发、失败仍 `saveFallback`（①）。
- `services/ai/subagent_delivery_test.go`（+141/−0）：长/短/附件失败三条用例（①）。
- `services/subagent/subagent.go`（+4/−0）、`services/subagent/manager.go`（+1/−0）：`Task.ActorID`（①）。
- `services/ai/progress.go`（+39/−1、+4/−0）：播报落历史、`Stop` 等发送、四条抑制日志（②③）。
- `services/ai/progress_test.go`（+196/−0）：历史可读、抑制不写、群配额、并发顺序（②）。
- `docs/B13-REPORT.md`：本报告（④）。

## 六、自检清单

1. 自己跑过全部验收命令？**是**（vet / diff --check / 3 次全量 / `store/session -count=30` / 定向测试）。
2. 有推测而非实测的输出？**否**；§4.4「假设」栏与「未证实」写明了边界。
3. 改了任务书范围外的文件？**否**（未碰 `store/session`、`config.yaml`、`E:\canmao-rehearsal\`）。
4. 删/弱化断言？**否**（只新增测试）。
5. 报告里的数字/文件名真实存在？**是**（均来自本轮命令输出与 `git log/status`）。
