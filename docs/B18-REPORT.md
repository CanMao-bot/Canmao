# B18 交付记录：子代理规格化 + code 模式移交子代理

## 先说结论边界

1. **代码路径与测试在本机全绿**：`go build ./...`、`go vet ./...` 退出码 0；
   `go test ./... -count=1` 连跑 3 次退出码 0（`.local-B18/run1.log`…`run3.log`，
   26 个包 `ok`，0 个 `FAIL`，0 个 `SKIP` 字样）。
2. **没有任何“真机已验证生效”的结论**。带 `model`/`thinking`/`workdir` 的实跑、
   `check_subagent` 结果、`/usage` 里的子代理样本，都要等你部署后看。本报告不写
   “预计生效”。
3. **B14 的采集口径没改**。子代理调用进入同一个 usage recorder，归属发起人当前
   会话与模式桶（work；遗留 code 会话则是 code），`/usage` 里**不会**多出一行
   “子代理”，而是同一个 `[work]` 的调用数/Prompt 变大。真机对账时按这个口径看。

---

## 三个提交

| # | commit | 内容 |
| --- | --- | --- |
| ① | `e131210` | `subagent.Spec` 规格化；删除硬编码 `subagentSystemPrompt`，改为 `prompts/subagent.md`；WorkDir/Model/Thinking/Compact 接线 |
| ② | `df63c8a` | plan 执行器闸门；goal 程序侧判定与三重预算；模式片段；回投显示 verdict |
| ③ | 本提交（代码 + 测试 + 本报告） | code 模式移交子代理；`mode.go:81` 重新定义；启动日志打印真实预算 |

报告随第 ③ 个提交入库（先提交代码，再写本文件并 amend 进同一提交）。

---

## ① `Spec` 与提示词外置

### 硬编码提示词已删除

`services/ai/subagent.go` 里的 `const subagentSystemPrompt` 整段删除，
`grep subagentSystemPrompt services/ai` 为空。现在：

```go
// services/ai/subagent.go:501
func (s *Service) resolveSubagentPrompt(ctx context.Context, workDir string, prompt subagent.PromptSpec) (string, error) {
    ...
    key, ok := subagentPromptKeys[preset]      // work / code / subagent
    text, ok := s.prompts.FileText(key)        // :531
    if !ok {
        return "", fmt.Errorf("子代理提示词缺失: 预设 %q 需要文件 %s；不允许回退到内置副本", preset, s.promptPath(key))
    }
```

`PromptStore.FileText`（`promptstore.go:133`）只返回“确实从文件读到且非空”的内容；
`promptFallbacks` 里**没有** `subagent` 这一项，所以任何兜底路径都拿不到一份写死的副本。
新增 `prompts/subagent.md`（10 行）。文件缺失时 `runSubagentTask` 在**发起模型调用之前**
就返回错误，测试 `TestSubagentSystemPromptComesFromFileOnly/missing-file-fails-loudly`
断言 `calls==0`。

`prompts/code.md` 现在同时是“遗留 code 会话”和“子代理 code 预设”的提示词，文件头新增
“运行环境”一节，明确子代理没有 `qq_send_message`/`switch_mode`/`opencode_task` 等
主会话工具；既有测试要求的工具名与纪律标记全部保留。

### `Spec` 字段与兼容

`services/subagent/subagent.go`：

```go
type Spec struct {
    Task, Summary string; Mode Mode; Scope Scope; ActorID string; Timeout time.Duration; Notify bool
    Prompt   PromptSpec `json:"prompt,omitempty"`   // 预设 / 内联 / 文件 三选一
    Model    string     `json:"model,omitempty"`
    Thinking string     `json:"thinking,omitempty"` // on/off/low/medium/high
    Compact  int        `json:"compact,omitempty"`  // 0=继承, >0 阈值, <0 关闭
    WorkDir  string     `json:"workdir,omitempty"`
    TaskMode TaskMode   `json:"task_mode,omitempty"`
    Goal     Goal       `json:"goal,omitempty"`
}
```

- `PromptSpec.UnmarshalJSON` 同时接受 `"prompt":"code"`（预设名简写）与
  `{"preset":"code"|"inline":"..."|"file":"..."}` 对象；三者同时出现 → `ErrBadSpec`。
