# TASK-A2：按真机实测事实修正 QQ 适配层

先读 `AGENTS.md`，尤其「执行纪律」与「QQ 开放平台真机事实」两节；再读 `docs/qq-realdevice-probe.md`。
本任务的每一条都有**实测 HTTP 证据**，不许按文档印象改。

## 范围（只做这五项，别的写进"建议"）

### 1. 按钮结构改为 `keyboard.content.row_btns[].btns[]`
- 实测：`rows/buttons` 写法被拒 `HTTP 400 {"code":40011000,"message":"请求数据异常"}`；
  `row_btns/btns` 写法 `HTTP 200`。
- 全仓搜索 `rows`、`buttons`、`keyboard` 的构造点（重点 `adapter/actions.go`、`core/qq_actions.go`、
  `services/ai/` 里发卡片/按钮的地方），统一改成 `content.row_btns[].btns[]`。
- 测试必须断言**序列化后的 JSON 结构键名**（`row_btns`、`btns`），不许只断言"构造没报错"。

### 2. `msg_seq` 记账改为按 `msg_id` 维度，且 `40054005` 不得当网络错误重试
- 实测：同一 `msg_id` 把 seq 退回 1 → `HTTP 400 {"code":40054005,"message":"消息被去重，请检查请求msgseq"}`。
- 要求：
  - 每个 `msg_id` 的 seq 从 1 起严格递增；
  - `40054005` 归类为**不可重试的语义错误**（现有重试逻辑在 `services/ai/retry.go` 一类文件里，先找到它）；
  - seq 状态要有过期回收（不能无限增长），给出你选的回收策略与理由。
- 测试：并发对同一 msg_id 取号必须得到 1,2,3… 无重复；40054005 不触发重试。

### 3. 事件解析兼容 `mentions` 缺失与空数组
- 实测：未 @ 的群消息里 `mentions` 既可能整键不存在，也可能是 `[]`。
- 判定"被 @"只能用 `mentions[].is_you == true`（或 `GROUP_AT_MESSAGE_CREATE` 事件类型本身）。
- **禁止**用 `len(mentions) > 0` 或键存在性来判断。
- 测试要覆盖：缺键、空数组、有他人但 `is_you=false`、有他人且 `is_you=true` 四种。

### 4. 全量推送事件的正文要剥 `<@openid>`
- 实测：`GROUP_MESSAGE_CREATE` 的 `content` 形如 `"<@<OPENID>…> 。。。"`，@ 记号**没有被平台剥掉**。
  （`GROUP_AT_MESSAGE_CREATE` 才会剥——两类事件行为不同，别写一个通用逻辑。）
- 要求：解析时把 `<@openid>` 用 `mentions` 还原成 `@昵称`；**指向 bot 自己的那条整块丢弃**，
  不要给模型留 `@小炎[日志分析大师]` 这种噪声（"是否被@" 由判定结果承载，不靠正文文本）。
- 未知 openid（不在 mentions 里）也丢弃，不许把裸 openid 喂给模型。
- 测试：断言还原后正文字符串完全等于预期（含空格处理）。

### 5. 错误码表补齐
在平台错误码映射处新增（带中文说明与"是否可重试"标记）：
- `40011000` 请求数据异常（结构/参数错，**不可重试**）
- `40054005` 消息去重 / msg_seq 回退（**不可重试**，属实现 bug 信号）
- `11253` 接口需内邀白名单（不可重试，提示换接口或申请权限）
- `40034105` 群主动图片被拒（不可重试）
- `40093002` 超过当日文件容量（不可重试，提示稍后再试）

## 禁止
- 不许真连 QQ（本机已有真号探针在跑，你的验证一律用单元测试 + 假响应）。
- 不许为了变绿改断言；不许删测试；不许 `t.Skip`。
- 不许改 `config.yaml`、不许提交 `.local.*`、不许 `git push`。
- 任务书没写的重构不做。

## 验收（自己跑，报告贴原文）
```
go build ./...
go vet ./...
go test ./...
git diff --stat
```
报告写到 `docs/A2-REPORT.md`（UTF-8，禁止 PowerShell `>` 重定向），结构照 AGENTS.md §9，
末尾回答 §10 自检清单。每一项改动要标"对应哪条实测证据"。

## 追加第 6 项：修 `pythonCommand()` 信任商店桩的真 bug

- 实测：本机 `where python3` 命中 `C:\Users\Administrator\AppData\Local\Microsoft\WindowsApps\python3.exe`
  —— 那是**微软商店安装别名桩**，执行任何参数都返回 **9009** 并打印 "Python was not found"。
  而 `python --version` 正常（3.14.7）。结果 `go test ./...` 里 `gobot/services/web` 两个测试红。
- 现状：`pythonCommand()` 只做 `exec.LookPath` 就认定可用 → 商店桩被当成真 Python。
  **这不是测试环境噪声，是真实用户会遇到的缺陷**（Windows 默认带着这些别名）。
- 要求：
  1. `pythonCommand()` 找到候选后必须**实际探测**（例如跑 `-c "print(1)"` 或 `--version`），
     按退出码与输出判定可用；全部候选都不可用时返回明确的"未找到可用 Python"错误，
     并在错误信息里提示"可能是 Windows 应用执行别名桩，可在 设置→应用→高级应用设置→应用执行别名 关闭"。
  2. 候选顺序要合理（`python3` → `python` → `py -3`），且 `py` 启动器的调用方式要正确。
  3. 测试必须覆盖：**存在一个"能被 LookPath 找到、但执行返回 9009"的伪 python3** 时，
     `pythonCommand()` 必须回退到真 Python 而不是选中它。
     （可用临时目录 + 一个会立即 `exit 9009` 的批处理/exe 构造，测试结束后清理；不许 Skip）
  4. 顺带让 `services/web` 的测试在**真的完全没有可用 Python** 时才跳过，且跳过时打印原因。
- 允许你为此修改 `services/web`（这一项是任务书明确批准的例外，其余范围限制照旧）。
