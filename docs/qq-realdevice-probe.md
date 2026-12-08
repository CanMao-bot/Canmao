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
- [ ] 输入中 `input-notify`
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
- `input-notify` 的正确调用方式（`msg_type=1` 被判"无 markdown 模板权限"，说明该值不是打字提示）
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
