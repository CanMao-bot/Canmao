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

1. `services/ai/executor.go:30` `func (s *Service) runTrace(id int64) string`
   - `services/ai/executor.go:39`：`trace := "[本轮工具执行记录]\n"`
   - `services/ai/executor.go:41`：`fmt.Sprintf("%s [%s]: %s\n", step.Name, step.Status, truncateRunes(step.Result, 500))`
   → 实录的标题行、`qq_send_message`、`[succeeded]`、`消息已发送到当前会话。` 全部由这一处逐字拼出。
2. `services/ai/service.go:677-684`（B11 修改前）：Agent 返回错误时
   `failure := "处理已中断: " + err.Error()`，随后把 `trace` 拼进 `failure`，
   再交给 `deliverFinalReply` 发到聊天。**这是唯一会把 `runTrace()` 原文发给用户的路径。**
3. `store/session/run.go:187-190`：`FinishRun` 还会把同一条 trace 作为
   `Role: "assistant"` 的消息写进会话历史。它不是直接发送，但会让模型在下一轮把工具日志当成
   “自己说过的话”再抄出来。属于同一泄漏面的次要入口。
   B11 **保留**这条历史（它同时承担跨轮工具结果记忆，删掉会让模型下一轮看不到上一轮执行过什么），
   但在 `deliverFinalReply` 发送前用 `stripToolLogLines` 清洗，用户侧不可见。

`progress_note` 的实际返回值是 `tracker.Note(...)` 的 `message`
（成功为“已播报进度”，失败为配额/空内容说明），见 `services/ai/progress_note.go:25`，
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

## 二、群娱菜单 markdown 分组 + 分页

### 2.1 生成处

群娱菜单在 `services/community/menu.go`：

- 条目数据：`menuItems`（第 20 行起）；
- 指令入口：`func (s *Service) menu`；
- 渲染：B11 新增 `renderMenu`。

原实现把 `【分类】用法` 逐行拼成纯文本，再 `bot.Reply`。B11 改成 markdown：

```markdown
# 罐头喵 · 功能菜单

> 娱乐数据范围：group:10

**娱乐**

- 签到 / 查询
- 今日人品 / 抽签
...

> 第 1/3 页 · 回复「下一页」继续，回复「菜单 N」跳页

> 我的权限 / 运行状态；AI 帮助用 /help
```

- 标题：`#`；
- 分组：`**粗体行**`，跨页续排时写 `**娱乐（续）**`；
- 条目：`- ` 无序列表；
- 说明/页码：`> ` 引用块；
- 没有任何按钮或卡片回调（§11 已证实 keyboard 报文 200 但端上不渲染）。

### 2.2 分页

- 每页 `menuPageSize = 10` 条。
- 翻页指令**全部是纯文本可手输**：
  - `下一页` / `下页` / `菜单下一页` / `功能下一页`
  - `上一页` / `上页` / `菜单上一页` / `功能上一页`
  - `菜单 2` / `功能 2` / `第2页` / `娱乐功能 2`
- 页码解析在 `parseMenuRequest`；`0` 与超过末页的页码都夹到 `[1,total]`
  （0→第 1 页，超过→末页）；负数不识别为菜单指令，不会误触发翻页。
  状态里记录夹取后的页码，所以末页继续「下一页」不会跳到不存在的页。
- 翻页状态只活在本进程：`Service.menuPages`，key 为 `g:<群>|u:<用户>` 或 `p:<用户>`。
  没有打开过菜单时单独一句「下一页」不劫持（返回 false，交给后续服务）。
- 自定义菜单模板仍保留：`$菜单$` 替换成当前页的 md 块。

### 2.3 降级链复用（没有新造开关）

菜单发送仍走原有两条路：

- 无自定义模板：`s.bot.Reply` → adapter `sendChunk`；
- 有自定义模板：`s.plain` → `SendGroupMsg`/`SendPrivateMsg` 的 `TextSegment` → 同样进入 `sendChunk`。

`adapter.sendChunk` 已有逻辑（`adapter/qqbot.go:549`）：

1. `markdownUsable() && hasMarkdownSyntax(chunk)` → `msg_type=2`；
2. 平台返回 `markdownRejected` 错误码（`40034127` / `40034105` / `40011000`）→
   `disableMarkdown(code)` 记住 `markdownOff`，并用 `plainText(chunk)` 同内容重发一次。

B11 **没有改** `markdownOff` 记忆逻辑，也没有新增开关；只是让菜单正文带上 md 结构，
因此自动进入 B8 的主路径/降级路径。

