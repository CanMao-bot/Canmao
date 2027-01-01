# QQ 开放平台真机实测记录（Canmao 新家验收）
<!-- 本文档已脱敏：所有 appId / openid / group_openid / 凭据均替换为占位符。
     真实值的对照表保存在仓库之外的私人笔记里（不入库，本仓库是公开的）。
     技术结论不受影响：占位符仅替换标识符，HTTP 状态码、错误码、耗时与结构均为实测原文。 -->


> 用真号实测，不是文档摘录。凭据 appId `<APP_ID_NEW>`（bot 名「小炎[日志分析大师]」）。
> 观测/探针脚本：`E:\workspace\canmao-probe\capture.py`（计划任务 `canmao-capture` 托管，只抓不回）。
> 原始日志：`E:\workspace\canmao-probe\capture.log`。日期：2026-12-08。

## 0. 身份与群标识（openid 按 app 隔离，别复用）

| 项 | 值 |
|---|---|
| bot 的 app 内 member_openid | `<OPENID_BOT_MEMBER>` |
| <GROUP>在**本 app** 下的 group_openid | `<GROUP_OPENID_KUAIROW>` |
| 同群的 group_id | 与 group_openid 相同（本例一致） |
| bot 在该群身份 | `member_role: "admin"` |
| 主人在**本 app** 下的 openid | `<OPENID_OWNER>` |

⚠️ 老 bot（<APP_ID_LEGACY>）看到的<GROUP>是 `<GROUP_OPENID_A>…`、NexusMC 是 `<GROUP_OPENID_B>…`，**与新 bot 的值完全不同**。
`/whoami` 之类的诊断必须打印当前 app 下的 id，不能硬编码。

## 1. 被动回复：文本 / markdown / 按钮 / seq（5 条实测）

| # | 请求 | HTTP | 结果 |
|---|---|---|---|
| 1 | `content` 文本，`msg_seq=1` | **200** | 返回新 message id + `ext_info.ref_idx` |
| 2 | `msg_type=2` + `markdown.content`，`msg_seq=2` | **200** | markdown 正常 |
| 3 | `keyboard.content.rows[].buttons[]`，`msg_seq=3` | **400** | `{"code":40011000,"message":"请求数据异常"}` |
| 4 | `keyboard.content.row_btns[].btns[]`，`msg_seq=4` | **200** | ✅ **这才是官方结构** |
| 5 | 同一 `msg_id` 把 `msg_seq` 退回 1 | **400** | `{"code":40054005,"message":"消息被去重，请检查请求msgseq"}` |

### 结论（写进实现，别再猜）

1. **按钮结构是 `keyboard.content.row_btns[].btns[]`**，不是 `rows/buttons`。
   之前从 openclaw 源码注释里读到的是"按钮上限 10 / menu 上限 5 / link 必须 https"，
   但**结构键名只有实测能定**。Canmao 的 `adapter/actions.go` 若用了 `rows`，必须改。
2. **`msg_seq` 必须对同一 `msg_id` 严格递增**：退回旧值不会静默忽略，而是明确报
   `40054005 消息被去重，请检查请求msgseq`。
   → 计数器**按 `msg_id` 维度**记账最稳（回退必然被拒，所以任何"复用旧 seq"的实现都会炸）。
3. 被动回复返回体带 `ext_info.ref_idx`（引用锚），做"引用回复"时应保留。
4. 事件 `timestamp` 形如 `2026-12-08T08:43:27+08:00`（ISO8601 带时区）。

## 2. 事件面实测（对应 QwenPaw 侧的同源结论）

- 群是**全量推送**：未 @ bot 的闲聊也会推 `GROUP_MESSAGE_CREATE`。
- 真被 @ 时 `mentions[]` 里有 `{"bot":true,"is_you":true,"member_openid":"<OPENID_BOT_MEMBER>…","username":"小炎[日志分析大师]","member_role":"admin","scope":"single"}`。
- **`content` 里保留 `<@openid>`**（形如 `"<@<OPENID_BOT_MEMBER>…> 。。。”`）——
  全量事件必须自己剥，并优先用 `mentions[].is_you` 判定，不能靠"正文有没有 @"。
