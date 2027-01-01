# B14 模型用量统计交付记录

## 做了什么

### ③ 命令、自述与接线（随第三块提交）

- main 创建 store 并在模型调用前挂采集队列，停机先等任务再排空采集器，最后关闭数据库；`config.example.yaml` 提供 usage_max_rows=0 / usage_queue_size=256，真实 config 未改。
- `/usage` 默认今日，`/usage 7`、`/usage 30` 按机器人时区取日历窗口，work/code 各一块，输出调用数/失败数/已知 prompt 总量与次数/成对样本数与分母/Top model/Provider/丢弃与写失败计数，纯文本。
- 运行时自述显示当前会话 mode 和该 mode 近 7 日命中率，读取每 30 秒更新的不可变快照；不在回复里扫全表。快照超一分钟标记过期。
- 新增命令分发、窗口边界、真实入队落库、丢样、查询失败、配置验证、自述断开数据库仍可读取的测试；没有删改既有断言。
- 最终复核补入 DashScope 显式缓存写入字段；补充 Anthropic 官方 cookbook 保存的真实 SDK usage 数字（Example 2 Turn 2），原字段值为 input=3 / read=187361 / write=38 / output=272，断言统一分母 187402，未把缓存写入排除。
- vet 首轮指出本次新增测试用了跨包未命名字段字面量，改成命名字段，期望数值未变。
- 最终严格复核缺失字段：Anthropic 响应不含 total_tokens，Total 必须是 -1，不能以 Prompt+Completion 补成“已上报值”；统一分母 Prompt 是文档要求的归一化换算，Total 不作推算。此项修正后重新运行全部最终验收。

### ② store/usage（随第二块提交）

- 独立 usage.db，一行一次尝试，包含 ts/session_id/work|code/provider/model/全部数字计数/失败标志/固定错误类别。
- SetMaxOpenConns(1) + schema.EnableWAL；DDL、索引、user_version 在同一事务提交，重复打开不丢数据，不改其他 store。
- 聚合支持 mode、mode+model、mode+provider 和任意 [since,until) 时间窗。总 token 仅求和已知值；命中率单独使用 Prompt/Cached 成对已知的样本，不混入缺失缓存字段的 prompt。
- hit_rate=SUM(Cached)/SUM(Prompt)，Prompt 含 CacheWrite。最少 2 个有效样本；1 次 cached=0 仍不足。提供已知 prompt 均值、可观测未命中量与目标命中率的额外缓存 token 估算，不冒充金额节省。
- 默认保留全部；Options.MaxRows 可限制条数，启动/插入自动执行 Cleanup。插入与清理同事务，清理失败会回滚本次插入；首次采集时间独立保留。
- 崩溃测试真实启动测试子进程，在迁移版本写入后尚未提交、及修改已提交记录但尚未提交两个位置强制 Kill，随后重开并 integrity_check。

### ① 采集与归一化（随第一块提交）

- 为每次对话模型 HTTP 尝试采集数字 usage，重试失败单独计样；取消发生在退避期间不会凭空新增一次调用。
- `core.ModelTokens` 的所有缺失计数为 -1，显式 0 保留；RawShape 只存固定形状名，不保存原始响应、提示词或凭据。
- 分母统一为全部输入：包含缓存读取与缓存写入。OpenAI/DashScope/DeepSeek 已含缓存；Anthropic 为 input_tokens + cache_read_input_tokens + cache_creation_input_tokens。任何必需分量缺失，分母仍为未知。
- 有界队列后台写入，队满立即丢样并计数；另计写失败。关闭时排空已接受样本。
- 官方 usage 原样摘录保存于 `services/ai/testdata/usage/`，来源见测试注释；额外算术边界测试明确区别于官方样例。

## 有证据

### 调用出口清单

全仓检索 `Complete(`、`requestModel`、`http.NewRequest` 后确认：

1. `service.go`：主 Agent 每轮、最大轮数后的收尾；原图识别的 native 模式在此发送多模态消息。
2. `vision.go`：caption 模式临时创建第二个 Client，已显式共享同一个采集器，并保留真实 vision model 和已绑定 provider。
3. `subagent.go`：独立子代理的每轮与收尾，均走同一 Client；独立事件提供作用域，不把 build/general 错认成会话 work/code。
4. `context.go`：自动压缩、人工 `/compact`、请求预算压缩的摘要调用；Compact 绑定会话 ID 与模式。
5. `command_review.go`：命令 AI 审核，同一 Complete 边界，保留原请求上下文。
6. `service.go` 的情绪检测与人设优化闭包：同一 Client；后台事件/会话上下文用于归属。
7. `interject.go`：群插话草拟，绑定群合并会话（若存在）与群模式。
8. `notes.go` → `autonote/process.go`：人工/自动笔记与重试，Process 向模型适配器透传 req.SessionID，适配器按真实会话读取模式。
9. `retry.go`：每次 HTTP 重试尝试分别统计；最终解析失败也记失败，错误只落固定类别。

仓库未实现 SSE 模型消费，Client 请求固定 `stream:false`，没有另一个流式推理出口。`models.go` 的 GET /models 是发现接口，不是推理。
统计范围为上述对话模型调用（含辅助调用）；`memory/embed.go` 的向量、`dashscope` 的图片/TTS、外部 opencode ACP 不是该对话模型请求链路，不提供这里定义的 prompt/cache 命中率，不混入分母。无已知会话的全局辅助调用记 session_id=0、配置默认模式，不伪造会话 ID。

### 第一块本地证据

```text
$ go test ./services/ai ./services/autonote -run Usage -count=1
exit=0
ok  	gobot/services/ai	0.434s
ok  	gobot/services/autonote	0.021s [no tests to run]
EXIT=0
```

随后一次相同命令因默认构建缓存访问被拒而失败，原始输出节选：

```text
exit=1
FAIL	gobot/services/ai [setup failed]
FAIL	./services/autonote [setup failed]
FAIL
EXIT=1
```

后续统一设置 GOPROXY=https://goproxy.cn,direct，GOCACHE 为仓库内未提交的 `.local-B14/go-cache`，未更改用户全局 Go 配置。重新执行：

```text
$ cmd /v:on /c "go test ./services/ai ./services/autonote -run Usage -count=1 & echo EXIT=!ERRORLEVEL!"
exit=0
ok  	gobot/services/ai	0.468s
ok  	gobot/services/autonote	0.017s [no tests to run]
EXIT=0
```

## 不能确认