- 旧任务 JSON 没有这些字段 → 全部零值 → `NormalizeSpec` 落到 `normal` + 空 prompt
  （运行时按 `subagent` 预设）。测试 `TestSpecDecodesLegacyJSON`。
- 子代理任务目前**只存在内存**（`Manager.tasks`），没有磁盘任务表；因此“持久化兼容”
  的实际对象是未来/外部的 Spec JSON 与旧调用方，二者都由上面的零值默认覆盖。
  会话侧的旧状态是 `Session.Mode=code`，迁移方案见 ③。

### 可复用底座怎么接的

| 能力 | 接法 | 位置 |
| --- | --- | --- |
| 模型 | `WithModelOverride(ctx, req.Model)` | `subagent.go:641` |
| 思考 | `off`→`WithoutThinking`；`on`→`WithThinkingEnabled`；档位→`WithReasoningEffort` | `subagent.go:648`、`client.go:249` |
| 压缩 | `compactThreshold()` + `s.summarize`（`Compact` 的同一实现），不复制摘要提示词 | `subagent.go:383/410` |
| 工作目录 | `secureSubDir`（`os.OpenRoot` + `EvalSymlinks` 双校验） | `subagent.go:587` |
| 命令默认目录 | `ai.WorkDirFromContext` 供 `run_command`/`opencode_task` 取默认值 | `shell.go`、`acp_tool.go` |

`Thinking=on` 需要“强制开启”，原有 ctx 只有 `ctxNoThinkingKey`，新增
`ctxThinkingKey`（`client.go:249`）并在 `Complete` 里优先于配置。

### WorkDir 校验（不是 Join 完就信）

```go
// services/ai/subagent.go:587
func secureSubDir(root, requested string) (string, error) {
    // 相对路径: filepath.IsLocal
    // 绝对路径: filepath.Rel(root, abs) 必须 IsLocal
    // os.OpenRoot(root).Stat(rel) 真实存在且为目录
    // EvalSymlinks(root) / EvalSymlinks(abs) 后再 Rel 一次，拒绝符号链接逃逸
}
```

工作区未启用时，显式 `workdir` 直接报错（不按进程 cwd 猜）。相对路径以发起人工作区
为基准。`TestSubagentWorkDirRejectsEscapes` 覆盖 `../outside`、绝对越界、`sub/../..`、
不存在目录、工作区未启用；`TestSubagentWorkDirReachesToolContext` 证明校验后的目录
真的进入工具 ctx。

### 权限不高于发起人

- `Model` / `Thinking` / 内联或文件提示词：仅 `bot.master_id` 或管理员可用；普通用户
  明确报错（`subagent.go:633/641`、`spawnSubagentCallback` 提前拒绝）。测试
  `TestSubagentModelThinkingOverride`。
- `WorkDir`：根由 `workspaces.Directory(ctx)` 按 `ActorID` 的事件作用域解析，
  普通用户只能在自己的群/私聊工作区内选子目录。
- 工具白名单仍是 B13 的 8 个；子代理拿不到消息、群管、审批、再 spawn。

---

## ② `TaskMode` 三种语义

### `plan`：程序拒绝副作用，不靠提示词自觉

两层：

1. 工具集只给只读白名单 `workspace_info/list/read/rg`、`web_search`、`fetch_url`
   （`subagent.go:74`）；
2. 执行器闸门：`validateArguments` 之后、审批之前，

```go
// services/ai/executor.go:225
if subagentTaskModeFromContext(ctx) == subagent.TaskModePlan && !ToolHasNoSideEffects(t.Function.Name) {
    status = "rejected"
    return "规划模式(plan)只允许只读工具，已拒绝执行: " + t.Function.Name
}
```

`ToolHasNoSideEffects` 是**白名单**：以后新增的工具默认被视为有副作用，必须显式加入
才能被 plan 使用。测试 `TestPlanModeBlocksSideEffectTools` 里模型同时请求
`workspace_manage` 与 `workspace_read`：副作用回调执行 **0 次**，只读回调 **1 次**；
另外把 `workspace_manage` 硬塞进 ctx 工具集直接调 `executeTool`，仍被拒绝且回调 0 次。

