# B10 验收报告：P0 断链修复 + 失败可观测 + flaky 清零

> 本报告由小炎按**自己复跑核验到的证据**补写。
> 执行会话 `task-ceeb4b747ef7`（dsh-deepseek）在 **3000s 超时被终止**，
> 三个 commit 已全部落库，唯独没写出 `docs/B10-REPORT.md`。
> 凡我没能亲自验证的细节，一律标为「缺口」，不推测成结论。

- 日期：2026-12-09
- 范围：`TASK-B10.md` 四块（P0 断链 / 可观测性 / flaky 清零 / 自述纪律）
- 落库 commit：

```
9e966a0 test(flaky): 事件驱动等待, 墙钟静态检查, 自述补发送形态事实
e58ae29 feat(observability): 工具失败带脱敏原因, 发送形态按状态变化记录
da9393c fix(adapter): 补上 RecentMessages 转发, 用真实适配器测试锁住能力断链
```

## 一、P0：`get_chat_history` 在生产环境恒失败

### 根因链（逐环核实）

1. `main.go:81` → `bot.SetSender(qq)`，生产 `Sender` 的动态类型是 `*adapter.QQBot`；
2. `adapter/qqbot.go` 里 `type QQBot struct { ... history *messageHistory ... }` 是**命名字段**，
   不是匿名嵌入 → Go 不会把 `*messageHistory` 的方法提升为 `*QQBot` 的方法；
3. 全仓库只有 `*messageHistory` 与测试替身 `*qqTestSender` 实现了 `RecentMessages`；
4. `services/ai/history_tool.go` 做 `s.bot.Sender.(core.MessageHistory)` → 生产必然 `ok=false`
   → 恒返回「当前连接不提供聊天记录」。

**为什么既有测试没抓到**：测试注入的是自己实现了该方法的替身，测的是替身而非生产对象。
即「替身掩盖断链」这一类盲区，不是单个 bug。

### 修复与锁定

- 转发方法：`adapter/qqbot.go:851`
  `func (c *QQBot) RecentMessages(scope string, limit int, before int64) []core.MessageInfo`
- 回归测试（`adapter/capabilities_test.go`，用 `productionShapeBot(t)` 构造**真实适配器类型**）：
  - `TestQQBotHistoryUnderProductionSender`
    断言 `bot.Sender.(core.MessageHistory)` 必须成立，失败文案直接写明生产后果；
    并覆盖 `limit` / `before` 语义与**跨会话隔离**（`ConversationScope("U9","")` 不得读到 G1 记录）。
  - `TestQQBotSenderCapabilitiesUnderProductionShape`

## 二、同类排查：做成了测试而不是表格

任务书要求的是「接口 / 是否实现 / 生产可用 / 证据」四列文档表。
实际落地为**遍历 13 个能力接口的断言测试**，比表格更硬（表格会过期，测试会红）：

`core.MessageHistory`、`MessageGetter`、`TransportDescriber`、`SendShapeReporter`、
`ProactiveCapability`、`ReceiptSender`、`FileUploader`、`GroupInfoGetter`、
`GroupAdminClient`、`MessageRetractor`、`GroupRequestClient`、`SelfMemberGetter`、`QQAPIClient`

任一接口在生产适配器形态上缺失，`go test ./...` 当场失败。

## 三、可观测性：失败原因进日志，且结构性防泄漏

- 新增 `services/ai/tool_log.go`：
  - `toolFailureReason(err)` 把错误**映射为固定标签**：`timeout` / `canceled` /
    `no_history_capability` / `permission` / `no_event` / `os_<op>` / `network` /
    `bad_json` / `api_code_<n>` / `http_<n>` / `error`。
    **绝不输出 `err.Error()` 原文**，因此凭据、聊天正文、带签名 URL 无入口。
  - `toolTimingLine(...)` **签名里不接收 `error`**，注释明写「避免以后有人顺手把
    `err.Error()` 拼进来」——是结构约束，不是事后过滤。