- 未向真实 provider 或 QQ 发请求；本地测试均为 httptest，不能据此声称真实平台端到端可用。
- 原生 Anthropic 文档访问返回 HTTP 403。第一块 fixture 来自阿里云官方文档的 Anthropic 兼容 Messages 响应；第三块另补 Anthropic 官方 cookbook 中实际 SDK usage 输出的字段转录，来源固定在测试注释中的 Git commit URL。两者都不是本机对 Claude 的抓包。仓库本身只发送 OpenAI 兼容 chat/completions，没有原生 Messages 请求客户端。
- 历史 usage 无法回溯：统计自 B14 落地起。
- 初轮全量测试中既有 `TestSpawnReturnsBeforeRunnerFinishes` 曾出现 276.2062ms > 200ms 的失败；隔离 10 次通过，后续全量曾连续三轮通过。恢复会话前两组又复现 387.3042ms、308.056ms 的失败；最后一组连续三轮通过。没有抓到调度延迟根因，也未改断言或调度代码，不能因最后通过便声称问题已经解决。
- 本次沙箱把原仓库 `.git` 明确设为只读。原始 git add/commit 均报 `fatal: Unable to create 'E:/Canmao/.git/index.lock': Permission denied`，未能更新原仓库分支。两次本地 clone 又因 Git 的 sh 无法创建 signal pipe 失败（Win32 error 5）；随后用 PowerShell Copy-Item 复制可读元数据到 `.local-B14/commit-metadata`，工作树仍是原目录，在这份可写元数据中完成三块提交；最后生成 bundle 供导入。没有修改权限或绕过原目录的只读限制。

## 验收命令输出

以下均为实际执行输出；不以局部测试或编译替代端到端证据。

### 第二块定向验收（原始输出）

```text
$ cmd /v:on /c "go test ./store/usage -count=1 -v & echo EXIT=!ERRORLEVEL!"
exit=0
=== RUN   TestUsagePragmasAndIdempotentMigration
--- PASS: TestUsagePragmasAndIdempotentMigration (0.03s)
=== RUN   TestUsageAggregationWindowsAndPairedDenominator
--- PASS: TestUsageAggregationWindowsAndPairedDenominator (0.05s)
=== RUN   TestUsageInsufficientSamplesAndExplicitZero
--- PASS: TestUsageInsufficientSamplesAndExplicitZero (0.00s)
=== RUN   TestUsageRetentionIsBoundedAndAtomic
--- PASS: TestUsageRetentionIsBoundedAndAtomic (0.06s)
=== RUN   TestUsageMigrationRollsBackEveryStage
--- PASS: TestUsageMigrationRollsBackEveryStage (0.05s)
=== RUN   TestUsageCrashHelper
--- PASS: TestUsageCrashHelper (0.00s)
=== RUN   TestUsageCrashRecovery
=== RUN   TestUsageCrashRecovery/migration
=== RUN   TestUsageCrashRecovery/write
--- PASS: TestUsageCrashRecovery (0.08s)
    --- PASS: TestUsageCrashRecovery/migration (0.04s)
    --- PASS: TestUsageCrashRecovery/write (0.04s)
PASS
ok  	gobot/store/usage	0.286s
EXIT=0
```

## 改的文件

- ① `core/model_usage.go`、`services/ai/usage_capture.go`、`usage_capture_test.go`、`testdata/usage/*.json`：计数结构、官方样例归一化、队列与边界测试。
- ① `services/ai/client.go`、`retry.go`、`models.go`、`vision.go`：统一请求采集和 provider 快照，覆盖临时 vision Client。
- ① `services/ai/service.go`、`commands.go`、`context.go`、`interject.go`、`subagent.go`、`services/autonote/process.go`：会话/模式归属，不修改 B13 投递与播报历史语义。
- `docs/B14-REPORT.md`：随块追加事实和原始输出。
- ② `store/usage/usage.go`、`usage_test.go`：迁移、聚合、保留策略与事务/崩溃恢复测试。

## 未完成 / 卡住

- 原 `.git` 无写权限，三个提交保存在 `.local-B14/commit-metadata`；最终 bundle 放 `.local-B14/B14.bundle`，原仓库分支尚未更新。
- 既有 `services/subagent/manager_test.go:74` 的 Spawn 200ms 断言在恢复会话前两组再次失败。最后一组连续三次通过，但失败根因仍未定位；源码和断言均未改，失败与通过的原文都保留，不能声称问题已经修复。
- 真实 provider / QQ 端到端未执行，需小炎按下述步骤用已有运行配置复核，不需要给执行方提供凭据。

## 一键自测与真机复核（未执行真实请求）

本地一键（只会启动 httptest，不读取真实 provider 配置）：

```powershell
go test ./services/ai ./store/usage ./core -run Usage -count=1 -v
```

真实端到端由小炎启动已部署的 B14 程序后，用现有 QQ 会话依次操作，不在报告放任何地址或凭据：

1. `/provider use YOUR_PROVIDER`，`/mode work`，连续发两次相同前缀的长文本；`/usage` 核对该 model/provider 的 work 样本数和 prompt/cache 数字。
2. `/mode code` 重复两次，再 `/usage 7` 与 `/usage 30` 核对 code。每家 provider 均复核；只有一次有效调用时应显示“样本不足”。工具轮数、摘要与其他辅助请求也算独立调用，不把它们漏掉。
3. caption 模式、子代理、压缩、人工笔记分别触发后查询，核对对应模型新增记录。native 图片随主 Agent 请求统计；无需为 native 再伪造一条 caption 调用。
4. 若 provider 不返回缓存字段，调用数仍增长，缓存显示未知/样本不足，不能用 0% 声称它不吃缓存；历史不回填。

原仓库写权限恢复后可本地导入三个提交（未代执行，无 push）：

```powershell
git fetch .local-B14/B14.bundle refs/heads/codex/agent-qq-community:refs/heads/b14-delivery
```

这只导入到 b14-delivery 分支，不覆盖现有工作树；当前文件本就包含本次改动，后续分支整理需保留未提交文件。

## 建议（不在本次范围内）

- 无。

### 验收环境

以下环境变量只作用于验收进程；没有修改 config.yaml 或用户全局 Go/Git 配置。

```powershell
$env:GOPROXY='https://goproxy.cn,direct'
$env:GOCACHE=(Join-Path (Get-Location) '.local-B14/go-cache')
$env:GIT_CONFIG_COUNT='1'
$env:GIT_CONFIG_KEY_0='safe.directory'
$env:GIT_CONFIG_VALUE_0=(Get-Location).Path
```

safe.directory 用于允许 Go 的 VCS stamp 读取当前仓库状态。设置前 build 因 VCS status 128 失败；没有使用 -buildvcs=false 绕过检查。以下保留最初 build 与 vet 的失败原文。

```text
$ cmd /v:on /c "go build ./... & echo EXIT=!ERRORLEVEL!"
exit=1
error obtaining VCS status: exit status 128
	Use -buildvcs=false to disable VCS stamping.
error obtaining VCS status: exit status 128
	Use -buildvcs=false to disable VCS stamping.
error obtaining VCS status: exit status 128
	Use -buildvcs=false to disable VCS stamping.
EXIT=1
```

