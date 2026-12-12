# B22 报告：凭据不再进上下文 + 子代理调度三个真缺陷

## 做了什么

三件事，对应三个 commit：

**① 凭据不进上下文、不落库 + 敏感路径默认拒绝**（`3d856f8`）

- `services/ai/redact.go`：唯一的清洗实现 `redactSensitive`，覆盖 `sk-*` / `sk-sp-*`、
  `secret=` / `api_key=` / `token=` / `passwd=`、`Bearer`、PEM 私钥块、`rkey=`、JWT 三段式，
  替换成 `<REDACTED:形状:原长度>`（保留"这里原本有个 115 字节的 sk 密钥"的可诊断信息，不留原文片段）。
- 两条边界各调一次，函数分开命名（`redactForMessages` / `redactForStore`），让"两处都得改"在源码里看得见：
  - 边界①：`services/ai/service.go:1053`（主循环）、`services/ai/subagent.go:238`（普通循环）、
    `services/ai/subagent.go:321`（goal 循环）；
  - 边界②：`services/ai/executor.go:209`（`agent_steps.result`）、`services/ai/executor.go:262`
    （`agent_steps.args`）。
- 另外补了一个口子：模型自己发出的 `tool_calls.arguments` 也要洗（`redactAssistantToolCalls`，
  `services/ai/redact.go:92`）。否则"模型把读到的密钥写进 write_file 的 content"会让同一条凭据
  从第二个口子回流上下文——测试里就是这么发现的。
- `services/ai/sensitive.go`：`read_file` / `workspace_read` / `run_command` 命中
  `config.yaml`、`config.yml`、`.env`/`.env.*`、`credentials*`、`*.pem`、`id_rsa*`、`*.key`、
  `appsettings*secret*` 时默认拒绝，并且**在审批体系之外**执行（`executor.go:277`）——
  审批可以被"以后都允许"永久放行，这次事故正好是那种形状。
- 确需读取只能由主人发 `/readsecret <路径>`（`services/ai/commands.go`）：一次性、60 秒、单次使用、
  不写 allow 库。命令解析在模型调用之前，模型无法给自己发许可。
- `run_command` 侧按"命令里出现敏感文件名即拒绝"判定（`sensitiveCommandTarget`）：
  `Get-Content` / `cat` / `Select-String` / `findstr` / `.Value` / 复制再读，全都不用逐一枚举动词。

**② 催办符号不触发重活 + 重复派发去重**（`a669cbe`）

- `services/ai/sparse.go`：`isNudgeInput` 判定"纯标点表情"或"整条只有一个字"；
  `service.go` 把标记放进 context；`executor.go:247` 在 authorize 之前拦下一切非只读工具，
  复用 B18 的 `ToolHasNoSideEffects`，`check_subagent` 单独放行（催办的正确回应是汇报在办任务进度）。
- `services/subagent/manager.go`：`Spawn` 用 `DedupKey(scope, task, goal)` 去重。任务排队/执行中，
  或已完成但结果还没回投时，直接返回已有快照 + `DuplicateTaskError`；工具层（`services/ai/subagent.go`）
  把已有 `task_id` 原样交回，并打 `WARN subagent: spawn_dedup ...`。
  窗口 `Config.DedupTTL`，配置项 `ai.subagent_dedup_ttl`（默认 600 秒）；统计新增 `Deduplicated`，
  启动日志新增去重窗口一项。

**③ goal 自评不采信 + 超时/退出码/编码**（本 commit；① ② 分别是 `3d856f8` / `a669cbe`）

- `services/ai/goalaudit.go`：`runSubagentGoal` 每一轮记录子代理亲手写出的脚本
  （`write_file`、`workspace_manage` 的 write/move/copy、shell 的 `Set-Content`/`Out-File`/`New-Item` 等）；
  `judgeGoal` 发现验收命令引用这些文件时，**连跑都不跑**，直接判 `GoalUndetermined` +
  "判定为自评，未采信"（`services/ai/subagent.go:365`）。判定在程序侧。
- `run_command` 工具级超时：`Tool.Timeout` 由 `ai.tool_timeout`（默认 120s）注入
  （`services/shell/shell.go` + `main.go`）；shell 自身超时包上 `context.DeadlineExceeded`，
  归到 `timeout` 标签。