`prompts/fragments/task-plan.md` 只解释原因（可选片段）；片段缺失时安全边界不变。

### `goal`：完成判定在程序侧

`runSubagentGoal`（`subagent.go:250`）：

- 每轮模型调用后**无条件**执行 `judgeGoal`；模型的文字、是否再调工具都不参与判定。
- `judgeGoal`（`:336`）把 `Goal.Checks` 的每条命令包装成 `run_command` 调用，
  走**同一个** `executeTool`：风险等级、主人豁免、人工审批、执行记录一条都没绕开。
- 全部命令成功 → `satisfied`；任一命令失败 → `failed`；没有可执行检查、被权限/审批
  拦下、工具不存在/panic → `undetermined`（如实说“无法判定”）。
- 预算：`max_iterations`（默认 4，硬上限 10）、`max_tokens`（默认 120000，硬上限
  400000，按本地估算的请求 token 累计）、墙钟（任务 ctx 超时）。三者先到先停；
  耗尽时 verdict 仍是 `undetermined`/`failed`，绝不改写成成功。

测试：

| 测试 | 断言 |
| --- | --- |
| `TestGoalCompletionIsJudgedByProgram` | 模型每轮只说“已完成”，第一轮检查失败 → 继续迭代；第二轮检查通过才 `satisfied`，`run_command` 执行 2 次、模型调用 ≥2 次 |
| `TestGoalWithoutChecksCannotBeDeclaredComplete` | 无检查 → `undetermined`，模型调用 0 次 |
| `TestGoalBudgetStopsWithoutModelCalls` | token 预算 1 → `undetermined` + “token 预算耗尽”，模型调用 0 次 |
| `TestGoalFailureIsReportedAsNotMet` | 检查持续失败 → `failed`，摘要以“目标未达成”开头 |

`goal_checks` 为空时 `spawn_subagent` 直接拒绝受理，避免“跑了一个永远无法完成的 goal”。

### `normal`

空 `TaskMode` 归一化为 `normal`，执行路径与 B18 之前相同（`runSubagentLoop`），
只是多了可选压缩与 WorkDir/模型覆盖；`TestSpecDecodesLegacyJSON` 锁住零值兼容。

---

## ③ code 模式移交子代理

### 迁移方案：遗留会话“继续可用但标记 deprecated”

没有自动改库、没有强制映射：

- `normalizeModeName` 仍接受 `code`，所以 `Session.Mode=code` 能正常读回；
- 这些会话继续使用 `prompts/code.md`，继续静音插话（行为逐位不变）；
- 第一次读到遗留 code 会话打一条 WARN（每个会话一次，`mode.go:80` 附近），
  提示 `/mode work` 退出；
- **新进入被拒绝**：`applyMode` 对 `code` 返回 `errCodeModeRetired`，`/mode code` 与
  `switch_mode` 都给出 `spawn_subagent` + `prompt=code` + 任务模式的迁移说明。

为什么选这个：自动映射成 work 会在一夜之间改变历史会话的提示词与静音行为（正是任务书
要求“不能直接删”的那条），而继续可用 + 明确退出路径是唯一不破坏既有语义的方案。

### `mode.go:81` 重新定义

```go
// services/ai/mode.go:109
func (s *Service) proactiveChatAllowed(groupID string) bool {
    return !legacyQuietMode(s.groupMode(groupID))
}
// :114 静音的唯一判定依据：只认历史遗留 code。
func legacyQuietMode(mode string) bool { return mode == ModeCode }
```

语义从“code 模式静音”变成“遗留 code 会话继续静音”，判定结果不变，但新入口不会
再产生静音会话。测试：

- `TestCodeModeMutesInterjection`（保留）：直接写 `Mode=code` 的会话仍关插话、不进候选；
- `TestCodeEntryRefusedWithoutMutingGroup`（新增）：`/mode code` 被拒后
  `proactiveChatAllowed=true`、插话入口仍开；随后写入遗留 `Mode=code`，必须重新静音。

---

## 安全边界逐条

1. **权限不高于发起人**：`ActorID` 贯穿 `WorkDir`（工作区根按事件作用域解析）、
   `Model`（仅主人/管理员）、`Thinking`（同上）、内联/文件提示词（同上）。子代理的
   工具白名单没有扩大。