```text
$ cmd /v:on /c "go vet ./... & echo EXIT=!ERRORLEVEL!"
exit=1
services\ai\usage_capture_test.go:33:14: gobot/core.ModelTokens struct literal uses unkeyed fields
services\ai\usage_capture_test.go:34:17: gobot/core.ModelTokens struct literal uses unkeyed fields
services\ai\usage_capture_test.go:35:16: gobot/core.ModelTokens struct literal uses unkeyed fields
services\ai\usage_capture_test.go:36:28: gobot/core.ModelTokens struct literal uses unkeyed fields
EXIT=1
```

### 初轮全量失败与隔离复核

初轮全量 exit=1，失败位于既有 services/subagent/manager_test.go:74：Spawn 耗时超过原有 200ms 断言；该文件未改。输出节选如下。

```text
$ cmd /v:on /c "go test ./... -count=1 & echo EXIT=!ERRORLEVEL!"
exit=1
--- FAIL: TestSpawnReturnsBeforeRunnerFinishes (0.34s)
    manager_test.go:74: Spawn 应立刻返回，实际耗时 276.2062ms
2026/12/10 13:22:40 WARN subagent: shutdown dropped_queued id=sa-1796880160476141200-1
2026/12/10 13:22:40 WARN subagent: task_timeout id=sa-1796880160804022600-1 depth=1
2026/12/10 13:22:40 WARN subagent: shutdown dropped_queued id=sa-1796880160844264600-2
2026/12/10 13:22:40 WARN subagent: shutdown dropped_queued id=sa-1796880160844264600-2
2026/12/10 13:22:40 DEBUG subagent: delivered id=sa-1796880160844264600-1
FAIL
FAIL	gobot/services/subagent	5.960s
ok  	gobot/services/web	2.273s
EXIT=1
```

随后同一用例隔离运行 10 次通过；未修改断言，未增加跳过分支。隔离结果不能解释全量失败的根因。

```text
$ cmd /v:on /c "go test ./services/subagent -run TestSpawnReturnsBeforeRunnerFinishes -count=10 -v & echo EXIT=!ERRORLEVEL!"
exit=0
=== RUN   TestSpawnReturnsBeforeRunnerFinishes
--- PASS: TestSpawnReturnsBeforeRunnerFinishes (0.00s)
=== RUN   TestSpawnReturnsBeforeRunnerFinishes
--- PASS: TestSpawnReturnsBeforeRunnerFinishes (0.00s)
=== RUN   TestSpawnReturnsBeforeRunnerFinishes
--- PASS: TestSpawnReturnsBeforeRunnerFinishes (0.00s)
=== RUN   TestSpawnReturnsBeforeRunnerFinishes
--- PASS: TestSpawnReturnsBeforeRunnerFinishes (0.00s)
=== RUN   TestSpawnReturnsBeforeRunnerFinishes
--- PASS: TestSpawnReturnsBeforeRunnerFinishes (0.00s)
=== RUN   TestSpawnReturnsBeforeRunnerFinishes
--- PASS: TestSpawnReturnsBeforeRunnerFinishes (0.00s)
=== RUN   TestSpawnReturnsBeforeRunnerFinishes
--- PASS: TestSpawnReturnsBeforeRunnerFinishes (0.00s)
=== RUN   TestSpawnReturnsBeforeRunnerFinishes
--- PASS: TestSpawnReturnsBeforeRunnerFinishes (0.00s)
=== RUN   TestSpawnReturnsBeforeRunnerFinishes
--- PASS: TestSpawnReturnsBeforeRunnerFinishes (0.00s)
=== RUN   TestSpawnReturnsBeforeRunnerFinishes
--- PASS: TestSpawnReturnsBeforeRunnerFinishes (0.00s)
PASS
ok  	gobot/services/subagent	0.017s
EXIT=0
```

### 修复新增测试的 vet 问题后验收

```text
$ cmd /v:on /c "go build ./... & echo EXIT=!ERRORLEVEL!"
exit=0
EXIT=0
```

```text
$ cmd /v:on /c "go vet ./... & echo EXIT=!ERRORLEVEL!"
exit=0
EXIT=0
```

```text
$ cmd /v:on /c "go test ./services/ai ./store/usage ./core -run Usage -count=1 & echo EXIT=!ERRORLEVEL!"
exit=0
ok  	gobot/services/ai	0.899s
ok  	gobot/store/usage	0.395s
ok  	gobot/core	0.022s
EXIT=0
```

### 缺失 Total 的修正依据

本次新增的 `services/ai/usage_capture_test.go:41`、`:42` 与 `:70` 曾错误地期望推算 Total，现改为精确断言 -1。依据是 `anthropic_compatible.json` 与 `anthropic_sdk.json` 都没有 total_tokens，任务书要求缺失字段为 -1。同步移除了实现中的 Prompt+Completion 推算；官方样例数值未改。Prompt 的归一化用于统一 hit_rate 分母，不能据此把缺失 Total 当成已上报字段。

```json
{
  "input_tokens": 82,
  "cache_creation_input_tokens": 0,
  "cache_read_input_tokens": 1536,
  "output_tokens": 14
}
```

Anthropic 官方 cookbook 的实际 SDK usage 输出也包含 CacheWrite，断言 `Prompt=3+187361+38=187402`、Total 为 -1。来源：
https://github.com/anthropics/anthropic-cookbook/blob/bfe50e59dbb4f5546a0af9ca36ebb77e637c9ce1/misc/prompt_caching.ipynb

仓库内既有 pragma_test.go、access_test.go、progress_seq_test.go、report_test.go、mode_test.go，以及 B13 的 report/subagent_delivery/progress 源码与 B13-REPORT.md，均未修改。完整全量验收包含这些测试。

### 修正 Total 后另一次全量失败

```text
$ cmd /v:on /c "go test ./... -count=1 & echo EXIT=!ERRORLEVEL!"
exit=1
--- FAIL: TestSpawnReturnsBeforeRunnerFinishes (0.43s)
    manager_test.go:74: Spawn 应立刻返回，实际耗时 245.8235ms
2026/12/10 13:29:51 WARN subagent: shutdown dropped_queued id=sa-1796880591522953300-1
2026/12/10 13:29:51 WARN subagent: task_timeout id=sa-1796880591658572100-1 depth=1
2026/12/10 13:29:51 WARN subagent: shutdown dropped_queued id=sa-1796880591699800300-2
2026/12/10 13:29:51 WARN subagent: shutdown dropped_queued id=sa-1796880591699800300-2
2026/12/10 13:29:51 DEBUG subagent: delivered id=sa-1796880591699800300-1
FAIL
FAIL	gobot/services/subagent	6.576s
ok  	gobot/services/web	2.381s
EXIT=1
```