### 2.4 测试

`services/community/menu_md_test.go`（新）：

- `TestMenuUsesMarkdownStructure`：断言 `#` 标题、`**娱乐**`、`- 签到 / 查询`、`> 引用`、
  `> 第 1/N 页` 与可手输的「下一页」提示；第一页条目数等于 `menuPageSize`。
- `TestMenuPagingByTypedText`：`菜单`→`下一页`→`上一页`→`菜单 N`→末页继续下一页→`菜单 0`→`第2页`
  全部走文本指令，并断言页码。
- `TestMenuSinglePageHasNoNextHint`：单页菜单页码 1/1，且不出现「下一页」提示。
- `TestMenuDowngradeKeepsEveryItem`：逐页调用 **B8 真实降级函数** `adapter.PlainText`，
  断言：
  - 降级后列表条目数与 md 条目数一致；
  - 每个条目文本都还在；
  - 降级后不残留 `**` 或 `# `；
  - 所有页条目合计等于群聊可见条目数（只少样式，不少内容）。
- `TestMenuNextPageWithoutStateIsIgnored`：没有菜单状态时「下一页」不被消费。
- `TestMenuCategoryPagingClamps`：分类菜单页码越界夹到末页，且保留 `**娱乐**` 分组标题。

运行结果：

```text
$ go test ./services/community -run "TestMenu" -count=1 -v
--- PASS: TestMenusFilterFeaturesAndPrivileges (0.08s)
--- PASS: TestMenuUsesMarkdownStructure (0.08s)
--- PASS: TestMenuPagingByTypedText (0.07s)
--- PASS: TestMenuSinglePageHasNoNextHint (0.06s)
--- PASS: TestMenuDowngradeKeepsEveryItem (0.06s)
--- PASS: TestMenuNextPageWithoutStateIsIgnored (0.06s)
--- PASS: TestMenuCategoryPagingClamps (0.06s)
PASS
ok  	gobot/services/community	0.487s

$ go test ./services/community -count=1
ok  	gobot/services/community	9.514s
```

改动文件：`services/community/menu.go`、`services/community/service.go`、
`services/community/menu_md_test.go`。

## 三、富媒体两条路为什么结果不一致

> 本节只做代码/协议分析，没有连接 QQ、没有发送真实消息。
> 结论按证据类型标注：**[代码读出]**、**[文档推断]**、**[真机既有证据]**。
> 唯一新增的代码是图片格式本地闸（见 3.4），没有改 `send_file` 的现有行为。

### 3.1 两条调用链逐项对照

| 项 | `send_file`（实测可用） | 手动 `msg_type=7`（实测报错） | 依据 |
|---|---|---|---|
| 入口 | `services/file/file.go` 的 `send_file` 回调 → `core.FileUploader.UploadGroupFile` → `adapter.QQBot.UploadGroupFile` → `uploadAndSend` | `services/ai/qq_tools.go` 的 `qq_call_api` → `adapter.CallQQAPI` → `upload_group_file` / `send_group_message` 通用分发 | [代码读出] |
| 上传 endpoint | `POST /v2/groups/{group_openid}/files`（私聊 `/v2/users/{user_openid}/files`） | 同上 | [代码读出] `adapter/qqbot.go:659`、`actions.go` |
| `file_type` | **固定 4（文件）**，JPG 也走文件类型，不是 1（图片） | 调用方自己传；图片场景通常传 1 | [代码读出] `qqbot.go:819-824` |
| 二进制直传字段 | `file_type`、`file_name`、`srv_send_msg:false`、`file_data` | 只转发调用方给的 `params`；`file_name` 在接口清单里是**可选**，`srv_send_msg` 根本不在清单里 | [代码读出] `qqbot.go:688`、`core/qq_actions.go:47-53`、`adapter/actions.go:fillPath` |
| 分片上传 | >5MB 自动走 `upload_prepare` → 逐片 PUT → `upload_part_finish` → `files(upload_id)`；每步都带 `file_name` | 只有调用方手动依次调三个接口才走分片；`qq_call_api` 不编排 | [代码读出] `qqbot.go:755-808` |
| 发送 endpoint | `POST /v2/groups/{group_openid}/messages` | 同上 | [代码读出] |
| 发送 body | `{"msg_type":7,"media":{"file_info":"..."}}`，被动回复时再带 `msg_id`/`msg_seq` | `sendPayload` 只取 `content`/`markdown`/`media`；`media` 原样转发 | [代码读出] `qqbot.go:827-840`、`actions.go:sendPayload` |
| `file_info` 用法 | 上传响应里的 `file_info` 直接放进 `media.file_info`，不解析 | 调用方自己放；放错层级（整个上传响应、裸字符串、`file_uuid`）就会是结构错误 | [代码读出] + [文档推断] |
| 实测结果 | 204KB JPG 正常渲染 | PNG `40034002`、JPG `40011000` | [真机既有证据] `docs/qq-realdevice-probe.md` §12 |

