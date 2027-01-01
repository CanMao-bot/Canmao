# B9 报告：长任务中间播报 + 最终汇报走文件

## 0. 结论先行

三块能力全部落地，按任务书拆成三个 commit（先 commit，后写本报告）：

| # | commit | 内容 |
|---|---|---|
| 1 | `ff8d2e4` | 播报底座：工具执行前后、后台计时器、调用数阈值、失败/拒绝触发；复用同一 `msg_id` 的递增 `msg_seq` |
| 2 | `c056dd4` | `progress_note` 工具：模型补一句 ≤40 字，群聊 1 次/私聊 3 次，空转词程序侧删除 |
| 3 | `5a0369a` | 长汇报写 `reports/<时间>-<slug>.md` 并走现有上传链路发附件；附件失败降级；提示词三条纪律 |

验证结果：

- `go build ./...`：通过（exit=0，无输出）。
- `go vet ./...`：通过（exit=0，无输出）。
- `go test ./... -count=1`：**23 个含测试的包全部 `ok`，0 个 `FAIL`**。
- 新增测试无 `t.Skip`；没有连接真实 QQ、没有发送任何真实消息；adapter 测试全部走 `httptest` 假平台。
- B8 的 `TestSecurityClausesLiveOnceInFinalPrompt` 仍绿；`work.md` 新增纪律没有复制安全条款。
- 仓库 `config.yaml` 零改动；没有 `git push`。

四条验收对应证据：

| 验收 | 证据 |
|---|---|
| ① 中间播报用同一 `msg_id` 递增 seq | `adapter.TestTurnProgressAndFinalShareIncrementingSeq`：3 条播报 + 1 条最终回复，断言 `msg_id` 全为 `MSG_A`、`msg_seq` 恰为 1,2,3,4 |
| ② 播报由程序事实生成，模型只能补短话 | `services/ai.TestProgressFactsNameToolAndEstimate`、`TestProgressNoteRemovesEmptyTalkAndTruncates`；`progress_note` 程序补“已进行 X 秒”，空转词从正文删除 |
| ③ 长汇报变附件 + 短摘要，失败不丢内容 | `TestLongFinalReplyBecomesFileAttachment`、`TestReportAttachmentFailureKeepsContentAndPath`、adapter `TestReportFileIsSentAsAttachmentNotContent` |
| ④ B8“规则只出现一次”仍绿 | `TestSecurityClausesLiveOnceInFinalPrompt` PASS |

---

## 1. 播报底座：为什么必须复用 seq

### 1.1 真机前提

`docs/qq-realdevice-probe.md` §1 已记录：同一 `msg_id` 上 `msg_seq` 1→2→3 连发全部 200；
把 seq 退回旧值会被 `40054005 消息被去重` 拒绝。

因此播报没有新起会话、没有重置计数器，而是**全部走 `sendQQMessage` → 适配层
`SendMessageWithReceipt` → `postMessage` → `anchors.next(target, trigger)`**。
`anchors` 按 `msg_id` 维度维护 `atomic.Uint32`，因此：

- 播报、最终回复、附件消息共用同一条入站消息的锚点；
- 每次发送自动取下一个 seq；
- 适配层原有的 markdown 降级重发、引用失效重试也继续复用同一个 `msg_id` 和递增 seq。

`adapter/progress_seq_test.go` 用假 HTTP 平台直接断言实际发出的报文，不靠口头保证：

```text
=== RUN   TestTurnProgressAndFinalShareIncrementingSeq
--- PASS: TestTurnProgressAndFinalShareIncrementingSeq (0.01s)
=== RUN   TestReportFileIsSentAsAttachmentNotContent
--- PASS: TestReportFileIsSentAsAttachmentNotContent (0.01s)
PASS
ok  	gobot/adapter	0.032s
```

### 1.2 自动触发条件

`services/ai/progress.go` 的 `progressTracker` 在 `runAgent` 开始时创建，结束时 `Stop()`。

| 触发 | 时机 | 文案事实 |
|---|---|---|
| 慢工具启动即播 | `run_command` / `opencode_task` / `browser` / `desktop_screenshot` / 名字含 `build` | 工具名 + 参数摘要 + 预计耗时 |
| 后台计时器兜底 | 每 `after_seconds`（默认 8s）检查一次 | 已进行 X 秒 + 当前活动 |
| 工具调用数超过阈值 | 单 turn 第 5 次调用起播一次 | 已完成 n 次（预算 m） |
| 工具失败/超时/审批拒绝 | `executeTool` 返回失败前缀后立即播 | 失败原因首行 |

失败播报走 `critical=true`：**绕过节流和群聊普通配额**，但仍然受 `max_per_turn` 硬上限约束。

### 1.3 参数默认值与理由