这次仍是既有 200ms 断言，实际耗时 245.8235ms。未设置 GOFLAGS=-p=1 或用其他方式降低验收并行度。查询 Win32_Processor 的 CIM 命令被拒，未获取 CPU 状态；调度延迟根因不能确认。

### 较早全量通过记录（输出节选）

较早一组第 1 次：

```text
$ cmd /v:on /c "go test ./... -count=1 & echo EXIT=!ERRORLEVEL!"
exit=0
ok  	gobot/services/ai	35.749s
ok  	gobot/services/subagent	0.207s
ok  	gobot/store/usage	7.469s
EXIT=0
```

较早一组第 2 次：

```text
$ cmd /v:on /c "go test ./... -count=1 & echo EXIT=!ERRORLEVEL!"
exit=0
ok  	gobot/services/ai	44.787s
ok  	gobot/services/subagent	0.172s
ok  	gobot/store/usage	3.571s
EXIT=0
```

修正 Total 后一组第 1 次：

```text
$ cmd /v:on /c "go test ./... -count=1 & echo EXIT=!ERRORLEVEL!"
exit=0
ok  	gobot/services/ai	37.791s
ok  	gobot/services/subagent	0.186s
ok  	gobot/store/usage	4.501s
EXIT=0
```

修正 Total 后一组第 2 次：

```text
$ cmd /v:on /c "go test ./... -count=1 & echo EXIT=!ERRORLEVEL!"
exit=0
ok  	gobot/services/ai	49.825s
ok  	gobot/services/subagent	0.162s
ok  	gobot/store/usage	6.136s
EXIT=0
```

修正 Total 后一组第 3 次：

```text
$ cmd /v:on /c "go test ./... -count=1 & echo EXIT=!ERRORLEVEL!"
exit=0
ok  	gobot/services/ai	42.777s
ok  	gobot/services/subagent	0.151s
ok  	gobot/store/usage	4.861s
EXIT=0
```

修正 Total 后再次复核的第 1 次：

```text
$ cmd /v:on /c "go test ./... -count=1 & echo EXIT=!ERRORLEVEL!"
exit=0
ok  	gobot/services/ai	36.353s
ok  	gobot/services/subagent	0.189s
ok  	gobot/store/usage	3.947s
EXIT=0
```

### 相对 B13 的 B14 文件清单（最终验收代码）

- `config.example.yaml`（+2/-0）：示例保留上限与有界队列配置。
- `core/config.go`（+5/-0）：读取配置并拒绝负值。
- `core/model_usage.go`（+38/-0）：统一计数、未知值与会话上下文。
- `core/usage_config_test.go`（+33/-0）：配置默认值与负值验证。
- `main.go`（+13/-0）：创建 store、启动快照刷新并排空采集器。
- `services/ai/client.go`（+41/-6）：采集每次模型尝试的 usage 与固定错误类别。
- `services/ai/commands.go`（+4/-0）：/usage 分发与压缩会话归属。
- `services/ai/context.go`（+1/-0）：摘要请求绑定会话。
- `services/ai/help.go`（+1/-0）：命令提示。
- `services/ai/interject.go`（+6/-0）：群插话绑定模式与会话。
- `services/ai/models.go`（+1/-1）：provider 名与 endpoint/model 同时固定。
- `services/ai/retry.go`（+16/-1）：逐次记录重试，退避取消不产生虚假调用。
- `services/ai/runtimeinfo.go`（+2/-0）：当前 mode 与近期命中率自述。
- `services/ai/service.go`（+3/-0）：采集器接线与主请求会话归属。
- `services/ai/subagent.go`（+2/-0）：子代理请求保留真实事件作用域。
- `services/ai/testdata/usage/anthropic_compatible.json`（+6/-0）：阿里云官方兼容响应摘录。
- `services/ai/testdata/usage/anthropic_sdk.json`（+6/-0）：Anthropic 官方 cookbook 实际输出摘录。
- `services/ai/testdata/usage/dashscope.json`（+8/-0）：官方缓存响应摘录。
- `services/ai/testdata/usage/deepseek.json`（+10/-0）：官方 hit/miss 响应摘录。
- `services/ai/testdata/usage/openai.json`（+15/-0）：官方 OpenAPI 响应摘录。
- `services/ai/usage.go`（+208/-0）：窗口查询、纯文本命令与自述快照。
- `services/ai/usage_capture.go`（+179/-0）：归一化、有界后台队列与归属。
- `services/ai/usage_capture_test.go`（+239/-0）：真实样例、分母、队列与独立调用路径测试。
- `services/ai/usage_test.go`（+197/-0）：命令、样本不足、真实入队落库与快照测试。
- `services/ai/vision.go`（+5/-3）：caption 临时 Client 共享采集器。
- `services/autonote/process.go`（+2/-0）：笔记蒸馏透传真实 SessionID。
- `store/usage/usage.go`（+223/-0）：独立库、原子迁移、聚合与保留策略。
- `store/usage/usage_test.go`（+334/-0）：幂等、事务、进程崩溃恢复测试。
- `docs/B14-REPORT.md`：随块追加证据与不能确认的边界。

### 交付范围检查

此前已对新增行扫描凭据形状，并核对提交文件范围，原始结果如下。

```text
credential-shaped added-line matches=0
forbidden changed paths=0
changed files=29
```

未 push，未调用真实 QQ/provider，未修改 config.yaml / data/providers.json 或 rehearsal 文件。`.local-B14/` 是未提交的验收日志、构建缓存、可写 Git 元数据和 bundle 保存目录。

### 最终版本的既有验收原始输出

以下版本已将缺失 Total 保持为 -1。build、vet、定向测试和连续三次全量测试均 exit=0，三次全量日志没有 FAIL。保留完整输出，不将其解释为真实 provider 端到端可用。

build-accepted

```text
$ cmd /v:on /c "go build ./... & echo EXIT=!ERRORLEVEL!"
exit=0
EXIT=0
```

vet-accepted

```text
$ cmd /v:on /c "go vet ./... & echo EXIT=!ERRORLEVEL!"
exit=0
EXIT=0
```

usage-accepted

```text
$ cmd /v:on /c "go test ./services/ai ./store/usage ./core -run Usage -count=1 & echo EXIT=!ERRORLEVEL!"
exit=0
ok  	gobot/services/ai	1.191s
ok  	gobot/store/usage	0.284s
ok  	gobot/core	0.026s
EXIT=0
```

recheck-run1