**关键点（代码读出）**：`send_file` 不是“图片富媒体通道”。它把 JPG 当
`file_type=4` 的文件上传，再以 `msg_type=7` 发文件消息；QQ 客户端把它显示成图片，
所以看起来像“图片发送成功”。这不能证明 `file_type=1` 的图片通道也通。
B9 的 `.md` 附件同样走 `file_type=4`，所以附件通道和图片通道要分开判断。

### 3.2 `40011000`（请求数据异常）最可能缺哪个字段

**结论：最可能是二进制直传时缺 `file_name`。**

判断依据：

1. [文档推断] 官方富媒体上传文档写明：`file_name` 在“分片上传或二进制上传时必填”。
   见本机检索到的官方文档摘录（`https://bot.q.qq.com/wiki/develop/api-v2/server-inter/message/rich-media.html`
   及其镜像）：`file_name | string | 否 | 文件名，分片上传或二进制上传时必填`。
2. [代码读出] 本仓库的接口清单把 `file_name` 标成 `Required: false`
   （`core/qq_actions.go:52`），`qq_call_api` 又原样转发调用方参数
   （`adapter/actions.go:fillPath`），所以模型完全可以只传
   `{"file_type":1,"file_data":"..."}` 而不传文件名。
3. [代码读出] 实测可用的 `send_file` 路径**始终**带 `file_name`
   （`adapter/qqbot.go:688`），即使没有显式名字也会用 `mediaFileName` 兜底。
4. [文档推断] `srv_send_msg` 在当前文档里是可选字段：`true` 直接发送并占用主动消息频次，
   `false` 只返回 `file_info`。缺它不会让请求体非法，最多改变“上传后是否自动发”。
   所以它是**次要嫌疑**，不是 `40011000` 的首选解释；但为了与可用路径一致，
   复测时应当显式带 `srv_send_msg:false`。
5. [文档推断] `file_enum` 与 `file_type` 混用也会导致 `40011000`：平台只认
   `file_type`，`file_enum` 是未知字段，同时 `file_type` 缺失。这是第二可能的原因。
6. [文档推断] `media` 必须是对象且含 `file_info`
   （`{"media":{"file_info":"..."}}`）。把上传响应整体
   （`{"file_uuid":...,"file_info":...,"ttl":...}`）塞进 `media` 可能被忽略多余字段；
   把 `file_info` 直接当字符串传给 `media` 则一定是结构错误。

**可验证的复测方法**（仍未执行，留给真机）：
分别只改一个变量，记录两次响应：

- A：`file_type=1`、`file_data`、**带** `file_name`、`srv_send_msg=false` → 上传；
- B：同上但**不带** `file_name`；
- C：上传成功后用返回的 `file_info` 发 `msg_type=7`，body 只放
  `{"msg_type":7,"media":{"file_info":"<原样透传>"}}`，不要带 `content`。

如果 B 报 `40011000` 而 A 不报，结论即坐实。

### 3.3 `40034002`（格式不支持）是否等于“PNG 不在白名单”

**结论：现有证据不支持“PNG 不在富媒体白名单”。**

- [文档推断] 官方文档明确 `file_type=1` 图片支持 `png/jpg`；上传接口的
  “不支持的文件格式”错误码是 `850019`，不是 `40034002`。
- [真机既有证据] `docs/qq-realdevice-probe.md` §5：48×48 PNG + `file_type=1` →
  **200**，返回 `file_uuid` + `file_info`；§8：64×64 PNG + `file_type=1` → **200**。
  同一群、同一 bot，PNG 上传本身是通的。
