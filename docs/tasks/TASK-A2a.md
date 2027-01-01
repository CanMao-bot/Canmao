# TASK-A2a（只做两件小事，务必在 15 分钟内交付）

先读 `AGENTS.md` 的「执行纪律」与「QQ 开放平台真机事实」两节，再读 `docs/qq-realdevice-probe.md` §2/§4。
**本任务只改事件解析，别碰按钮、别碰 msg_seq、别碰 pythonCommand。**

## 1. `mentions` 判定必须兼容"整键缺失"与"空数组 []"
- 实测：未 @ bot 的群消息里，`mentions` 有时整个键不存在，有时是 `[]`。
- 判"被 @"只能用 `mentions[].is_you == true`，或者事件类型是 `GROUP_AT_MESSAGE_CREATE` / `AT_MESSAGE_CREATE`。
- **禁止**用键是否存在、或 `len(mentions) > 0` 来判断（@ 的是别的成员时会误判）。
- 测试必须覆盖四种：缺键 / 空数组 / 有他人 `is_you=false` / 有他人 `is_you=true`。

## 2. `GROUP_MESSAGE_CREATE` 的正文要剥 `<@openid>`
- 实测：该类事件 `content` 形如 `"<@<OPENID>…> 。。。"`，**平台没有剥掉 @ 记号**
  （`GROUP_AT_MESSAGE_CREATE` 才剥，两类行为不同，别写成一套通用逻辑）。
- 要求：
  - 用 `mentions` 把 `<@openid>` 还原成 `@昵称`；
  - **指向 bot 自己（`is_you=true`）的那条整块丢弃**，不给模型留 `@小炎[日志分析大师]` 这种噪声；
  - 不在 `mentions` 里的未知 openid 也丢弃，绝不把裸 openid 交给模型；
  - 空正文（剥完只剩空白）且无附件 → 判定为应忽略，不许建 turn。
- 测试要断言还原后的**完整字符串相等**（含空格处理），不许只断言"包含"。

## 交付
- 代码 + 测试，一个 commit（message 写清动机），**不许 push**。
- 跑并贴原文：`go build ./...`、`go vet ./...`、`go test ./adapter/... ./core/...`。
- 简短报告写 `docs/A2a-REPORT.md`（UTF-8，别用 PowerShell `>` 重定向）。

## 纪律（重点）
- 不许删/弱化断言，不许 `t.Skip`。
- 同一错误失败 3 次就停下报告，别绕。
- 做不完就明确写"未做"，别编。