2. **WorkDir 校验**：见 ①；`filepath.Join` 之后仍有 `IsLocal` + `os.Root.Stat` +
   `EvalSymlinks` 再核对。越界在 `spawn_subagent` 入队前就拒绝。
3. **审批不可绕过**：子代理的每次工具调用仍走 `executeTool`；goal 的验收命令也是
   `run_command` 工具调用，因此非主人的高风险命令会进入既有审批流程。plan 直接拒绝，
   连审批都不发起。
4. **预算**：嵌套仍默认关闭（`MaxDepth=0`）。`main.go:138` 现在打印调度器真实值：

   ```text
   [subagent] 内部子代理已启用 (同会话并发 %d, 构建类全局 %d, 队列 %d, 默认超时 %s, 嵌套 %s, goal 轮次上限 %d, goal token 预算 %d)
   ```

   嵌套关闭时同时在跑的模型循环上限 = 每作用域 `MaxPerSession` × 作用域数；构建类全局
   `MaxBuildGlobal` 串行。以后把 `MaxDepth` 放到 1 时，每个在跑任务还能再起一个任务，
   真实上限翻倍——`subagent.Limits` 的注释写明了这个前提，本期没有放开。
5. **B14 覆盖子代理**：证据链如下。
   - `SetUsageStore` 把 recorder 挂到 `s.client.usage`（`usage.go`）；
   - 每次 `Client.Complete` 的 defer 都提交 `usageEvent`（`client.go`）；
   - 子代理在 `runSubagentTask:134` 用 `usageScope(ctx)` 取发起人当前会话，并写入
     `core.WithUsageSession` + `WithSessionMode`，随后所有模型调用都带这个 ctx；
   - 既有测试 `TestUsageVisionAndSubagentShareRecorder` 断言子代理调用产生独立样本；
   - 新增 `TestSubagentUsageCarriesSessionAndModelOverride` 断言子代理样本的
     `SessionID` = 发起人会话、`Model` = 本次覆盖模型、`Mode` = work。
6. **定时任务/钩子**：定时任务当前只发预设文本，不调用模型，因此不产生 usage；
   本期不实现钩子与定时触发子代理，接口设计见下节。

---

## B19 接口设计（本期不实现）

### 事件点

```text
主会话：before_model / after_model / after_tool / turn_end
子代理：queued / started / round_end / finished / delivered
```

事件只携带元数据（task_id、depth、task_mode、actor、耗时、token 估算、verdict），
**不携带对话正文**；需要正文的钩子必须显式声明 `NeedsContent`，由注册者承担隐私责任。

### 注册方式

```go
type Hook interface {
    Name() string
    Events() []Event
    OnEvent(ctx context.Context, ev Event) error
}
// subagent.Manager.RegisterHook(hook) / ai.Service.RegisterSessionHook(hook)
```

钩子只能注册一次，进程启动时装配；不允许在任务运行中动态注册（防止自我修改）。
注册者必须是主人/管理员；普通用户不能注册钩子。

### 持久化位置

- `data/hooks.json`：`{id, owner, events, kind, spec, enabled}`，与 providers 同级，
  原子替换写；只存配置，不存执行结果。
- 执行记录复用 `session.agent_steps` 之外的新表 `hook_runs`（或 JSONL），保留
  `hook_id/task_id/event/fired_at/result`，用于防环与审计。

### 防环与深度控制

- 每个任务带 `Origin`（`user` / `hook:<id>` / `sched:<id>`）；钩子不能再触发“产生该
  钩子事件”的同一任务（按 `(hook_id, task_id)` 去重）。
- `Manager.Spawn` 新增 `hookDepth`：钩子里 spawn 的子代理默认 **禁止再注册钩子**；
  嵌套仍受 `MaxDepth` 约束，且 `task.depth + hookDepth` 一起算。
- 每钩子限速（如每分钟 1 次）+ 全局预算共用 `Limits`；超限记日志并跳过，不排队堆积。

### 审批边界

- 钩子本身不能直接调用工具；只能（a）返回文本/通知，或（b）入队一个子代理任务。
  （b）仍使用钩子所有者的 `ActorID`，因此 `executeTool` 的审批/白名单/风险判断照旧。