- [推断] `40034002` 更可能出现在**发送阶段**或**file_info 与媒体类型不匹配**：
  - 上传用的 `file_type` 与发送时平台推断的媒体类型不一致；
  - `file_info` 已过期（`ttl` 到期）或来自另一条上传路径；
  - PNG 是某种平台图片管线不接受的变体（隔行/APNG/异常色彩配置），
    普通 PNG 能过、这个文件不能过。

 这些都只是推断，**不能写成结论**。需要一次受控复测：上传 PNG（`file_type=1`、
  带 `file_name`、`srv_send_msg=false`）拿到 `file_info` 后**立即**发
  `msg_type=7`，分别记录上传响应与发送响应。若上传 200、发送 40034002，
  问题在发送/media；若上传就失败，问题在上传/格式。

### 3.4 本地格式闸（新增代码，且不碰 `send_file`）

因为结论**没有**指向“PNG 不在白名单”，所以**没有**做 PNG→JPG 自动转码——
那会把一个未证实的假设写进发送链路。只补了纯本地的显式校验：

- `adapter/qqbot.go` 新增 `imageFormat` / `validateImageData`：
  - `file_type=1` 时按魔数只接受 JPEG（`FF D8 FF`）与 PNG（`89 50 4E 47 0D 0A 1A 0A`）；
  - 其他格式在发请求前返回 `图片格式不支持: 仅支持 JPG/PNG`，不会静默失败；
  - `file_type=1` 且没有显式文件名时，兜底名按真实魔数生成
    （`image.jpg` / `image.png`），避免 JPEG 被命名成 `image.png` 导致平台按扩展名判格式。
- `send_file` 走 `file_type=4`，**完全不经过这个图片闸**；现有
  `adapter.TestReportFileIsSentAsAttachmentNotContent` 仍断言上传 `file_type=4`，行为未变。
- 测试：`adapter/media_format_test.go`
  - `TestValidateImageDataAcceptsPNGAndJPEG`：真实 1×1 PNG/JPEG 通过，且魔数识别正确；
  - `TestValidateImageDataRejectsUnsupportedFormat`：GIF/WebP/空数据都返回明确错误。

运行结果：

```text
$ go test ./adapter -count=1
ok  	gobot/adapter	1.189s
```

## 四、markdown 边界探测脚本（只准备，不发送）

脚本：`tools/b11mdprobe/main.go`；测试：`tools/b11mdprobe/main_test.go`。

### 4.1 行为

- 探测正文包含四种**仍未实测**的语法：表格、围栏代码块、删除线、有序列表。
- 默认**零网络**：没有 `-confirm` 时打印
  `拒绝执行: 缺少 -confirm。本次未发起任何网络请求。` 并返回退出码 **2**。
- 有 `-confirm` 但缺 `-url`/`-token`（或 `QQ_BOT_TOKEN`）时同样退出码 2，仍不发请求。
- 只有三者齐全才构造 `POST`，body 为
  `{"msg_type":2,"markdown":{"content":"..."}}`，可选透传 `msg_id`/`msg_seq`。
- 脚本**不断言**四种语法是否渲染；只打印 HTTP 状态与响应，提醒人工看端上结果。
  这是为了不重犯“把推断当结论”的毛病。

### 4.2 零网络证据

- 单元测试 `TestProbeWithoutConfirmExitsTwoAndNeverCallsNetwork`：
  用记录型 `RoundTripper` 注入，分别跑：
  - 无参数；
  - 有 `-url`/`-token` 但无 `-confirm`；
  - 有 `-confirm` 但缺 `url`/`token`。
  三种情况都断言退出码 2、`calls == 0`、stderr 含“未发起任何网络请求”。
- `TestProbeConfirmedSendsMarkdownProbe`：只有 `-confirm` 齐全时才发生 1 次请求，
  并断言请求体含 `"msg_type":2`、表格行、围栏标记、`~~`、`1. 第一项`。
- 实际二进制验证（本机，未连 QQ）：

```text
$ go build -o "%TEMP%\b11mdprobe-verify.exe" ./tools/b11mdprobe
$ "%TEMP%\b11mdprobe-verify.exe"
拒绝执行: 缺少 -confirm。本次未发起任何网络请求。
用法: b11mdprobe -confirm -url <消息接口URL> -token <access_token> ...
（exit 2）
```

运行测试：

```text
$ go test ./tools/b11mdprobe -count=1 -v
--- PASS: TestProbeWithoutConfirmExitsTwoAndNeverCallsNetwork (0.00s)
--- PASS: TestProbeConfirmedSendsMarkdownProbe (0.00s)
--- PASS: TestProbeUsesEnvTokenAndPassiveSequence (0.00s)
PASS
ok  	gobot/tools/b11mdprobe	0.014s
```

### 4.3 小炎真机复测时的用法