- 未 @ 时 `mentions` 可能是**空数组**，也可能整键不存在 → 判定要兼容两种。
- 引用消息在 `message_scene.ext` 里带 `msg_idx=REFIDX_…` 与 `auth_token=…`。

## 3. 尚未实测（A1 剩余项）

- [ ] 富媒体：图片/视频/语音上传 → `msg_type=7`
- [ ] **文件 >5MB 的 `upload_prepare` / `upload_part_finish` 分片**（二进制直传上限 5MB）
- [ ] `40093002`（当日容量超限）与 `40034105`（群主动图片被拒）的真实触发条件
- [ ] 主动消息（无 msg_id 场景）在群里的额度与权限表现
- [ ] 撤回 `DELETE /v2/groups/{id}/messages/{message_id}`
- [x] 输入中 `input-notify`（2027-01-01 已测：单聊 `msg_type=6` 可用，群聊 40011021，见 §9）
- [ ] 群管理：禁言 `restrict_chat_setting`、成员/入群申请（可能需内邀，报 `11253`）
- [ ] `INTERACTION_CREATE` → `PUT /interactions/{id}` 的 ack 时限与重复推送行为

## 4. 对 Canmao 代码的直接待办（由本实测产生）

1. `adapter/actions.go` / `qq_catalog.go`：核对按钮结构是否为 `row_btns/btns`，错就改并加测试。
2. `adapter/qqbot.go`：回复的 `msg_seq` 记账改为按 `msg_id`，并把 `40054005` 映射成可识别错误（不要当网络错误重试）。
3. 事件解析：`mentions` 兼容缺失/空数组；`GROUP_MESSAGE_CREATE` 剥 `<@openid>` 并还原昵称；空正文且无附件 → 丢弃不建 turn。
4. 错误码表补：`40011000`（请求数据异常）、`40054005`（消息去重/seq 回退）、`11253`（需内邀）、`40034105`、`40093002`。

---

## 5. 富媒体 / 撤回 / 群接口 实测（2026-12-08 09:47，同一群）

| 操作 | 请求 | 结果 |
|---|---|---|
| 图片上传 | `POST /v2/groups/{gid}/files` `file_type=1` + `file_data`(base64 48×48 PNG) | **200**，返回 `file_uuid` + `file_info` |
| 小文件上传 | 同上 `file_type=4`（1.2KB 文本） | **200** |
| **6MB 文件直传** | `file_type=4` + `file_data`（原始 6.00MB → base64 **8.00MB**） | **200** ✅ |
| URL 方式上传 | `file_type=4` + `url=https://example.com/robots.txt` | **400** `{"code":40093007,"message":"富媒体文件下载失败"}` |
| 发送消息 | `msg_type=0` 文本 | **200**，返回 `id` |
| **撤回** | `DELETE /v2/groups/{gid}/messages/{id}` | **200 `{}`** ✅ |
| 群信息 | `GET /v2/groups/{gid}/info` | **200**（**不需要内邀**） |
| bot 群内状态 | `GET /v2/groups/{gid}/bot_state` | **200** |
| 输入中提示 | `msg_type=1` + `content` | **400** `{"code":40034127,"message":"消息发送失败，无markdown模板权限"}` |

### 返回样本（关键字段）

```json
// GET /v2/groups/{gid}/info
{"group_openid":"<GROUP_OPENID_KUAIROW>","group_name":"<GROUP_NAME>",
 "group_finger_memo":"<GROUP_MEMO>","group_class_text":"游戏",
 "group_tags":["IT","mc","minecraf","开服","我的世界"],"group_member_num":198, "union_group_openid":"…"}

// GET /v2/groups/{gid}/bot_state
{"member_openid":"<OPENID_BOT_MEMBER>","joined_at":"2026-08-27T10:37:29+08:00",
 "allow_proactive_msg":true,"recv_msg_setting":"all","member_role":"admin"}
```

## 6. 三条被推翻/新增的结论（重要）