- 定时触发同理：任务存 `Owner`，触发时构造 `ActorID=Owner` 的 ctx。异步场景下人工
  审批无人应答，所以定时任务默认只能使用“只读工具或预设文本”；要执行高风险操作，
  必须由主人预先加入 allow 白名单，或在触发时先发一条审批消息、等回复后再执行
  （两条路都要单独设计，本期不选）。

### 定时触发子代理

- `sched.Task` 增加可选 `SpecJSON`（复用 `subagent.Spec`，旧行零值=纯文本）；
- 调度器走与 `spawn_subagent` **相同**的 `Spawn` 路径（不复制第二份入队/预算逻辑）；
- usage：触发时把 `Owner` 的当前会话 id 写进 ctx（没有会话则记 `session_id=0`，
  与 B14 的未知口径一致），确保进表；
- 错过触发（进程停机）：只执行最近一次，跳过错过的历史时刻，记一行日志。

---

## 验收命令输出

环境（只作用于验收进程）：

```cmd
set GOPROXY=https://goproxy.cn,direct
```

### build / vet

```text
$ cmd /v:on /c "go build ./... & echo BUILD_EXIT=!ERRORLEVEL! & go vet ./... & echo VET_EXIT=!ERRORLEVEL!"
BUILD_EXIT=0
VET_EXIT=0
```

### `go test ./... -count=1` 连续三次

```text
$ cmd /v:on /c "go test ./... -count=1 > .local-B18\run1.log 2>&1 & echo RUN1_EXIT=!ERRORLEVEL!"
RUN1_EXIT=0
$ cmd /v:on /c "go test ./... -count=1 > .local-B18\run2.log 2>&1 & echo RUN2_EXIT=!ERRORLEVEL!"
RUN2_EXIT=0
$ cmd /v:on /c "go test ./... -count=1 > .local-B18\run3.log 2>&1 & echo RUN3_EXIT=!ERRORLEVEL!"
RUN3_EXIT=0
```

三次均为 26 个包 `ok`；`findstr /c:"FAIL" /c:"SKIP" run1.log run2.log run3.log` 无输出。
`services/ai` 用时：

```text
run1: ok  gobot/services/ai  50.902s
run2: ok  gobot/services/ai  45.865s
run3: ok  gobot/services/ai  55.064s
```

### 定向测试（原文 PASS 行）

```text
--- PASS: TestSubagentSystemPromptComesFromFileOnly (0.19s)
    --- PASS: TestSubagentSystemPromptComesFromFileOnly/from-file
    --- PASS: TestSubagentSystemPromptComesFromFileOnly/preset-code
    --- PASS: TestSubagentSystemPromptComesFromFileOnly/missing-file-fails-loudly
--- PASS: TestPlanModeBlocksSideEffectTools (0.07s)
--- PASS: TestGoalCompletionIsJudgedByProgram (0.15s)
--- PASS: TestGoalWithoutChecksCannotBeDeclaredComplete (0.06s)
--- PASS: TestGoalBudgetStopsWithoutModelCalls (0.07s)
--- PASS: TestGoalFailureIsReportedAsNotMet (0.15s)
--- PASS: TestSubagentWorkDirRejectsEscapes (0.07s)
--- PASS: TestSubagentWorkDirReachesToolContext (0.07s)
--- PASS: TestSubagentModelThinkingOverride (0.07s)
--- PASS: TestSubagentUsageCarriesSessionAndModelOverride (0.07s)
--- PASS: TestCodeModeMutesInterjection (0.10s)
--- PASS: TestCodeEntryRefusedWithoutMutingGroup (0.07s)
--- PASS: TestPromptStoreFileTextNeverFallsBack (0.00s)
--- PASS: TestShippedSubagentPromptExists (0.00s)
--- PASS: TestPromptToolNamesAreRegistered (0.01s)
--- PASS: TestPromptPrefixStableWhenUsageChanges (0.09s)
--- PASS: TestSystemPromptOrderLockedCode (0.00s)
```

原始日志：`.local-B18/targeted-ai.log`（未入库）。

---

## 改的文件

### ① `e131210`