- `toolFailureReason` 补 `exit_<code>`（`services/ai/tool_log.go`）。
- `agent_steps.args/result` 入库前统一 UTF-8（`store/session/text.go`，在 `BeginStep`/`UpdateStep` 里调）。

## 验收命令输出

构建、vet、全仓测试连跑 3 次（`.local.b22-test1/2/3.log`）：

```
> go build ./...            → 无输出（成功）
> go vet ./...              → 无输出（成功）
> go test ./... -count=1    → RUN1=PASS
> go test ./... -count=1    → RUN2=PASS
> go test ./... -count=1    → RUN3=PASS
```

`go test ./...` 覆盖 31 个包含测试的包，无 FAIL、无 SKIP 新增。`go mod tidy` 无 diff
（`golang.org/x/text` 由间接依赖提为直接依赖，已在 ③ 的 go.mod 里）。

## 有证据

| 任务书要求 | 证据（测试名 → 断言） |
|---|---|
| 造一个含 `sk-sp-xxxx` 的工具结果 → 进 messages 和落库后都查不到原值 | `TestCredentialNeverReachesMessagesOrSessionDB`：真跑一遍 `Handle`，工具返回 `sk-sp-…`/`secret:`/`Bearer` 三种凭据；断言第二次模型请求体里三种原值都不存在、且含 `REDACTED`；再把 `session.db` + `session.db-wal` 当字节流扫，三种原值都不存在 |
| 上一条的扫描方式不是空转 | 同一测试用 `VISIBLE-CONTROL` 做正对照：同一份工具结果里的普通标记必须能在库里找到。找不到就 FAIL（"扫描方式无效"） |
| `read_file` 读 `config.yaml` → 被拒且日志有拒绝记录 | `TestSensitivePathDeniedByDefaultAndLogged`：5 个路径（`config.yaml`/`.env`/`id_rsa`/`.pem`/裸 `config.yaml`）全部返回"已拒绝"，回调计数 0，日志含 `sensitive_path decision=denied`，`agent_steps` 里状态为 `rejected` |
| `run_command` 侧识别读敏感文件的命令 | `TestSensitiveCommandTextIsRecognised`：`Get-Content config.yaml`、`cat .env`、`Select-String -Path .\config.yaml`、`findstr … config.yaml`、`credentials.json` 全部拒绝且回调 0 次；`go test ./...`、`Get-Content README.md`、`Get-ChildItem .\skills` 正常执行 |
| 清洗不许误伤 `skill`/`risk`/`task-` | `TestRedactLeavesOrdinaryTextAlone`：12 条正常文本（含 `task-1234567890123456`、`risk-assessment`、`disk-usage 98%`、`password: required`）往返后完全不变 |
| 形状覆盖齐全 | `TestRedactCoversCredentialShapes`：7 种形状逐个断言"原值消失 + 形状标签出现 + 幂等" |
| 符号消息那轮无副作用工具成功 | `TestSparseTurnOnlyAllowsReadOnlyTools`：同一 ctx 下 `run_command`/`write_file`/`spawn_subagent` 全部"已拒绝"，副作用计数 0，`subagents.Stats().Submitted==0`；`workspace_read` 仍可执行 |
| 输入 `？`/`🤔`/`。`/`a` 时本轮确实进闸门 | `TestNudgeInputReachesExecutorGate`：四个输入各跑一遍完整 `Handle`，模型主动要 `write_file`，断言回调 0 次（证明 ctx 标记不是死代码） |
| 连发两次相同 goal → 只创建 1 个任务，第二次拿到同一个 id | `TestSpawnDeduplicatesSameTaskInScope`：空白差异也算同一任务，`second.ID==first.ID`、`Submitted==1`、`Deduplicated==1`、`errors.Is(err, ErrDuplicateTask)`；不同 scope、不同 `goal_checks` 各自允许 |
| 去重 TTL 可配置、会过期 | `TestSpawnDedupExpiresAfterTTL`：`Config{DedupTTL: 30s}` + 假时钟，过期后重新派发成功 |
| 自己写脚本自己过必须不过 | `TestSelfWrittenVerifyScriptIsNotAccepted`：子代理先 `workspace_manage write verify-003b.ps1`，验收命令是 `pwsh -File verify-003b.ps1`；断言 `Verdict != GoalSatisfied`、结论含"自评/未采信"、验收命令一次都没跑 |
| 上一条不是把正常验收也打死 | `TestExternalGoalCheckStillJudged`：同一装置、验收命令换成 `cargo build -p la-model`，正常判定通过 |
| 超时归 `timeout`、退出码可区分 | `TestToolFailureReasonReportsExitCode`（`exit_1`/`exit_127`/`exit 0`→`error`/超时→`timeout`）；`TestToolLevelTimeoutCancelsCallback`（`Tool.Timeout=50ms`，回调在 ctx 取消时返回，日志 `reason=timeout`） |
| 入库前统一 UTF-8，失败要标记 | `TestStepTextIsNormalizedToValidUTF8`：GBK 的"中文"→ 入库后是合法 UTF-8 且内容正确；`FF FE 61 80` → 替换为占位符并带标记；合法文本一字不改 |
| 不弱化既有断言 | `manager_test.go` 的并发排队用例只把三个任务的文本改成不同值（断言原样保留），因为新去重语义会让"三个相同任务"变成一个 |