| 配置 | 默认 | 理由 |
|---|---|---|
| `progress.enabled` | 开（`nil` 也视为开） | 主人的核心诉求是“不要让人干等”；默认关闭等于没做 |
| `progress.after_seconds` | 8 | 8 秒内用户通常还在等第一句；超过 8 秒没有反馈就开始像卡死。计时器是兜底，不替代慢工具启动即播 |
| `progress.throttle_seconds` | 8 | 两条普通播报至少隔 8 秒，避免“正在跑/还在跑”连续刷屏，也给平台被动回复额度留余量 |
| `progress.max_per_turn` | 3 | 一个 turn 最多 3 条中间播报；再多就接近刷屏，且会挤占最终回复/附件的被动回复次数 |
| `progress.group_max_per_turn` | 1 | 群聊是公开场合，普通播报最多 1 条；私聊按 `max_per_turn=3`。失败播报不受群配额限制 |

### 1.4 播报文案模板

```text
【进度】正在执行 run_command：go test ./...（预计 1~3 分钟）
【进度】正在执行 opencode_task：修复登录态失效（预计 1~5 分钟）
【进度】正在使用 browser：open https://example.com（预计 10~30 秒）
【进度】正在截取桌面（预计几秒到十几秒）
【进度】已进行 12 秒，正在执行 run_command：go build ./...（预计 1~3 分钟）
【进度】本轮已完成 5 次工具调用（预算 3200），继续执行中
【进度】run_command 执行失败：exit status 1
【进度】run_command 被拒绝，未执行：用户拒绝
【进度】已进行 3 秒 · 准备跑 go test 和 go vet
```

参数摘要只保留一行、最多 60 字；命中 `sk-`、`Bearer`、`token=...` 等疑似凭据时
整体替换为“（参数含疑似凭据，已隐藏）”。播报是公开消息，不能把命令里的密钥带进群。

---

## 2. `progress_note`：模型只能说一句，事实由程序补

`progress_note{note}` 是低风险工具，`Timeout=15s`。实现分两层：

1. **程序事实**：`【进度】已进行 X 秒 · ` 前缀由 `progressTracker.Note` 生成；
2. **模型补话**：`note` 先按句号/分号切句，凡含“稍等、稍候、马上、应该很快、快了、
   请等待、正在处理中”等空转词的整句删除，再按 40 个字符硬截断。

因此模型即使写“稍等，我马上就好。准备跑 go test”，实际发出的是：

```text
【进度】已进行 3 秒 · 准备跑 go test
```

配额：

- 群聊普通播报每 turn 最多 1 条；
- 私聊每 turn 最多 3 条；
- 与自动播报共用同一个 `progressTracker` 的计数和节流；
- 超配额时工具返回“本轮群聊播报配额已用完，未发送”，不会静默假装成功。

---

## 3. 最终汇报走文件

### 3.1 判定链

```text
最终回复 reply
  ├─ TrimSpace 为空 → 不发送
  ├─ 本轮已发送过完全相同正文 → 抑制（qqOutputState 去重）
  ├─ 未超过阈值（默认 500 字且 ≤20 行）→ 直接聊天发送
  └─ 超过阈值
       ├─ 工作区不可用 → WARN + 完整正文发聊天（宁可长，不丢内容）
       ├─ 写 reports/<时间>-<slug>.<md|txt>
       │    ├─ 写失败 → WARN + 完整正文发聊天
       │    └─ 写成功
       │         ├─ 现有 FileUploader.UploadGroupFile / UploadPrivateFile
       │         │    └─ adapter uploadMedia → postMessage(msg_type=7, media.file_info)
       │         ├─ 成功 → 聊天只发“前 3 行结论 + 完整报告见附件: <文件名>”
       │         └─ 失败 → WARN + “前 3 行结论 + 附件发送失败，完整报告已保存: <绝对路径>”
       │              └─ 同时把失败与路径写入记忆（report:last_failure）
```

关键点：

- **没有新写上传逻辑**：`uploadReport` 只做类型断言并调用 `core.FileUploader`，
  底层仍是 `adapter.uploadAndSend` → `uploadMedia` → `postMessage`。
- **附件消息不是正文**：adapter 测试断言 `msg_type=7`、`media.file_info` 存在、
  `content` 不存在。
- **降级不丢内容**：附件失败时本地文件保留，聊天里给摘要 + 绝对路径，并打
  `WARN report_attachment_failed`；同时写一条记忆，便于以后找回。
- **复用 B8 降级链**：聊天里的短摘要仍走 `sendQQMessage` / `bot.Reply` →
  `sendChunk`，markdown 被拒时由 B8 的 `plainText` 同内容降级；错误码表仍是
  adapter 的 `APIErrorCode`，没有另起一套。