```text
 prompts/code.md                   |  15 +-      # 头注说明双运行环境, 保留既有工具名/纪律标记
 prompts/subagent.md               |  22 ++      # 新的子代理默认预设(文件来源)
 services/ai/acp_tool.go           |  12 +-      # opencode 默认 cwd 用校验后的 WorkDir
 services/ai/client.go             |  16 +      # WithThinkingEnabled(ctx)
 services/ai/promptstore.go        |  62 +++-    # PromptSubagent + FileText + Path, 缺失明确告警
 services/ai/promptstore_test.go   |  37 +-      # FileText 不回退 + 仓库预设存在
 services/ai/subagent.go           | 719 +++++++- # 规格解析/WorkDir/模式循环/工具白名单/回投格式
 services/ai/subagent_spec_test.go | 300 ++++++++ # 提示词来源/WorkDir/模型思考/usage
 services/ai/subagent_test.go      |  14 +-      # 测试用仓库 prompts; 工具集签名
 services/ai/toolresult.go         |  32 ++      # 工具结果前缀集中定义
 services/ai/usage_capture_test.go |   1 +      # 子代理 usage 测试使用仓库 prompts
 services/shell/shell.go           |  13 +-      # run_command 默认 cwd 用 WorkDir
 services/subagent/manager.go      |  64 +++-    # Spawn 归一化 + 新字段 + Limits
 services/subagent/spec_test.go    | 184 ++++++   # 旧 JSON/三选一/上限/Runner 透传
 services/subagent/subagent.go     | 263 +++++++  # TaskMode/Goal/PromptSpec/校验/结果 verdict
```

### ② `df63c8a`

```text
 prompts/fragments/task-goal.md        |   8 ++   # goal 模式说明(可选片段)
 prompts/fragments/task-plan.md        |  10 ++   # plan 模式说明(可选片段)
 services/ai/executor.go               |  21 +-   # plan 硬闸门 + 统一结果前缀
 services/ai/subagent_delivery.go      |  30 +-   # 回投显示 verdict, 未达成不再显示"完成"
 services/ai/subagent_taskmode_test.go | 214 ++++ # plan/goal 的程序侧断言
```

### ③ 本提交

```text
 main.go                            |  14 +-   # 启动日志打印真实预算
 prompts/work.md                    |   2 +    # 代码任务交给 spawn_subagent 的纪律
 services/ai/commands.go            |   8 +-   # /mode 列表与 code 入口迁移说明
 services/ai/mode.go                |  48 +-   # 拒绝新进入 code; legacyQuietMode; 遗留 WARN
 services/ai/mode_tool.go           |  15 +-   # switch_mode 对 code 返回迁移说明
 services/ai/mode_test.go           | 103 +-   # 迁移路径/锁定/日志断言改写(见下)
 services/ai/mode_behavior_test.go  |  39 ++   # 遗留静音 + 被拒绝不静音
```

（`docs/B18-REPORT.md` 随同一次提交入库，不计入上表。）

### 关于 `mode_test.go` 的断言改动

B18 明确改变了“主会话可以切 code”的语义，所以旧测试
`TestModeCommandQuerySwitchAndPersist` / `TestSwitchModeToolReturnsOldModeAndLogs`
不再成立。改写后**没有减少覆盖面**：

- 查询仍断言当前模式与迁移说明；
- `/mode code` 与 `switch_mode` 都断言拒绝、会话状态不变；
- 用“直接写 `Mode=code` 的遗留会话 → `/mode work` / 工具切回 work”继续断言
  旧模式返回、会话日志 `[模式切换] code → work`、锁定群拒绝。
- 没有删测试、没有 `t.Skip`、没有把精确匹配改成包含匹配。

---

## 有证据

