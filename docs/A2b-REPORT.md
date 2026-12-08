# TASK-A2b 报告

## 做了什么

1. **按钮结构统一为 `keyboard.content.row_btns[].btns[]`**（对应实测 §1 第 3/4 行）。
   全仓搜过 `keyboard` / `row_btns` / `rows` / `buttons` / `card`：当前代码里**没有**现成的按钮构造点
   （`adapter/`、`core/`、`services/ai/` 都没有；`services/groupreq` 的“卡片”是纯文本），
   由外部参数构造发送请求体的唯一出口是 `adapter/actions.go` 的 `sendPayload`，而它此前**根本不转发 `keyboard`**，
   `qq_call_api` 传进来的键盘会被静默丢弃。现在在 `sendPayload` 归一化：
   接受 `content.row_btns[].btns[]`、旧写法 `content.rows[].buttons[]` 以及省略 `content` 的顶层写法，
   一律改写成 `content.row_btns[].btns[]`；结构不完整时本地报错，不把注定被平台拒绝的请求发出去。
   `core/qq_actions.go` 的 `send_group_message` / `send_private_message` 参数清单补了 `keyboard`。
   测试断言**序列化后**的键名（`row_btns`、`btns`），并断言旧键名 `rows`/`buttons` 不出现、按钮内容不丢，
   另覆盖 6 种畸形结构。
2. **`msg_seq` 按 `msg_id` 从 1 严格递增，`40054005` 不重试**（对应实测 §1 第 5 行）。
   - 计数本来就是按锚点（= 入站 `msg_id`）的 `atomic.Uint32`，从 1 开始；本轮补了并发取号测试证明无重复、无跳号。
   - 先查了 `services/ai` 的重试逻辑：`services/ai/retry.go` 只对 LLM 的连接中断（EOF/ECONNRESET）重试，
     `services/ai/qq_message.go` 明确“QQ 发送失败…请勿自动重试”，`services/ai` 里没有针对平台错误码的重试。
     真正会把 `40054005` 自动重发的只有 `adapter/qqbot.go` 的 `postMessage`。
   - 删除 `postMessage` 里收到 `40054005` 后“换下一个序号再发一次”的分支：这是把 seq 记账 bug 掩盖成重试，
     重发的还是同一个逻辑请求；现在把错误原样交给调用方。仅为此存在的 `anchorCache.resequence` 一并删除。
   - `40054005` 进错误码表并标 `Retryable=false`；新增 `QQErrorInfoByCode` / `APIErrorRetryable`。
   - **seq 状态回收策略**：锚点超过 `maxPassiveAge`（55 分钟，短于平台 60 分钟被动窗口）即作废并清掉 seq；
     存活状态总量硬上限 `anchorHardLimit=4096`，超限先清过期、再按时间从旧到新淘汰；最多每分钟整理一次。
     理由：作废锚点已不可能再收到合法被动回复，丢掉它的 seq 不会造成序号回退；上限淘汰只会让该消息
     降级为主动消息，绝不会把旧序号重新发给同一个 `msg_id`。被 flood 到 4096 个存活锚点时优先牺牲最旧的，
     新锚点保留。
3. **错误码表补齐并标注可否重试**（对应实测 §1、§5）。
   表中现有：`304103`、`40034005`、`40034024`、`40034128`、`40054005`、`40011000`、`11253`、
   `40034030`、`40034105`、`40034127`、`40093002`、`40093007`。每条带中文说明、处理建议与 `Retryable`；
   本次要求的 8 条全部为不可重试。`APIErrorRetryable` 对未收录的业务错误和网络层失败也保守返回 `false`
   （请求可能已被执行，发送类操作必须由调用方核对结果）。

## 验收命令输出

$ go build ./...
exit=0
（无输出）

$ go vet ./...
exit=0
（无输出）

$ go test ./adapter/... ./core/... ./services/ai/... -count=1
exit=0
ok  	gobot/adapter	1.023s
ok  	gobot/core	0.066s
ok  	gobot/services/ai	18.765s

$ go test ./adapter/ -run "Keyboard|Anchor|Deduplicated|QQErrorTable" -v -count=1
exit=0
=== RUN   TestQQErrorTableDocumentsNonRetryableCodes
--- PASS: TestQQErrorTableDocumentsNonRetryableCodes (0.00s)
=== RUN   TestKeyboardPayloadUsesMeasuredStructure
--- PASS: TestKeyboardPayloadUsesMeasuredStructure (0.01s)
=== RUN   TestCanonicalKeyboardPassesThrough
--- PASS: TestCanonicalKeyboardPassesThrough (0.00s)
=== RUN   TestKeyboardPayloadRejectsMalformedStructure
--- PASS: TestKeyboardPayloadRejectsMalformedStructure (0.00s)
    --- PASS: TestKeyboardPayloadRejectsMalformedStructure/not-an-object (0.00s)
    --- PASS: TestKeyboardPayloadRejectsMalformedStructure/no-rows (0.00s)
    --- PASS: TestKeyboardPayloadRejectsMalformedStructure/empty-rows (0.00s)
    --- PASS: TestKeyboardPayloadRejectsMalformedStructure/row-not-object (0.00s)
    --- PASS: TestKeyboardPayloadRejectsMalformedStructure/empty-btns (0.00s)
    --- PASS: TestKeyboardPayloadRejectsMalformedStructure/btns-not-array (0.00s)