- 报告文件不会触及 §9 的 12~16MB 断连边界；体积预检/URL/分片选择继续由
  `adapter.uploadMedia` 的既有逻辑负责（≤5MB `file_data`，更大走分片）。

### 3.2 文件名与格式

- 目录：当前会话工作区下的 `reports/`；
- 文件名：`20060102-150405-<slug>.md`，slug 取正文第一行有效文字，只保留字母、
  数字、中文，最多 24 字，其余折叠为 `-`；
- 扩展名：`ai.report_file_ext` 可配 `md|txt`，**默认 md**；
- 写入：UTF-8、`0600`、`O_CREATE|O_EXCL`，重名时追加 `-2`、`-3`，不覆盖旧报告；
- 阈值：`ai.report_file_threshold` 默认 500 字；行阈值固定 20 行（沿用 B6 体感）。

### 3.3 `.md` / `.txt` 的历史由来

- 更早的偏好是 `.txt`：QQ 里长表格和整段代码显示效果差，`.md` 渲染慢、表格会被裁。
- B9 主人明确要求“发汇报用发 .md 文件的方式”，所以默认改为 `.md`。
- 为了以后翻脸时知道改哪儿：`ai.report_file_ext: txt` 即可切回；提示词里也写了这条历史，
  但没写配置键名，避免污染工具名扫描。

---

## 4. 提示词纪律

`prompts/work.md` 增补三条，且没有复制 B8 已移入 runtime 的安全条款：

1. 预计较久的操作，先调用 `progress_note` 说明要做什么，再动手；
2. 播报只讲事实与预计耗时，禁止“稍等 / 马上 / 应该很快”这类空转词；
3. 长结论写文件并作为附件发送，聊天里只给结论与附件名；附件失败时给摘要 + 文件路径。

同时把旧的“文件优先 .txt / 群里只回摘要 + 路径”改成默认 `.md` + 附件；
`prompts/code.md` 同步改掉 `.txt`，避免代码模式继续与 B9 冲突。
`promptstore.go` 的内置兜底也同步更新。

`TestSecurityClausesLiveOnceInFinalPrompt` 与 `TestFinalPromptRulesAppearOnce` 均通过，
说明新增纪律没有造成安全/输出规则重复。

---

## 5. 测试证据

### 5.1 验收命令

```text
$ go build ./...
exit=0
（无输出）

$ go vet ./...
exit=0
（无输出）

$ go test ./... -count=1
exit=0
ok  	gobot/adapter	1.691s
ok  	gobot/core	0.085s
ok  	gobot/services/acp	0.087s
ok  	gobot/services/ai	52.843s
ok  	gobot/services/autonote	2.044s
ok  	gobot/services/community	3.618s
ok  	gobot/services/file	1.327s
ok  	gobot/services/groupreq	0.887s
ok  	gobot/services/memory	0.859s
ok  	gobot/services/plugin	0.182s
ok  	gobot/services/sched	0.188s
ok  	gobot/services/shell	8.707s
ok  	gobot/services/subagent	0.135s
ok  	gobot/services/web	1.969s
ok  	gobot/services/workspace	0.119s
ok  	gobot/store/community	1.094s
ok  	gobot/store/memfile	2.447s
ok  	gobot/store/memory	0.309s
ok  	gobot/store/mood	0.071s
ok  	gobot/store/perm	0.586s
ok  	gobot/store/schema	0.109s
ok  	gobot/store/session	1.292s
ok  	gobot/store/workspace	0.046s
```

（23 个含测试的包全部 `ok`；其余包无测试文件。）

### 5.2 关键测试

```text
$ go test ./adapter -run "TestTurnProgressAndFinalShareIncrementingSeq|TestReportFileIsSentAsAttachmentNotContent" -v -count=1
=== RUN   TestTurnProgressAndFinalShareIncrementingSeq
--- PASS: TestTurnProgressAndFinalShareIncrementingSeq (0.01s)
=== RUN   TestReportFileIsSentAsAttachmentNotContent
--- PASS: TestReportFileIsSentAsAttachmentNotContent (0.01s)
PASS
ok  	gobot/adapter	0.032s

$ go test ./services/ai -run "TestLongFinalReplyBecomesFileAttachment|TestReportAttachmentFailureKeepsContentAndPath|TestProgressTrackerRespectsMaxAndThrottle|TestProgressNoteQuotaIsStricterInGroups|TestSecurityClausesLiveOnceInFinalPrompt" -v -count=1
--- PASS: TestProgressNoteQuotaIsStricterInGroups (0.00s)
--- PASS: TestProgressTrackerRespectsMaxAndThrottle (0.00s)
--- PASS: TestSecurityClausesLiveOnceInFinalPrompt (0.00s)
--- PASS: TestLongFinalReplyBecomesFileAttachment (0.09s)
--- PASS: TestReportAttachmentFailureKeepsContentAndPath (0.07s)
PASS
ok  	gobot/services/ai	0.196s
```