| 项 | 证据 |
| --- | --- |
| 硬编码提示词已删、无静默回退 | `grep subagentSystemPrompt` 为空；`TestSubagentSystemPromptComesFromFileOnly` 三个子例（文件内容/预设映射/缺失报错且 0 次模型调用） |
| plan 副作用被拦 | `TestPlanModeBlocksSideEffectTools`：回调 0 次 + 执行器直接调用被拒 |
| goal 判定在程序侧、有预算 | 四个 `TestGoal*`；模型自称完成不结束任务；无检查/预算耗尽如实 undetermined |
| WorkDir 越界被拒 | `TestSubagentWorkDirRejectsEscapes` + `...ReachesToolContext` |
| 子代理调用进 usage 表 | `TestUsageVisionAndSubagentShareRecorder`（既有）+ `TestSubagentUsageCarriesSessionAndModelOverride` |
| `mode.go:81` 静音行为有测试 | `TestCodeModeMutesInterjection`（保留）+ `TestCodeEntryRefusedWithoutMutingGroup` |
| 既有前缀/提示词测试不受影响 | 全量 3 次绿；`TestPromptPrefixStableWhenUsageChanges`、`TestSystemPromptOrderLockedCode`、`TestPromptToolNamesAreRegistered` PASS |
| build/vet/3×全量测试 | 上面的命令行、退出码、26 包 ok、ai 用时 |

## 不能确认

| 项 | 为什么 |
| --- | --- |
| 真机 `model`/`thinking`/`workdir` 生效 | 本机没有 provider/QQ 环境；单测证明请求体里出现覆盖值，但“某家 provider 接受该组合”未实测 |
| `/usage` 中子代理样本的可见性 | 口径已定：进入发起人会话与 mode 桶，不单列；真实数字要你部署后看同一 `[work]` 的调用数增长 |
| goal 的验收命令在生产审批下的体验 | 非主人触发的高风险检查会进入审批；异步/群聊场景下审批超时会得到 `undetermined`。这是安全优先的取舍，未在真机验证交互 |
| provider 是否接受“system 之后追加 system 摘要” | 压缩把摘要作为第二条 system 消息；与 B16/B17 的历史后 system 注记同类风险，常见 OpenAI 兼容实现接受，但未逐家实测 |
| 嵌套放开后的真实并发 | 本期 `MaxDepth=0`，没有放开；日志只打印当前真实值 |

---

## 未完成 / 卡住

1. 真机验收（model/thinking/workdir 实跑、`/usage` 对账）由你做，本报告不代答。
2. 钩子与定时触发子代理按任务书留到 B19；上面只给接口设计。
3. `prompts/subagent.md` 现在是**必需文件**：部署时漏带会让所有子代理任务在运行期
   明确报错。这是“不许静默回退”的必然代价；启动时 `[prompt] WARN 子代理预设 subagent 缺失`
   会提前暴露。
4. 定时任务当前不调用模型；如果 B19 让它们触发子代理，必须按上面的设计把
   `Owner` 会话写进 usage ctx，否则会出现统计假账。

## 建议（不在本次范围）

- 部署后先看三行：`[prompt] WARN 子代理预设 subagent 缺失`（应为 0）、
  `[subagent] 内部子代理已启用 (...)` 的数值是否与配置一致、
  `spawn_subagent` 带 `task_mode=goal` 时回投里的 `验收:` 行。
- 如果 goal 在生产上经常 `undetermined`，优先检查验收命令是否被审批拦下，而不是
  放宽判定——判定在程序侧是这条需求的核心。
- B19 做钩子时，先把 `hook_runs` 审计表和去重键落地，再放开“钩子可 spawn”；
  否则递归与费用放大很难在真机上复现定位。

---

## 自查清单

1. **我是自己跑过全部验收命令吗？** 是。build/vet、3 次全量测试的命令行、退出码、
   26 包 ok、`services/ai` 用时、定向 PASS 行都在上面，原始日志在 `.local-B18/`。
2. **有没有任何一处输出是推测而非实测？** 没有把推测写成实测。真机行为、provider
   兼容性、`/usage` 实际可见性都放在“不能确认”。
3. **有没有改任务书范围外的文件？** 没有。改动文件全部列出；未碰
   `E:\canmao-rehearsal\`、`config.yaml`、`providers.json`、`prompts/work.md.draft`，
   未改 B7/B8/B9/B11–B17 既有语义。
4. **有没有删/弱化任何断言？** 没有。`mode_test.go` 的两条旧断言随任务书要求的
   code 语义变更而改写，覆盖面用遗留会话迁移路径补齐；其余测试只增不减，
   `prompt_prefix_test.go` 全绿。
5. **报告里的每个数字/文件名都真实存在吗？** 是。commit、文件、测试名、日志路径、
   退出码、用时都来自本机实际执行；`.local-B18/` 未入库。