- 接线确认：`services/ai/executor.go:304-305` 取 `reason` 后打印。
- 表驱动断言：`services/ai/tool_log_test.go:38-39`。
- 发送形态留痕：`adapter/shape_log_test.go`（按状态变化记录，避免每条刷屏）。

## 四、flaky 清零与机器化规则

### 全量连跑 10 次（小炎另派独立子代理复跑，非执行者自报）

`go test ./... -count=1`，go1.27.1 windows/amd64，`GOPROXY=https://goproxy.cn,direct`：

| # | exit | 秒 | | # | exit | 秒 |
|---|---|---|---|---|---|---|
| 1 | 0 | 53.4 | | 6 | 0 | 69.6 |
| 2 | 0 | 59.1 | | 7 | 0 | 74.8 |
| 3 | 0 | 65.2 | | 8 | 0 | 55.1 |
| 4 | 0 | 61.1 | | 9 | 0 | 70.6 |
| 5 | 0 | 64.0 | | 10 | 0 | 70.3 |

硬复核（不只看退出码）：10 份日志中 `FAIL` 行 **0**、`panic:` **0**、
每次均为 24 个 `ok` 包 + 12 个 `no test files` + **`--- SKIP` 0 个**。
0 SKIP 是关键——排除「用 skip 蒙绿」这条最easy的作弊路径。
`go vet ./...` exit=0，`go build ./...` exit=0。

### 静态规则：`tools/testpolicy/policy_test.go`

AST 遍历全仓 `*_test.go`，拦两类写法：

1. 循环体内 `time.Sleep` 且循环内含 `time.Now/Since/Until`（轮询截止时间）；
2. `time.Since(...)`（或其派生变量）与 duration 做大小比较（耗时阈值断言）。

配套设计：

- `legacyAllowlist`：B10 之前已存在的写法按「文件 → 允许条数」登记（7 个文件），
  **只许减不许加**，为新文件新增条目即失败；
- `TestPolicyDetectsNewViolations`：**自检**——现场写一段含两类违规的坏例子喂给
  `scanFile`，断言规则确实抓到 ≥2 条。防止规则退化成「永远空跑通过」。

### 缺口（如实记录）

- **autonote flaky 的具体成因未留档**：改动落在 `services/autonote/autonote.go` 与
  `autonote_test.go`，但执行会话超时前没写「原先在等什么、为什么在全量并行时超时」。
  本报告不推测。
- **10 次不足以证明「无 flaky」**，只证明「不再高频复现」。要钉死需 30–50 次或 `-race` 一轮。

## 五、自述与纪律

- `services/ai/runtimeinfo.go` + `runtimeinfo_test.go`：运行时自述补入**发送形态事实**
  （markdown 可用性、是否已因错误码降级、按钮状态）。
- 纪律依据（均有实录，见 `docs/qq-realdevice-probe.md` §11–§12）：
  - `keyboard` 报文 **HTTP 200 但端上不渲染** → 「200 不等于功能可用」；
  - 机器人曾断言「QQ 基本只认纯文本」，而 `msg_type=2` 实测标题/粗体/引用/行内码/列表/链接**全部渲染**
    → 用通道差异或清单缺失推断平台能力，是已发生两次的真实事故。
- 相关测试：`services/ai/responsiveness_test.go`、`subagent_delivery_test.go`。

## 六、本次顺带发现、尚未处理的项

1. **`progress_note` 把工具日志吐给用户**：实录正文出现过
   `[本轮工具执行记录] qq_send_message [succeeded]: 消息已发送到当前会话。`
   —— `c056dd4` 声称的「过滤空转词」未覆盖此形态。
2. **富媒体两条路结果不一致**：`send_file` 发 JPG 正常渲染；而 `msg_type=7` 的上传
   PNG 报 `40034002`、JPG 报 `40011000`。二者不能笼统合并成「富媒体可用/不可用」。
3. **md 通道下仍未实测**：表格、围栏代码块、删除线、有序列表
   （第一次演示走的是纯文本通道，不能拿它的结果当证据）。
4. `docs/B7-REPORT.md` / `B8` / `B9` 此前**未纳入版本库**，与 `d1f9a58` 建立的惯例不符，本次一并补交。