=== RUN   TestAnchorExpiryAndDeduplication
--- PASS: TestAnchorExpiryAndDeduplication (0.00s)
=== RUN   TestAnchorSequenceIsPerMessageIDUnderConcurrency
--- PASS: TestAnchorSequenceIsPerMessageIDUnderConcurrency (0.00s)
=== RUN   TestAnchorStateIsRecycled
--- PASS: TestAnchorStateIsRecycled (0.42s)
=== RUN   TestAnchorEvictionDropsOldest
--- PASS: TestAnchorEvictionDropsOldest (0.00s)
=== RUN   TestDeduplicatedMessageIsNotRetried
--- PASS: TestDeduplicatedMessageIsNotRetried (0.01s)
PASS
ok  	gobot/adapter	0.470s

$ go test ./adapter/ -run "AnchorSequenceIsPerMessageIDUnderConcurrency" -count=20
exit=0
ok  	gobot/adapter	0.037s

$ go test ./adapter/ -run "AnchorSequence" -race -count=1
exit=2
go: -race requires cgo; enable cgo by setting CGO_ENABLED=1
（`-race` **未执行成功**：本机 `CGO_ENABLED=0` 且没有 gcc/clang/cl，`go env CC` 为 `gcc` 但 `where gcc` 找不到；
WSL Debian 有 gcc 但没有 Go，且无外网安装。替代验证：同一并发测试 `-count=20`、32 goroutine × 64 次取号，
断言恰好得到 1..2048；加上 `-race` 需要 C 工具链，本机无法提供。）

## 改的文件

- `adapter/actions.go`（+74/-0）：新增 `normalizeKeyboard`，`sendPayload` 转发并归一化 `keyboard` 为 `content.row_btns[].btns[]`。
- `adapter/qqbot.go`（+66/-9）：删除 40054005 的换号重试；新增错误码常量、`QQErrorInfo` 表、`QQErrorInfoByCode`、`APIErrorRetryable`。
- `adapter/events.go`（+51/-26）：锚点回收改为“过期清理 + 硬上限按最旧淘汰 + 每分钟至多一次”，删除仅供重试使用的 `resequence`。
- `core/qq_actions.go`（+1/-0）：发送接口参数清单补 `keyboard` 及结构说明。
- `adapter/keyboard_test.go`（+149/-0）：键盘键名、透传、畸形结构测试。
- `adapter/seq_test.go`（+149/-0）：并发取号、回收/淘汰、40054005 只发一次请求的测试。
- `adapter/errcode_test.go`（+45/-0）：8 个实测错误码在表、有说明、不可重试、无重复。

提交（3 个，按任务交付顺序，未 push）：
- `373c6c1` 按钮结构（第 1 项）
- `d447aef` msg_seq 与 40054005（第 2 项）
- `7a1154b` 错误码表（第 3 项）

## 未完成 / 卡住

- `-race` 未执行成功，原因见上面命令输出（本机缺 C 工具链）。并发正确性目前靠 `-count=20` 压测与
  `atomic.Uint32` + 互斥锁的实现保证；需要在有 gcc 的环境（或 Linux 构建机）上补跑一次 `go test -race ./adapter/`。
- 未跑 `go test ./...`：`gobot/services/web` 的 python3 商店桩问题按任务书归 A2c，本轮不动。
- 未真连 QQ，全部用 `httptest` 假平台。

## 建议（不在本次范围内）

- `qq_send_message` 常驻工具只发纯文本，按钮只能走 `qq_call_api`；若希望模型常用按钮，可考虑给该工具加
  `keyboard` 参数（本轮任务书未要求，未动）。
- 错误码表目前只被 `APIErrorRetryable` 与日志/诊断使用；若要进一步降低误重试，可在 `adapter` 外统一用
  `APIErrorRetryable` 包住所有发送调用（`services/ai` 目前对 QQ 发送本来就不重试）。
- `docs/qq-realdevice-probe.md` §3 的待办勾选项可在后续实测后同步（本轮只读）。

## 自检清单

1. 我是否自己跑过全部验收命令？ 是（`-race` 除外，已注明未执行与原因）
2. 有没有任何一处输出是我推测而非实测的？ 否
3. 有没有改任务书范围外的文件？ 否（工作树里 `AGENTS.md` 的改动不是本轮产生的，未提交；`TASK-*.md` 与旧报告未提交）
4. 有没有删/弱化任何断言？ 否（只删了 `resequence` 实现，因为对应的重试分支本身被任务书禁止；没有删测试、没有改期望值）
5. 报告里出现的每个数字/文件名是否都真实存在？ 是