## 不能确认

1. **真机破坏性验证没做**。我只有等价测试：`TestCredentialNeverReachesMessagesOrSessionDB` 走的是真实
   `Handle` → `executeTool` → SQLite 路径，扫的是 `session.db`/`-wal` 字节流，但它跑在临时目录里。
   部署到你那台机器上、由你亲自让 bot 读 `config.yaml` 再扫库，才算数。
2. **`sk-` 正则的边界**。我按"词边界 + ≥8 位"设计，`task-`/`risk-`/`skill` 不命中已测。
   但真实密钥若不含 `sk-` 前缀（例如某些中转站的自定义 key 形态），只能靠 `api_key=`/`secret=`
   的键名规则兜底；纯随机长串裸写在没有键名时不会被识别。
3. **敏感文件名清单是白名单式枚举**。`config.toml`、`secrets.yaml`、`*.p12`、`*.jks` 不在清单里，
   读了不会被拦（内容仍会被脱敏）。加名单是改一行，但会扩大误伤面，需要你定。
4. **`run_command` 判定可能误伤**：只要命令里出现敏感文件名就拒绝，所以
   `Select-String -Pattern "config.yaml" README.md`（只把文件名当搜索词）也会被拒。
   我选了"宁可误拒"这一侧；如果你要更细，得做动词+路径的两段解析，漏一个就漏一片。
5. **单字回复的边界是我替你做的选择**。任务书要求 `a` 也进闸门，所以 `isNudgeInput` 把
   "整条只有一个字"也算催办（`1`、`好` 同样受限）。这一轮只是不能用副作用工具，回复正文照常。
   若你只想拦标点/表情，把 `isNudgeInput` 里的单字分支删掉即可。
6. **goal 自评只覆盖"验收命令引用了自己写的脚本"这一形状**。如果子代理把脚本改名后由外部命令
   间接调用、或验收命令本身很弱（`cargo build` 对空壳 crate 返回 0），程序判不出来。
   后者是"检查太松"，不是"自评"，本轮没动。
7. **`/readsecret` 的一次性许可按文件名匹配**，不解析相对路径（工具里的 `.\config.yaml` 与
   绝对路径都归一到 basename）。同一分钟内另一个同名文件也会被放行一次——已明确限定 60 秒、单次，
   且内容仍会被脱敏。
8. **超时的实际秒数**：`ai.tool_timeout` 默认 120s，比 shell 内部默认 30s（code 模式 120s）宽，
   工具级是外层硬上限。真机上 `elapsed_ms=67914` 那条是不是正好被新上限截住，要实测。
9. **GB18030 解码门槛**用了"无替换符、无控制字符"的启发式。极端情况下正常 GBK 文本可能被判成
   "转码失败"而留下标记（不会写非法字节），需要真机日志确认 4 条历史记录的转码结果。

## 改的文件

