# B11 报告：播报去噪 / 群娱菜单 md 化 / 富媒体链路查清

- 日期：2026-12-09
- 任务书：`E:\Canmao\TASK-B11.md`
- 纪律：三个 commit（① 播报去噪 ② 菜单 md+分页 ③ 富媒体链路 + 探测脚本）；只 `git add` 自己列出的文件；不 push；不真连 QQ。

## 一、P0：播报把工具日志吐给用户

### 1.1 来源定位（文件:行）

实录正文：

```text
[本轮工具执行记录]
qq_send_message [succeeded]: 消息已发送到当前会话。
```

这不是 `progress_note` 的返回值，也不是 `services/ai/progress*.go` 里直接拼的模板。来源链如下：

1. `services/ai/executor.go:31` `func (s *Service) runTrace(id int64) string`
   - `services/ai/executor.go:39`：`trace := "[本轮工具执行记录]\n"`
   - `services/ai/executor.go:41`：`fmt.Sprintf("%s [%s]: %s\n", step.Name, step.Status, truncateRunes(step.Result, 500))`
   → 实录的标题行、`qq_send_message`、`[succeeded]`、`消息已发送到当前会话。` 全部由这一处逐字拼出。
2. `services/ai/service.go:677-684`（B11 修改前）：Agent 返回错误时
   `failure := "处理已中断: " + err.Error()`，随后把 `trace` 拼进 `failure`，
   再交给 `deliverFinalReply` 发到聊天。**这是唯一会把 `runTrace()` 原文发给用户的路径。**
3. `store/session/run.go:187-190`：`FinishRun` 还会把同一条 trace 作为
   `Role: "assistant"` 的消息写进会话历史。它不是直接发送，但会让模型在下一轮把工具日志当成
   “自己说过的话”再抄出来。属于同一泄漏面的次要入口。

`progress_note` 的实际返回值是 `tracker.Note(...)` 的 `message`
（成功为“已播报进度”，失败为配额/空内容说明），见 `services/ai/progress_note.go:23`，
不包含 trace。问题不在 `progress_note`，在上面的中断说明拼接。

### 1.2 修复

1. **机器黑名单**（`services/ai/progress.go`）：
   - `progressToolName`：全小写下划线标识符（`qq_send_message` / `get_chat_history` / `run_command`）；
   - `progressStatusWord`：`succeeded|failed|pending|running|rejected|cancelled|canceled|ok`；
   - `progressSelfTalk`：`消息已发送|正在发送|发送成功|已回复|回复成功|操作成功|发送失败`；
   - `progressExitCode`：`exit status/code N`、`退出码 N`、`错误码 N`。
   - `progressTracker.emit` 在真正发送前调用 `progressTextLeaks`，命中就**整条不播**并打
     `progress_suppressed reason=tool_log_leak`。
2. **模板不再说工具名**（`services/ai/progress.go`）：
   - 新增 `humanToolLabel`：`run_command → 命令`、`opencode_task → 代码任务`、
     `browser → 网页浏览`、`desktop_screenshot → 桌面截图`；
   - `describeToolActivity` / `ToolFinished` 改用人类动作名，默认分支只写“正在处理任务”，
     不把未知工具名直接塞进正文。
3. **失败细节不再原样播报**：`toolFailureKind` 只返回“哪一类失败”（被拒绝/参数无效/执行失败等），
   不再拼接 `exit status 1` 这类原始错误文本。
4. **模型补话**：`sanitizeProgressNote` 在删空转词后再次过黑名单；模型把
   `qq_send_message [succeeded]: 消息已发送` 抄回来时整条丢弃，不做半句替换。
5. **中断说明**：`services/ai/executor.go` 新增 `runStepSummary`，只报告“执行了 N 个操作、
   其中 M 个已完成”；`service.go` 的中断正文改用摘要，不再拼接 `runTrace`。
6. **发送边界兜底**：`services/ai/report.go` 的 `deliverFinalReply` 先用
   `stripToolLogLines` 删除“执行记录标题行 / 工具名 [状态]: …”行；删完为空就整条不发送。
   这样即使上游还有别的路径拼进 trace，用户也看不到。

### 1.3 策略选择：没值得说的事就不播报

选择**“完全不播报”**，不是“清洗后再播”。理由：

- 实录那种场景本轮只调了 `qq_send_message`，没有慢操作、没有失败，按 B9 的触发条件本来就不该有
  中间播报；“消息已发送”是自指空转，说与不说是同一个信息量。
- 清洗后播报会留下“【进度】已进行 3 秒”这种没有信息增量的句子，仍会占用群聊每轮 1 条的配额，
  挤掉真正有用的失败播报。
- 不播报是最容易机器验证的策略：断言发送次数为 0 即可，不依赖“清洗得够不够干净”。

失败/拒绝/慢工具仍然播报，因为它们有真实信息；只是正文必须是人话。

### 1.4 测试与证据

新增/修改：

- `services/ai/progress_test.go`
  - `TestProgressFactsDescribeActionWithoutToolIdentifier`：动作播报含“正在运行命令 / go test / 预计”，
    且**断言不含 `run_command`**（原断言要求含工具名，按 B11 要求反向加强，不是删除）；
  - `TestProgressBroadcastTextNeverContainsToolLogs`：跑慢工具、计数阈值、失败、拒绝、模型补话、
    计时器兜底六类路径，对每条生成文本跑四组黑名单正则；
  - `TestOnlyOutputToolProducesNoBroadcast`：本轮只调 `qq_send_message`，断言发送次数为 0。
- `services/ai/progress_leak_test.go`（新）
  - `TestFinalReplySuppressesRecordedToolTrace`：把实录原文交给 `deliverFinalReply`，
    断言返回空且底层 sender 收到 0 条；
  - `TestFinalReplyKeepsHumanTextWhenTraceMixedIn`：日志行删除、人话保留、发送内容仍过黑名单；
  - `TestStripToolLogLines`：纯日志清洗为空；混合正文只删日志行。

运行结果：

```text
$ go test ./services/ai -run "TestProgress|TestFinalReply|TestStripToolLogLines|TestOnlyOutputTool" -count=1 -v
--- PASS: TestFinalReplySuppressesRecordedToolTrace (0.08s)
--- PASS: TestFinalReplyKeepsHumanTextWhenTraceMixedIn (0.07s)
--- PASS: TestStripToolLogLines (0.00s)
--- PASS: TestProgressNoteQuotaIsStricterInGroups (0.00s)
--- PASS: TestProgressNoteRemovesEmptyTalkAndTruncates (0.00s)
--- PASS: TestProgressTrackerRespectsMaxAndThrottle (0.00s)
--- PASS: TestProgressTimerBroadcastsWhenNothingHappened (0.01s)
--- PASS: TestProgressFailureBypassesThrottleButHonorsMax (0.00s)
--- PASS: TestProgressFactsDescribeActionWithoutToolIdentifier (0.00s)
--- PASS: TestProgressBroadcastTextNeverContainsToolLogs (0.00s)
--- PASS: TestOnlyOutputToolProducesNoBroadcast (0.00s)
--- PASS: TestFinalReplyDoesNotRepeatSentProgress (0.08s)
PASS
ok  	gobot/services/ai	0.270s

$ go test ./services/ai -count=1
ok  	gobot/services/ai	46.627s
```

改动文件：`services/ai/progress.go`、`progress_test.go`、`progress_leak_test.go`、
`executor.go`、`service.go`、`report.go`。