补充说明：单包运行时日志里的 `prompts\work.md` 读取 WARN 是测试工作目录不同导致的兜底路径，
不是 B9 新增问题；全量 `go test ./...` 从仓库根目录运行。

---

## 6. 改的文件

### `ff8d2e4` 播报底座

- `core/config.go`：新增 `ProgressConfig` 与默认值（8s / 8s / 3 / 1）。
- `config.example.yaml`：新增 `progress` 配置节。
- `services/ai/progress.go`（新）：`progressTracker`、自动触发、节流/上限、失败播报、
  参数摘要脱敏、`progress_note` 的 `Note` 实现、空转词过滤。
- `services/ai/progress_test.go`（新）：上限/节流、计时器兜底、失败绕过、事实模板与脱敏。
- `services/ai/service.go`：`runAgent` 创建/停止播报器，工具执行前后触发。
- `adapter/progress_seq_test.go`（新）：4 条消息同一 `msg_id`、seq 1..4；附件报文测试。

### `c056dd4` `progress_note`

- `services/ai/progress_note.go`（新）：工具定义与回调。
- `services/ai/progress_note_test.go`（新）：群聊 1 次/私聊 3 次、空转词删除、40 字截断。
- `services/ai/service.go`：注册 `progress_note`。

### `5a0369a` 报告文件与提示词

- `services/ai/report.go`（新）：阈值、slug、写文件、附件上传、失败降级、写记忆。
- `services/ai/report_test.go`（新）：800+ 字转附件、附件失败内容不丢、短回复不转文件、
  `.txt` 配置、重复正文抑制。
- `services/ai/service.go`：成功/失败最终回复统一走 `deliverFinalReply`。
- `services/ai/progress.go`：播报活动文案改为锁内读取，消除与计时器并发时的数据竞争。
- `core/config.go`：新增 `report_file_threshold` 与 `report_file_ext` 默认值。
- `config.example.yaml`：新增两项报告配置。
- `prompts/work.md`：三条新纪律 + 长内容改 `.md` 附件。
- `prompts/code.md`：同步 `.md`。
- `services/ai/promptstore.go`：内置兜底同步。

只 `git add` 了上述文件，没有用 `-A`；没有 `git push`。

---

## 7. 未完成 / 卡住

- 无功能未完成项。
- 未做真机演练发送：按任务书要求，所有测试用假 HTTP 平台，没有连接 QQ。
  演练侧需要主人自己同步 `E:\canmao-rehearsal\config.yaml`（本仓库 `config.yaml` 未改）。
- 开发过程中 `TestPushFailureFallsBackToScopedMemory` 在全量并发下曾偶发一次 13 秒超时；
  单跑与最终全量均通过，本次没有改该逻辑，记录在此备查。

---

## 8. 已知遗留与边界

1. **失败播报仍受绝对上限约束**：普通播报 + 失败播报合计不超过 `max_per_turn=3`。
   群聊默认普通播报只有 1 条，通常留有两个失败槽位；若私聊已经用满 3 条普通播报，
   后续失败播报会被上限挡住。这是“必须限流”和“失败必播”之间的取舍，当前选择先保上限。
2. **计时器按 `after_seconds` 重复触发**，不是只响一次；普通播报仍受 `throttle_seconds`
   和 `max_per_turn` 约束，因此长任务最多看到 3 条。
3. **`progress_note` 的空转词过滤是词表 + 整句删除**：能挡住“稍等/马上/应该很快”这类
   常见空话，但不能保证模型不换一种说法。程序事实前缀始终存在，模型最多只能补 40 字。
4. **播报参数摘要只取命令/任务文本**：不会展开工具的其他参数；命中疑似凭据时整体隐藏。
5. **报告文件写在工作区**：工作区关闭时降级为完整聊天正文 + WARN，不承诺文件路径。
6. **附件体积**：报告文件通常很小；若未来把大文件也走这条链路，仍需依赖
   `adapter.uploadMedia` 的 5MB 预检与分片逻辑，不能在业务层绕过。

---

## 9. 自检清单

1. 我是否自己跑过全部验收命令？**是**（`go build ./...`、`go vet ./...`、`go test ./... -count=1`）。
2. 有没有任何一处输出是推测而非实测？**没有**；报告中的测试输出均来自本机运行。
3. 有没有改任务书范围外的文件？**没有**；未改 B7 事务、B8 渲染降级、store 连接数/WAL、memfile 检索。
4. 有没有删/弱化任何断言？**没有**；只新增测试，B8 安全条款测试保持原样并通过。
5. 报告里出现的每个数字/文件名是否真实存在？**是**；commit 哈希、测试名、配置文件均可在仓库核对。