```
新增  services/ai/redact.go            统一清洗 + 两条边界包装 + tool_calls 参数清洗
新增  services/ai/redact_test.go       形状/误伤/破坏性等价/敏感路径/许可测试
新增  services/ai/sensitive.go         敏感文件判定、命令文本识别、一次性许可、执行器闸门
新增  services/ai/sparse.go            催办输入判定 + 符号轮只读白名单
新增  services/ai/sparse_test.go       闸门与端到端测试
新增  services/ai/goalaudit.go         自评脚本识别
新增  services/ai/goalaudit_test.go    自评不采信 + 正对照 + 识别单测
新增  services/ai/tool_timeout_test.go 退出码标签 + 工具级超时
新增  store/session/text.go            入库前 UTF-8 归一
新增  store/session/text_test.go       GBK/非法字节/正常文本
新增  services/subagent/dedup_test.go  去重、TTL、去重后任务仍可用
改动  services/ai/executor.go          两条边界清洗 + 符号闸门 + 敏感路径闸门
改动  services/ai/service.go           清洗调用、符号标记、子代理去重窗口、secretPermits
改动  services/ai/subagent.go          子代理两条循环清洗、selfWritten、重复 spawn 提示
改动  services/ai/commands.go          /readsecret 命令入口
改动  services/ai/tool_log.go          exit_<code>
改动  services/subagent/manager.go     去重键/条目/TTL/统计/Limits
改动  services/subagent/subagent.go    ErrDuplicateTask + DuplicateTaskError
改动  services/subagent/manager_test.go 并发用例改用不同 task 文本（断言未改）
改动  services/shell/shell.go          工具级超时注入 + 超时错误包装
改动  store/session/run.go             BeginStep/UpdateStep 前归一
改动  core/config.go                   ai.tool_timeout / ai.subagent_dedup_ttl
改动  main.go                          run_command 注册带超时，子代理日志加去重窗口
改动  go.mod                           golang.org/x/text 提为直接依赖
```

没有碰：`E:\canmao-rehearsal\`、`config.yaml`、`providers.json`、`prompts/`（`prompts/work.md.bak-1212-0913`
等未跟踪文件是原有残留，我没动也没 add）。`git add` 逐文件列举，未用 `-A`，未 push。

## 自检清单

- [x] 三个 commit 分开：`3d856f8`（清洗+敏感路径）、`a669cbe`（符号闸门+去重）、本 commit（自评+超时/标签/编码）
- [x] 清洗在 messages 与落库两条边界都调了（`grep redactForMessages / redactForStore` 可见 5 处调用）
- [x] 敏感路径默认拒绝，且与审批体系解耦（`executor.go:277` 在 approvals 之前）
- [x] 符号消息那轮副作用工具 0 次成功执行（执行器闸门 + 端到端两个测试）
- [x] 重复 spawn 返回已有 `task_id`（Manager 层去重，工具层明确回话）
- [x] 自评脚本不算通过，且连跑都不跑
- [x] `go build ./...` / `go vet ./...` / `go test ./... -count=1` ×3 全绿
- [x] 未 `t.Skip`，未删除/弱化既有断言（唯一的测试改动是让三个任务"真的不同"）
- [x] B7–B21 语义未改：B10 日志脱敏、B18 plan 闸门/`ToolHasNoSideEffects`、B19 钩子与 announce 过滤、
      B20 authority、B21 category/resolveWindow 的既有测试全绿

## 风险与后续（不在本次范围）

- 敏感文件清单与 `run_command` 误拒面，建议真机跑一周日志后按实际误报调整。
- 子代理验收"检查太松"（`cargo build` 对空壳 crate 返回 0）是另一类问题：需要"验收必须包含行为断言"
  的规则，不是自评判定能覆盖的。
- 历史库里已被洗过的那 18 行之外，建议再扫一次 `agent_steps`（本轮只保证新写入干净）。

## Commit

```
3d856f8  fix(security): 工具结果在进上下文与落库前统一脱敏, 敏感文件默认拒绝
a669cbe  fix(agent): 催办符号不触发重活, 重复派发返回已有 task_id
本 commit fix(goal): 自评验收不采信, 补齐工具超时/退出码/编码归一
```