```text
go run ./tools/b11mdprobe -confirm ^
  -url "https://api.sgroup.qq.com/v2/groups/<group_openid>/messages" ^
  -token "<access_token>" -msg-id "<被动回复的 msg_id>" -msg-seq 1
```

拿到端上截图后，把“表格/围栏/删除线/有序列表”四行的真实表现回填
`docs/qq-realdevice-probe.md` §12；**在回填之前，代码里不要新增这四种语法的渲染断言**。

改动文件：`adapter/qqbot.go`、`adapter/media_format_test.go`、
`tools/b11mdprobe/main.go`、`tools/b11mdprobe/main_test.go`。

## 五、验收复跑（本机实测，非自报）

### 5.1 环境与命令

- 机器：Windows 10 AMD64；仓库根目录 `E:\Canmao`。
- Go：`go version go1.27.1 windows/amd64`。
- 命令：`go test ./... -count=1`。
- 负载：全仓所有 Go 包，默认包级并行度（未加 `-p`，未加 `-race`，未加 `-short`）。
- 每次运行输出重定向到 `%TEMP%\b11-run-<n>.log`，再用 `Select-String` 统计
  `^FAIL`、`panic:`、`--- SKIP`、`^ok\s`、`no test files`。

### 5.2 连跑 5 次

| # | exit | 秒 | ok 包 | FAIL | panic | SKIP | no test files |
|---|---|---|---|---|---|---|---|
| 1 | 0 | 69.2 | 25 | 0 | 0 | 0 | 12 |
| 2 | 0 | 69.3 | 25 | 0 | 0 | 0 | 12 |
| 3 | 0 | 64.1 | 25 | 0 | 0 | 0 | 12 |
| 4 | 0 | 89.5 | 25 | 0 | 0 | 0 | 12 |
| 5 | 0 | 63.6 | 25 | 0 | 0 | 0 | 12 |

**5/5 全绿；0 FAIL、0 panic、0 SKIP。**
25 个 `ok` 包比 B10 的 24 个多一个，新增的是 `gobot/tools/b11mdprobe`。

### 5.3 构建与静态检查

```text
$ go vet ./...
（exit 0，无输出）

$ go build ./...
（exit 0，无输出）
```

### 5.4 本次新增/修改的关键测试

- `services/ai`：
  - `TestProgressFactsDescribeActionWithoutToolIdentifier`
  - `TestProgressBroadcastTextNeverContainsToolLogs`
  - `TestOnlyOutputToolProducesNoBroadcast`
  - `TestFinalReplySuppressesRecordedToolTrace`
  - `TestFinalReplyKeepsHumanTextWhenTraceMixedIn`
  - `TestStripToolLogLines`
- `services/community`：
  - `TestMenuUsesMarkdownStructure`
  - `TestMenuPagingByTypedText`
  - `TestMenuSinglePageHasNoNextHint`
  - `TestMenuDowngradeKeepsEveryItem`
  - `TestMenuNextPageWithoutStateIsIgnored`
  - `TestMenuCategoryPagingClamps`
- `adapter`：
  - `TestValidateImageDataAcceptsPNGAndJPEG`
  - `TestValidateImageDataRejectsUnsupportedFormat`
- `tools/b11mdprobe`：
  - `TestProbeWithoutConfirmExitsTwoAndNeverCallsNetwork`
  - `TestProbeConfirmedSendsMarkdownProbe`
  - `TestProbeUsesEnvTokenAndPassiveSequence`

没有任何 `t.Skip`；没有删/弱化既有断言。唯一改动既有断言的是
`services/ai/progress_test.go`：旧测试要求播报里出现 `run_command`，
B11 按新要求反向改为“必须不出现工具名”，这是加强，不是弱化。

### 5.5 纪律核对

- 三个代码 commit：`e880207`（① 播报去噪）、`5dd0b3e`（② 菜单 md+分页）、
  `42753ee`（③ 富媒体链路 + 探测脚本）；另有本节所在的 docs-only 收尾 commit，
  只追加复跑证据，不改代码。
- 每次只 `git add` 本节列出的文件，没有 `git add -A`，没有 `git push`。
- 未改 `config.yaml`、未改 `E:\canmao-rehearsal\`、未改 B7 事务语义、
  未改 B8 `markdownOff` 降级开关、未重写 B9 的 `msg_id`/`msg_seq` 复用。
- 未真连 QQ、未发送真实消息；所有 adapter/community 测试走本地 mock 或 `httptest`。