```text
$ cmd /v:on /c "go test ./... -count=1 & echo EXIT=!ERRORLEVEL!"
exit=0
?   	gobot	[no test files]
ok  	gobot/adapter	1.533s
ok  	gobot/core	0.239s
?   	gobot/pluginapi	[no test files]
ok  	gobot/services/acp	0.109s
ok  	gobot/services/ai	35.501s
ok  	gobot/services/autonote	5.207s
ok  	gobot/services/community	16.297s
?   	gobot/services/dashscope	[no test files]
ok  	gobot/services/file	9.367s
ok  	gobot/services/groupreq	5.530s
?   	gobot/services/mcp	[no test files]
ok  	gobot/services/memory	5.402s
ok  	gobot/services/plugin	0.774s
ok  	gobot/services/sched	0.945s
ok  	gobot/services/shell	5.887s
?   	gobot/services/skill	[no test files]
ok  	gobot/services/subagent	0.149s
ok  	gobot/services/web	2.046s
ok  	gobot/services/workspace	0.294s
?   	gobot/store/allow	[no test files]
ok  	gobot/store/community	7.585s
?   	gobot/store/group	[no test files]
ok  	gobot/store/memfile	11.004s
ok  	gobot/store/memory	2.029s
ok  	gobot/store/mood	0.126s
?   	gobot/store/notewm	[no test files]
ok  	gobot/store/perm	3.593s
?   	gobot/store/persona	[no test files]
?   	gobot/store/provider	[no test files]
?   	gobot/store/sched	[no test files]
ok  	gobot/store/schema	0.533s
ok  	gobot/store/session	7.753s
ok  	gobot/store/usage	4.683s
ok  	gobot/store/workspace	0.029s
ok  	gobot/tools/b11mdprobe	0.021s
?   	gobot/tools/b5stress	[no test files]
ok  	gobot/tools/testpolicy	0.070s
EXIT=0
```

recheck-run2

```text
$ cmd /v:on /c "go test ./... -count=1 & echo EXIT=!ERRORLEVEL!"
exit=0
?   	gobot	[no test files]
ok  	gobot/adapter	1.697s
ok  	gobot/core	0.254s
?   	gobot/pluginapi	[no test files]
ok  	gobot/services/acp	0.123s
ok  	gobot/services/ai	39.418s
ok  	gobot/services/autonote	7.763s
ok  	gobot/services/community	19.090s
?   	gobot/services/dashscope	[no test files]
ok  	gobot/services/file	15.019s
ok  	gobot/services/groupreq	7.570s
?   	gobot/services/mcp	[no test files]
ok  	gobot/services/memory	7.573s
ok  	gobot/services/plugin	2.574s
ok  	gobot/services/sched	2.790s
ok  	gobot/services/shell	5.722s
?   	gobot/services/skill	[no test files]
ok  	gobot/services/subagent	0.182s
ok  	gobot/services/web	3.638s
ok  	gobot/services/workspace	2.219s
?   	gobot/store/allow	[no test files]
ok  	gobot/store/community	13.402s
?   	gobot/store/group	[no test files]
ok  	gobot/store/memfile	14.702s
ok  	gobot/store/memory	1.896s
ok  	gobot/store/mood	0.149s
?   	gobot/store/notewm	[no test files]
ok  	gobot/store/perm	3.951s
?   	gobot/store/persona	[no test files]
?   	gobot/store/provider	[no test files]
?   	gobot/store/sched	[no test files]
ok  	gobot/store/schema	0.556s
ok  	gobot/store/session	11.279s
ok  	gobot/store/usage	8.311s
ok  	gobot/store/workspace	0.260s
ok  	gobot/tools/b11mdprobe	0.022s
?   	gobot/tools/b5stress	[no test files]
ok  	gobot/tools/testpolicy	0.067s
EXIT=0
```

recheck-run3

```text
$ cmd /v:on /c "go test ./... -count=1 & echo EXIT=!ERRORLEVEL!"
exit=0
?   	gobot	[no test files]
ok  	gobot/adapter	1.363s
ok  	gobot/core	0.185s
?   	gobot/pluginapi	[no test files]
ok  	gobot/services/acp	0.154s
ok  	gobot/services/ai	58.420s
ok  	gobot/services/autonote	10.352s
ok  	gobot/services/community	28.721s
?   	gobot/services/dashscope	[no test files]
ok  	gobot/services/file	12.900s
ok  	gobot/services/groupreq	9.646s
?   	gobot/services/mcp	[no test files]
ok  	gobot/services/memory	9.323s
ok  	gobot/services/plugin	0.671s
ok  	gobot/services/sched	0.887s
ok  	gobot/services/shell	6.710s
?   	gobot/services/skill	[no test files]
ok  	gobot/services/subagent	0.214s
ok  	gobot/services/web	5.011s
ok  	gobot/services/workspace	0.338s
?   	gobot/store/allow	[no test files]
ok  	gobot/store/community	11.010s
?   	gobot/store/group	[no test files]
ok  	gobot/store/memfile	20.556s
ok  	gobot/store/memory	4.489s
ok  	gobot/store/mood	0.145s
?   	gobot/store/notewm	[no test files]
ok  	gobot/store/perm	7.761s
?   	gobot/store/persona	[no test files]
?   	gobot/store/provider	[no test files]
?   	gobot/store/sched	[no test files]
ok  	gobot/store/schema	0.502s
ok  	gobot/store/session	11.516s
ok  	gobot/store/usage	5.134s
ok  	gobot/store/workspace	1.412s
ok  	gobot/tools/b11mdprobe	0.015s
?   	gobot/tools/b5stress	[no test files]
ok  	gobot/tools/testpolicy	0.069s
EXIT=0
```

## 恢复会话复核（第一组）

先核对了三个现有提交：第一块 da0046b、第二块 766ba9d、第三块随后只修订报告。原仓库分支仍为 B13 的 d2b46fc；原 .git 只读，未尝试修改权限。三块实现与已保存提交一致，/usage、自述均已存在，无需重复实现。本轮修复报告后半段被写成问号的说明文字，使用 UTF-8 写入，保留原始测试输出。

本轮按相同环境和原命令连续执行三次，exit 依次为 0、0、1。第三次仍是既有 TestSpawnReturnsBeforeRunnerFinishes 超过 200ms（实测 387.3042ms），没有改测试、调度源码或验收并行度。这组没有达到连续三绿；此前连续三绿的记录不能消除这次失败。以下为这组完整原始输出。

第 1 次：