1. **「二进制直传上限 5MB」不成立**：本群 `file_type=4` 用 `file_data` 直传 **base64 8MB（原始 6MB）成功**。
   我此前把 openclaw 时代的"5MB"当硬事实写进过记录，那是错的（或只适用于其它媒体类型/旧版本）。
   → Canmao 的分片逻辑（`upload_prepare`/`upload_part_finish`）可以做成**可选路径**而不是强制前置；
   但仍需实测确认更大体积（20MB/100MB）与 `file_type=1/2/3` 的行为差异。
2. **群信息与 bot_state 不需要内邀白名单**：两者都 200。
   `11253`（需内邀）至少在这两个接口上不成立 —— 不能拿"要内邀"当挡箭牌跳过实现。
3. **`allow_proactive_msg: true` + `recv_msg_setting: "all"`**（可由 `bot_state` 现场查出）：
   - 主动消息在这个群**是被允许的** → Canmao 可以做"先回执、后干活、结果另发"，
     这正是解决我这几天反复遇到的"长 turn 回复丢失"的正解；
   - `recv_msg_setting` 直接告诉你该群是全量还是仅 @ 推送 —— **应当作为启动自检项**，
     不要靠猜事件类型。

## 7. 仍未测

- `msg_type=7` 用 `file_info` 投递（上传成功但没往群里发，避免噪声）
- 更大体积（20MB/100MB）与视频/语音的实际上限
- `INTERACTION_CREATE` → `PUT /interactions/{id}` 的 ack 时限与重复推送
- ~~`input-notify` 的正确调用方式~~ → 2027-01-01 已测：单聊 `msg_type=6` + `input_notify` 可用，群聊接口不支持（见 §9）
- 禁言 `restrict_chat_setting`、入群申请相关接口

---

## 8. A1 收尾实测（2026-12-08 20:27-20:30，同一群 `<GROUP_OPENID_KUAIROW>…`）

| 操作 | 结果 |
|---|---|
| 图片上传 `file_type=1`（64×64 PNG） | 200，0.89s |
| **`msg_type=7` 主动投递图片（无 msg_id）** | **200**，2.14s ✅ |
| **纯主动文本（无 msg_id）** | **200**，2.69s ✅ |
| `GET /v2/groups/{gid}/restrict_chat_setting`（禁言配置） | **200**，返回 `global_rule`（含历史 schedule 规则）与 members ✅ **无需内邀** |
| `GET /v2/groups/{gid}/me_join_approvals` | **404** `{"code":11001,"message":"不支持的调用","err_code":40011002}` |
| `GET /v2/groups/{gid}/join_request_list` | **200** `{"list":[],"next_cursor":"…"}` ← **这才是正确路径** |

### 文件体积边界（二分实测，原始 MB → base64 约 1.33×）

| 原始大小 | 结果 | 耗时 |
|---|---|---|
| 6MB | 200 | — |
| 8MB | 200 | **19.5s** |
| 12MB | 200 | **32.1s** |
| 16MB | **连接被强制关闭**（winerror 10054，不是 HTTP 错误码） | — |
| 20MB | 同上 | — |

## 9. 由 §8 得出的两条硬结论（会直接影响实现）

1. **`file_data` 直传的真实上限在 12~16MB 之间**（原始字节）。
   而且**超限不是返回 400 错误码，是 TCP 连接被直接掐断**（`10054`）。
   → 客户端**必须自己设阈值提前改走分片或 URL 模式**，不能靠"失败了再降级"——
   连接重置拿不到任何业务错误码，重试也只会再炸一次。
2. **吞吐只有约 0.37 MB/s**（12MB 用了 32 秒）。
   → 200MB 级别的软上限在这里毫无意义：那要跑近 9 分钟，
   必然超过 HTTP 客户端超时、并把 `msg_id` 时效（实测 60 分钟内有效但被动回复窗口更短）拖没。
   **大文件必须走 URL 拉取或分片，且要有独立的长超时与进度反馈**，不能占用普通请求的超时预算。

另外三条纠正：
- 主动消息与 `msg_type=7` 主动投递在**本群实测可用**（`allow_proactive_msg: true` 一致），
  `40034105`（群主动图片被拒）在这条路径上没触发 —— 说明它是有条件的，不能当成"群主动发图一定失败"。
- 禁言配置读取**不需要内邀白名单**（200），`11253` 的说法对这类接口不成立。
- 入群申请的正确路径是 `join_request_list`，`me_join_approvals` 会 404/11001。