```text
$ cmd /v:on /c "go test ./... -count=1 & echo EXIT=!ERRORLEVEL!"
exit=0
?   	gobot	[no test files]
ok  	gobot/adapter	2.001s
ok  	gobot/core	0.178s
?   	gobot/pluginapi	[no test files]
ok  	gobot/services/acp	0.089s
ok  	gobot/services/ai	35.629s
ok  	gobot/services/autonote	6.218s
ok  	gobot/services/community	17.881s
?   	gobot/services/dashscope	[no test files]
ok  	gobot/services/file	10.626s
ok  	gobot/services/groupreq	5.942s
?   	gobot/services/mcp	[no test files]
ok  	gobot/services/memory	5.710s
ok  	gobot/services/plugin	0.765s
ok  	gobot/services/sched	0.906s
ok  	gobot/services/shell	5.982s
?   	gobot/services/skill	[no test files]
ok  	gobot/services/subagent	0.198s
ok  	gobot/services/web	2.230s
ok  	gobot/services/workspace	0.360s
?   	gobot/store/allow	[no test files]
ok  	gobot/store/community	6.929s
?   	gobot/store/group	[no test files]
ok  	gobot/store/memfile	12.038s
ok  	gobot/store/memory	1.665s
ok  	gobot/store/mood	0.169s
?   	gobot/store/notewm	[no test files]
ok  	gobot/store/perm	4.296s
?   	gobot/store/persona	[no test files]
?   	gobot/store/provider	[no test files]
?   	gobot/store/sched	[no test files]
ok  	gobot/store/schema	0.525s
ok  	gobot/store/session	9.166s
ok  	gobot/store/usage	3.738s
ok  	gobot/store/workspace	0.034s
ok  	gobot/tools/b11mdprobe	0.026s
?   	gobot/tools/b5stress	[no test files]
ok  	gobot/tools/testpolicy	0.091s
EXIT=0
```


第 2 次：

```text
$ cmd /v:on /c "go test ./... -count=1 & echo EXIT=!ERRORLEVEL!"
exit=0
?   	gobot	[no test files]
ok  	gobot/adapter	1.324s
ok  	gobot/core	0.185s
?   	gobot/pluginapi	[no test files]
ok  	gobot/services/acp	0.149s
ok  	gobot/services/ai	43.884s
ok  	gobot/services/autonote	9.393s
ok  	gobot/services/community	20.742s
?   	gobot/services/dashscope	[no test files]
ok  	gobot/services/file	13.232s
ok  	gobot/services/groupreq	8.243s
?   	gobot/services/mcp	[no test files]
ok  	gobot/services/memory	7.394s
ok  	gobot/services/plugin	0.656s
ok  	gobot/services/sched	0.857s
ok  	gobot/services/shell	6.817s
?   	gobot/services/skill	[no test files]
ok  	gobot/services/subagent	0.176s
ok  	gobot/services/web	2.143s
ok  	gobot/services/workspace	0.517s
?   	gobot/store/allow	[no test files]
ok  	gobot/store/community	10.630s
?   	gobot/store/group	[no test files]
ok  	gobot/store/memfile	13.491s
ok  	gobot/store/memory	1.816s
ok  	gobot/store/mood	0.130s
?   	gobot/store/notewm	[no test files]
ok  	gobot/store/perm	5.866s
?   	gobot/store/persona	[no test files]
?   	gobot/store/provider	[no test files]
?   	gobot/store/sched	[no test files]
ok  	gobot/store/schema	0.508s
ok  	gobot/store/session	10.372s
ok  	gobot/store/usage	5.579s
ok  	gobot/store/workspace	0.033s
ok  	gobot/tools/b11mdprobe	0.028s
?   	gobot/tools/b5stress	[no test files]
ok  	gobot/tools/testpolicy	0.081s
EXIT=0
```


第 3 次：

```text
$ cmd /v:on /c "go test ./... -count=1 & echo EXIT=!ERRORLEVEL!"
exit=1
?   	gobot	[no test files]
ok  	gobot/adapter	1.365s
ok  	gobot/core	3.205s
?   	gobot/pluginapi	[no test files]
ok  	gobot/services/acp	3.604s
ok  	gobot/services/ai	46.960s
ok  	gobot/services/autonote	13.329s
ok  	gobot/services/community	29.117s
?   	gobot/services/dashscope	[no test files]
ok  	gobot/services/file	13.062s
ok  	gobot/services/groupreq	7.621s
?   	gobot/services/mcp	[no test files]
ok  	gobot/services/memory	7.689s
ok  	gobot/services/plugin	0.693s
ok  	gobot/services/sched	1.162s
ok  	gobot/services/shell	5.848s
?   	gobot/services/skill	[no test files]
--- FAIL: TestSpawnReturnsBeforeRunnerFinishes (0.45s)
    manager_test.go:74: Spawn 应立刻返回，实际耗时 387.3042ms
2026/12/10 14:02:59 WARN subagent: task_timeout id=sa-1796882579086150600-1 depth=1
2026/12/10 14:02:59 WARN subagent: shutdown dropped_queued id=sa-1796882579307360600-2
2026/12/10 14:02:59 WARN subagent: shutdown dropped_queued id=sa-1796882579307360600-2
2026/12/10 14:02:59 DEBUG subagent: delivered id=sa-1796882579307360600-1
FAIL
FAIL	gobot/services/subagent	8.083s
ok  	gobot/services/web	1.857s
ok  	gobot/services/workspace	0.575s
?   	gobot/store/allow	[no test files]
ok  	gobot/store/community	11.268s
?   	gobot/store/group	[no test files]
ok  	gobot/store/memfile	21.190s
ok  	gobot/store/memory	3.931s
ok  	gobot/store/mood	9.170s
?   	gobot/store/notewm	[no test files]
ok  	gobot/store/perm	5.382s
?   	gobot/store/persona	[no test files]
?   	gobot/store/provider	[no test files]
?   	gobot/store/sched	[no test files]
ok  	gobot/store/schema	0.409s
ok  	gobot/store/session	11.764s
ok  	gobot/store/usage	5.214s
ok  	gobot/store/workspace	5.667s
ok  	gobot/tools/b11mdprobe	9.532s
?   	gobot/tools/b5stress	[no test files]
ok  	gobot/tools/testpolicy	3.410s
FAIL
EXIT=1
```

## 恢复会话复核（第二组）

仍使用前述进程环境和相同原命令。第 1 次通过，第 2 次失败后补完第 3 次；结果为 0、1、0。这组仍未连续三绿。第 2 次唯一失败为既有 Spawn 200ms 断言（实测 308.056ms），根因未确认。没有修改任何代码或断言来让结果变绿。

第 1 次：