## 10. 仍未覆盖（需要人工配合）

- `INTERACTION_CREATE` → `PUT /interactions/{id}` 的 **ack 时限与重复推送行为**（需要真人点按钮）
- 视频/语音的实际上限与转码要求
- URL 模式上传在**可公网访问**的地址下是否成功（本次用 example.com 触发的是 `40093007 富媒体文件下载失败`）

---

## 11. 按钮（keyboard）实测：报文被接受，但端上不渲染（2026-12-09 19:04）

对照实验，同一群（`<GROUP_KUAILEWU>`），同一 bot（`<APP_ID_NEW>`），三条主动消息：

| 条 | 内容 | HTTP | 端上表现 |
|---|---|---|---|
| A | `msg_type=2` + markdown（标题/加粗/引用/列表/行内码） | 200 | （待补：见 §12 主人复核） |
| B | A + `keyboard.content.row_btns[].btns[]` 四按钮 | **200** | **没有按钮** |
| C | 同内容纯文本（对照组） | 200 | 正常纯文本 |

### 结论（重要，别被 200 骗）

1. **`keyboard` 报文平台收下（200），但手机上完全不渲染** —— 平台对未知/无权限字段是**静默忽略**，
   不报错。**因此 "HTTP 200" 不能作为"功能可用"的证据。**
2. 结合 §1 里 `msg_type=1` 报的 `40034127 无markdown模板权限`，可推断：
   **按钮能力很可能需要在开放平台后台申请/配置「消息按钮模板」才生效**，不是纯代码问题。
3. 与本仓库无关的自身缺口（已核实，供后续参考）：
   - `adapter/gateway.go` 只订阅 `1<<25`（群/C2C）与可选 `1<<24`（成员事件），
     **从未订阅 `1<<26` INTERACTION**；
   - `adapter/` 里**没有任何 `INTERACTION_CREATE` 处理分支**。
   → 即使将来按钮能显示，点了也不会有回调，需要两处一起补。

### 因此的调整

- **B11 不做按钮卡片**，群娱菜单改为 **markdown 分组 + 分页**（若 §12 确认 markdown 渲染有效）。
- 若主人后续在后台开通了按钮模板，再单开任务补：订阅 `1<<26` + `INTERACTION_CREATE` 处理 +
  `PUT /interactions/{id}` ack（ack 时限仍未实测）。

---

## 12. markdown 渲染已证实可用（截图 + 主人复核，2026-12-09 21:08）

证据：`C:\Users\Administrator\Pictures\Screenshots\屏幕截图 2026-12-09 210831.png / 210837.png`
（小炎直接看图核实），加上主人在对话里逐条复核"都支持"。

### 已确认可用的语法（`msg_type=2` 官方 markdown 通道）

| 语法 | 端上表现 |
|---|---|
| 一级标题 `#` | 渲染成大号粗体标题 |
| 粗体 `**x**` | 真粗体（菜单里"娱乐："等标签全部生效） |
| 引用 `> ` | 左侧竖条 + 缩进块 |
| 行内代码 `` `x` `` | 灰底 code chip |
| 无序列表 `- ` | 真圆点 |
| 链接 | 主人复核"支持" |

### 仍未实测（不许当成已验证）