```text
$ cmd /v:on /c "go test ./... -count=1 & echo EXIT=!ERRORLEVEL!"
exit=0
?   	gobot	[no test files]
ok  	gobot/adapter	1.484s
ok  	gobot/core	0.147s
?   	gobot/pluginapi	[no test files]
ok  	gobot/services/acp	0.114s
ok  	gobot/services/ai	33.259s
ok  	gobot/services/autonote	5.622s
ok  	gobot/services/community	15.703s
?   	gobot/services/dashscope	[no test files]
ok  	gobot/services/file	9.051s
ok  	gobot/services/groupreq	5.921s
?   	gobot/services/mcp	[no test files]
ok  	gobot/services/memory	5.547s
ok  	gobot/services/plugin	0.735s
ok  	gobot/services/sched	1.050s
ok  	gobot/services/shell	5.991s
?   	gobot/services/skill	[no test files]
ok  	gobot/services/subagent	0.199s
ok  	gobot/services/web	2.058s
ok  	gobot/services/workspace	0.496s
?   	gobot/store/allow	[no test files]
ok  	gobot/store/community	7.032s
?   	gobot/store/group	[no test files]
ok  	gobot/store/memfile	10.679s
ok  	gobot/store/memory	1.708s
ok  	gobot/store/mood	0.151s
?   	gobot/store/notewm	[no test files]
ok  	gobot/store/perm	4.010s
?   	gobot/store/persona	[no test files]
?   	gobot/store/provider	[no test files]
?   	gobot/store/sched	[no test files]
ok  	gobot/store/schema	0.390s
ok  	gobot/store/session	8.100s
ok  	gobot/store/usage	4.283s
ok  	gobot/store/workspace	0.079s
ok  	gobot/tools/b11mdprobe	0.058s
?   	gobot/tools/b5stress	[no test files]
ok  	gobot/tools/testpolicy	0.112s
EXIT=0
```


第 2 次：

```text
$ cmd /v:on /c "go test ./... -count=1 & echo EXIT=!ERRORLEVEL!"
exit=1
?   	gobot	[no test files]
ok  	gobot/adapter	2.906s
ok  	gobot/core	3.819s
?   	gobot/pluginapi	[no test files]
ok  	gobot/services/acp	2.837s
ok  	gobot/services/ai	45.109s
ok  	gobot/services/autonote	13.008s
ok  	gobot/services/community	30.074s
?   	gobot/services/dashscope	[no test files]
ok  	gobot/services/file	13.463s
ok  	gobot/services/groupreq	6.687s
?   	gobot/services/mcp	[no test files]
ok  	gobot/services/memory	6.978s
ok  	gobot/services/plugin	1.000s
ok  	gobot/services/sched	1.011s
ok  	gobot/services/shell	6.570s
?   	gobot/services/skill	[no test files]
--- FAIL: TestSpawnReturnsBeforeRunnerFinishes (0.34s)
    manager_test.go:74: Spawn 应立刻返回，实际耗时 308.056ms
2026/12/10 14:05:29 WARN subagent: shutdown dropped_queued id=sa-1796882729010460400-1
2026/12/10 14:05:29 WARN subagent: task_timeout id=sa-1796882729239575100-1 depth=1
2026/12/10 14:05:29 WARN subagent: shutdown dropped_queued id=sa-1796882729279835100-2
2026/12/10 14:05:29 WARN subagent: shutdown dropped_queued id=sa-1796882729279835100-2
2026/12/10 14:05:29 DEBUG subagent: delivered id=sa-1796882729279835100-1
FAIL
FAIL	gobot/services/subagent	6.387s
ok  	gobot/services/web	3.370s
ok  	gobot/services/workspace	0.724s
?   	gobot/store/allow	[no test files]
ok  	gobot/store/community	11.197s
?   	gobot/store/group	[no test files]
ok  	gobot/store/memfile	24.999s
ok  	gobot/store/memory	3.102s
ok  	gobot/store/mood	7.592s
?   	gobot/store/notewm	[no test files]
ok  	gobot/store/perm	5.575s
?   	gobot/store/persona	[no test files]
?   	gobot/store/provider	[no test files]
?   	gobot/store/sched	[no test files]
ok  	gobot/store/schema	0.416s
ok  	gobot/store/session	11.609s
ok  	gobot/store/usage	5.977s
ok  	gobot/store/workspace	8.138s
ok  	gobot/tools/b11mdprobe	7.839s
?   	gobot/tools/b5stress	[no test files]
ok  	gobot/tools/testpolicy	5.799s
FAIL
EXIT=1
```


第 3 次：

```text
$ cmd /v:on /c "go test ./... -count=1 & echo EXIT=!ERRORLEVEL!"
exit=0
?   	gobot	[no test files]
ok  	gobot/adapter	1.492s
ok  	gobot/core	0.258s
?   	gobot/pluginapi	[no test files]
ok  	gobot/services/acp	0.118s
ok  	gobot/services/ai	35.929s
ok  	gobot/services/autonote	5.872s
ok  	gobot/services/community	18.565s
?   	gobot/services/dashscope	[no test files]
ok  	gobot/services/file	10.717s
ok  	gobot/services/groupreq	5.798s
?   	gobot/services/mcp	[no test files]
ok  	gobot/services/memory	5.424s
ok  	gobot/services/plugin	0.707s
ok  	gobot/services/sched	0.924s
ok  	gobot/services/shell	6.165s
?   	gobot/services/skill	[no test files]
ok  	gobot/services/subagent	0.194s
ok  	gobot/services/web	2.010s
ok  	gobot/services/workspace	0.612s
?   	gobot/store/allow	[no test files]
ok  	gobot/store/community	8.742s
?   	gobot/store/group	[no test files]
ok  	gobot/store/memfile	14.271s
ok  	gobot/store/memory	1.768s
ok  	gobot/store/mood	0.186s
?   	gobot/store/notewm	[no test files]
ok  	gobot/store/perm	3.627s
?   	gobot/store/persona	[no test files]
?   	gobot/store/provider	[no test files]
?   	gobot/store/sched	[no test files]
ok  	gobot/store/schema	0.357s
ok  	gobot/store/session	9.803s
ok  	gobot/store/usage	3.935s
ok  	gobot/store/workspace	0.083s
ok  	gobot/tools/b11mdprobe	0.081s
?   	gobot/tools/b5stress	[no test files]
ok  	gobot/tools/testpolicy	0.171s
EXIT=0
```

## 恢复会话最终验收（连续三绿）

代码与前两组一致，期间只修订报告。没有修改既有断言，没有 t.Skip，没有改变包并行度，没有设置 GOFLAGS=-p=1。最后按同一原命令连续执行三次，exit=0/0/0，三份日志均无 FAIL，达到连续三次全量通过；前两组偶发失败的根因仍不能确认。

build / vet 沿用本报告 build-accepted、vet-accepted 的执行证据（均 exit=0）；恢复会话未修改代码，不重复小炎已复跑的 build 与定向测试。以下三轮为本会话实际执行的完整原始输出。

第 1 次：

```text
$ cmd /v:on /c "go test ./... -count=1 & echo EXIT=!ERRORLEVEL!"
exit=0
?   	gobot	[no test files]
ok  	gobot/adapter	1.932s
ok  	gobot/core	0.191s
?   	gobot/pluginapi	[no test files]
ok  	gobot/services/acp	0.106s
ok  	gobot/services/ai	35.969s
ok  	gobot/services/autonote	5.541s
ok  	gobot/services/community	18.104s
?   	gobot/services/dashscope	[no test files]
ok  	gobot/services/file	8.367s
ok  	gobot/services/groupreq	5.769s
?   	gobot/services/mcp	[no test files]
ok  	gobot/services/memory	4.921s
ok  	gobot/services/plugin	0.728s
ok  	gobot/services/sched	0.861s
ok  	gobot/services/shell	5.973s
?   	gobot/services/skill	[no test files]
ok  	gobot/services/subagent	0.158s
ok  	gobot/services/web	2.138s
ok  	gobot/services/workspace	0.396s
?   	gobot/store/allow	[no test files]
ok  	gobot/store/community	6.867s
?   	gobot/store/group	[no test files]
ok  	gobot/store/memfile	12.161s
ok  	gobot/store/memory	1.693s
ok  	gobot/store/mood	0.109s
?   	gobot/store/notewm	[no test files]
ok  	gobot/store/perm	3.581s
?   	gobot/store/persona	[no test files]
?   	gobot/store/provider	[no test files]
?   	gobot/store/sched	[no test files]
ok  	gobot/store/schema	0.429s
ok  	gobot/store/session	9.368s
ok  	gobot/store/usage	3.358s
ok  	gobot/store/workspace	0.032s
ok  	gobot/tools/b11mdprobe	0.017s
?   	gobot/tools/b5stress	[no test files]
ok  	gobot/tools/testpolicy	0.111s
EXIT=0
```


第 2 次：

```text
$ cmd /v:on /c "go test ./... -count=1 & echo EXIT=!ERRORLEVEL!"
exit=0
?   	gobot	[no test files]
ok  	gobot/adapter	3.194s
ok  	gobot/core	0.858s
?   	gobot/pluginapi	[no test files]
ok  	gobot/services/acp	0.908s
ok  	gobot/services/ai	53.151s
ok  	gobot/services/autonote	3.384s
ok  	gobot/services/community	36.983s
?   	gobot/services/dashscope	[no test files]
ok  	gobot/services/file	10.619s
ok  	gobot/services/groupreq	5.950s
?   	gobot/services/mcp	[no test files]
ok  	gobot/services/memory	5.717s
ok  	gobot/services/plugin	2.687s
ok  	gobot/services/sched	2.781s
ok  	gobot/services/shell	6.521s
?   	gobot/services/skill	[no test files]
ok  	gobot/services/subagent	4.868s
ok  	gobot/services/web	3.404s
ok  	gobot/services/workspace	1.766s
?   	gobot/store/allow	[no test files]
ok  	gobot/store/community	9.402s
?   	gobot/store/group	[no test files]
ok  	gobot/store/memfile	25.279s
ok  	gobot/store/memory	1.889s
ok  	gobot/store/mood	7.721s
?   	gobot/store/notewm	[no test files]
ok  	gobot/store/perm	3.837s
?   	gobot/store/persona	[no test files]
?   	gobot/store/provider	[no test files]
?   	gobot/store/sched	[no test files]
ok  	gobot/store/schema	0.435s
ok  	gobot/store/session	13.610s
ok  	gobot/store/usage	6.522s
ok  	gobot/store/workspace	7.069s
ok  	gobot/tools/b11mdprobe	11.690s
?   	gobot/tools/b5stress	[no test files]
ok  	gobot/tools/testpolicy	7.242s
EXIT=0
```


第 3 次：

```text
$ cmd /v:on /c "go test ./... -count=1 & echo EXIT=!ERRORLEVEL!"
exit=0
?   	gobot	[no test files]
ok  	gobot/adapter	1.564s
ok  	gobot/core	0.232s
?   	gobot/pluginapi	[no test files]
ok  	gobot/services/acp	0.135s
ok  	gobot/services/ai	41.846s
ok  	gobot/services/autonote	7.714s
ok  	gobot/services/community	19.678s
?   	gobot/services/dashscope	[no test files]
ok  	gobot/services/file	12.363s
ok  	gobot/services/groupreq	7.074s
?   	gobot/services/mcp	[no test files]
ok  	gobot/services/memory	7.460s
ok  	gobot/services/plugin	0.656s
ok  	gobot/services/sched	1.030s
ok  	gobot/services/shell	6.417s
?   	gobot/services/skill	[no test files]
ok  	gobot/services/subagent	0.149s
ok  	gobot/services/web	2.280s
ok  	gobot/services/workspace	0.531s
?   	gobot/store/allow	[no test files]
ok  	gobot/store/community	10.945s
?   	gobot/store/group	[no test files]
ok  	gobot/store/memfile	16.900s
ok  	gobot/store/memory	1.785s
ok  	gobot/store/mood	0.184s
?   	gobot/store/notewm	[no test files]
ok  	gobot/store/perm	6.186s
?   	gobot/store/persona	[no test files]
?   	gobot/store/provider	[no test files]
?   	gobot/store/sched	[no test files]
ok  	gobot/store/schema	2.565s
ok  	gobot/store/session	10.887s
ok  	gobot/store/usage	5.015s
ok  	gobot/store/workspace	0.025s
ok  	gobot/tools/b11mdprobe	0.019s
?   	gobot/tools/b5stress	[no test files]
ok  	gobot/tools/testpolicy	0.069s
EXIT=0
```

### 最终交付边界

- 原仓库 HEAD 仍为 d2b46fc；三个提交保存在 .local-B14/commit-metadata，第三块仅追加报告并 amend，因此该副本相对 B13 仍恰好三个提交。
- .local-B14/B14.bundle 按第三块最终提交重新生成，refs/heads/codex/agent-qq-community 是导出引用；使用上文 fetch 命令即可导入为 b14-delivery。由于原 .git 只读，未执行导入，未 push。
- 本轮 UTF-8 严格解码通过，报告无替代字符、无连续问号损坏；原始日志不作改写。
- 对新增行扫描凭据形状为 0，禁止路径改动为 0，B14 文件共 29 个；B13 源码、报告和指定既有测试文件的 diff 为空。

## 自检清单

1. 自己跑过全部验收命令？是；build / vet / 三次 -count=1 全量均有原始输出。
2. 有输出是推测而非实测？否；不能确认项独立列出，未以编译替代运行证据。
3. 改了任务书范围外文件？否；临时日志/缓存与提交副本仅保存在未提交的 .local-B14/。
4. 删除或弱化既有断言？否；新增 Total 断言按字段缺失要求改为精确 -1，依据见上文。
5. 数字与文件名真实存在？是；来自保留的命令日志、fixture 与 Git diff。