- **表格 `|a|b|`**、**围栏代码块** ``` ``` ```、**删除线 `~~x~~`**、**有序列表 `1.`**
  —— 第一次演示（消息 2）是走**纯文本通道**发的，那些符号原样显示，
  **不能拿来当"md 不支持表格"的证据**；要在 `msg_type=2` 下重发一次才算。

> 2026-12-21 主人确认：表格、代码块等语法 QQ 端也支持；官方文档
> <https://bot.q.qq.com/wiki/develop/api-v2/server-inter/message/type/markdown.html>
> （2026/04/23 起单聊/群聊自定义 Markdown 无需单独申请模板）。
> 因此提示词不再禁用表格与代码块，改为按内容需要正常使用。

### 三条硬结论

1. **B8 的 markdown 主路径有效**，B11 群娱菜单确定走 **md 分组 + 分页**，不回退纯文本。
2. **图文混排做不到同一条**：markdown 里的外链图片不渲染，只剩 alt 文本（主人复核显示为 `[octocat]`）。
   带图只能单独发一条。
3. ~~富媒体两条路结果不一致~~ → **B11 已查明，我原先两条判断都是错的**：
   - ❌「主人看到的成功图片消息 = 走 `send_file`」**不是图片通道**。`send_file` 把 JPG 按
     **`file_type=4`（文件）** 上传，再用 `msg_type=7` 发**文件消息**，只是 QQ 客户端把图片类
     文件**显示成了图**。→ 至今**没有任何一次证据表明 `file_type=1` 的真·图片通道可用**。
   - ❌「PNG 报 40034002 = PNG 不在白名单」**归因不成立**：官方文档写明 `file_type=1` 支持
     png/jpg，且本文档 §5（48×48 PNG）、§8（64×64 PNG）上传均返回 200。更可能是**发送阶段
     `file_info` 与媒体类型不匹配**（推断，未定论，别再写成结论）。
   - ✅ 站得住的只剩一条：`40011000`（请求数据异常）最可能缺 **`file_name`** —— 官方要求
     "二进制/分片上传时必填"，而 `core/qq_actions.go:52` 标成可选且 `qq_call_api` 原样转发；
     唯一可用路径 `adapter/qqbot.go:688` **始终带 `file_name`**。
   - 教训：**"客户端显示了图" ≠ "图片通道通了"**。判能力要看自己发出去的 `file_type`/`msg_type`。

### 顺带发现：中间播报把工具日志吐给了用户

截图记录里有一条机器人消息正文是：

```
[本轮工具执行记录]
qq_send_message [succeeded]: 消息已发送到当前会话。
```

这是 B9 的 `progress_note` 把**工具名 + 执行结果原样播报**，而且内容还是"我正在发消息"这种自指空转。
`c056dd4` 声称"过滤空转词"，显然没覆盖这种形态。要修：
播报只许说**在做什么人话能懂的事**，禁止出现工具名、`succeeded/failed` 状态串、以及"消息已发送"这类自指。

### 还有一次"推断当结论"的实录（支撑 B10 §4 的必要性）

同一段记录里，机器人先断言：

> QQ 官方机器人的消息通道基本只认纯文本，标题符号、星号、竖线表格、代码块围栏大概率原样显示。

**而这条是错的** —— 它当时发的是纯文本通道，随后 `msg_type=2` 实测全部渲染成功。
这正是 B10 第四节要拦的毛病（用通道差异/清单缺失推断平台能力），现在有完整实录。

---

## 9. 输入中状态 `input_notify` 实测（2027-01-01）

官方文档（发送单聊消息 `POST /v2/users/{user_openid}/messages`）已列出：`msg_type=6` 为“输入中状态”，请求体用 `input_notify: {input_type: 1, input_second: 1..60}`；
发送群聊消息的文档只列了 0/2/7/8，没有 `msg_type=6`。

| 请求 | 结果 |
|---|---|
| 单聊 `POST /v2/users/{openid}/messages`：`{"msg_type":6,"input_notify":{"input_type":1,"input_second":10}}`（主动消息，无 `msg_id`） | **200** `{}` ✅ |
| 群聊 `POST /v2/groups/{gid}/messages`：同一 payload（主动消息，无 `msg_id`） | **400** `{"code":40011021,"message":"请求参数msg_type无效"}` ❌ |

结论：

1. **只有单聊支持“对方正在输入...”状态**；群聊接口不支持，别指望在群里显示。
2. 单聊可用**主动消息**发送（不带 `msg_id`/`msg_seq`）→ 不会消耗每条用户消息 4 次的被动回复额度
   （额度本来就紧：进度播报最多 3 条 + 最终回复 1 条）。带 `msg_id` 是否会占额度未单测，实现里不冒这个险。
3. `input_second` 最长 60 秒；任务超过 60 秒需重发续期。实现：`core.TypingNotifier` →
   `adapter/qqbot.go:NotifyTyping`（单聊主动 `msg_type=6`）→ `services/ai/typing.go`（私聊普通回合启动，
   45 秒续发，中途发消息后立即续发，结束/发送最终回复前停止）。
