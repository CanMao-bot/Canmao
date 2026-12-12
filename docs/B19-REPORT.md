# B19 报告：完成钩子（持久化 + 注入父会话并跑一轮）+ 定时触发子代理

## 做了什么

1. **钩子语义**
   - 新增 `store/hooks`（SQLite + WAL + `SetMaxOpenConns(1)`），去重键 `(task_id,event)` 是
     `hook_events.dedup_key` 的 UNIQUE 列，不是内存 map。
   - 新增 `services/hooks`：同一父会话在合并窗口内的事件合成一轮；每会话/全局每小时上限、
     待处理队列上限、单轮超时；超限/父会话失效/群解散/stale 全部落库为 `dropped` 并计数。
   - 子代理通过 `subagent.HookTarget` 绑定父会话；`Spawn` 拒绝 `callerDepth > 0` 时设置钩子
     （`ErrHookScope`），`TaskCompleted` 再拒绝 depth>1；hooks 侧用会话作用域校验目标。
   - 注入 + 跑一轮复用 `session.BeginRun` / `buildReplyMessages` / `runAgent` /
     `FinishRun`，没有另造对话循环。`BeginRun` 的 `hook:<batch_id>` 请求键保证崩溃/重试不会
     二次注入。
   - `RunHookTurn` 标注 `aux:hook`；未 `announce` 的群即使模型想调 `qq_send_message`，工具集
     在程序侧被过滤，最终回复也不投递；进度播报同时静默。

2. **持久化与重启补偿**
   - 表字段含 `id, parent_session, task_id, event, status, created_at, fired_at, attempts,
     payload_ref, dedup_key, batch_id, next_at, last_error` 等。
   - 迁移幂等（重复打开同一文件不报错）；`Recover` 把崩溃遗留的 `firing` 批次恢复为
     `pending` 并保留原 `batch_id`，超过 `MaxAttempts` 则 `failed`。
   - 重启三态：`pending` 且父会话有效 → 补跑一次；`waiting` 且新鲜 → 保留等待；
     `pending/waiting` 但父会话已删/群已散/stale → `dropped` 并打一行日志。
   - 终态行有 `MaxRows` 上限清理，活跃行不被保留策略删除。

3. **sched agent + 群娱入口**
   - `store/sched` 增加 `kind`（默认 `message`）及 agent 规格列（`session_id, actor_id,
     prompt, model, workdir, task_mode, agent_mode, announce, timeout_sec`），启动时按列补齐，
     旧任务行为不变。
   - `Scheduler.execute` 按 `kind` 分支：`message` 保持原发送逻辑；`agent` 只调用
     `AgentRunner.SpawnScheduledAgent` 并发起后立即返回，结果走钩子。删掉了硬编码 30 秒
     发送上下文与 `_ = ctx`。
   - `ai.SpawnScheduledAgent` 从持久化任务解析父会话，校验作用域/父会话存在，群任务必须
     `groupAIEnabled`；模型覆盖走 `levelOf`（authority），窗口解析走既有
     `ContextWindowFor → resolveWindow`；子代理标注 `aux:sched`，`Notify=false` 避免与 B13 重复推送。
   - `community.AgentTasks` 是群娱注册入口：受 `groupAIEnabled` 约束、每群/全局 24h 上限、
     只写调用方显式给出的任务文本，不读取他人私聊；`management.go:38` 的文案改为
     `群娱服务已运行（基础功能不使用模型；配置了群娱 AI 任务时才调用）`。
   - 钩子/定时子代理都走同一个 `executeTool`，高风险工具仍进入 `executor.go` 审批；有测试用
     非主人发起、模型调用高风险工具，确认回调未执行且出现审批消息。

## 验收命令输出

### 构建

```text
$ go build ./...
exit=0
（无输出）
```

### Vet

```text
$ go vet ./...
exit=0
（无输出）
```

### 全仓测试连跑 3 次

```text
$ go test ./... -count=1

RUN 1
ok  	gobot/services/ai	45.423s
ok  	gobot/services/hooks	1.176s
ok  	gobot/store/hooks	0.745s
ok  	gobot/services/sched	0.385s
ok  	gobot/store/sched	0.227s
ok  	gobot/tools/testpolicy	0.101s
... 其余包全部 ok，无 FAIL

RUN 2
ok  	gobot/services/ai	63.565s
ok  	gobot/services/hooks	4.554s
ok  	gobot/store/hooks	8.901s
ok  	gobot/services/sched	3.860s
ok  	gobot/store/sched	8.360s
ok  	gobot/tools/testpolicy	0.115s
... 其余包全部 ok，无 FAIL

RUN 3
ok  	gobot/services/ai	53.109s
ok  	gobot/services/hooks	1.225s
ok  	gobot/store/hooks	0.754s
ok  	gobot/services/sched	0.367s
ok  	gobot/store/sched	0.209s
ok  	gobot/tools/testpolicy	0.118s
... 其余包全部 ok，无 FAIL
```

## 有证据

- `TestTenCompletionsMergeIntoOneRound`：10 个任务同时完成只跑 1 轮，`merged=10`。
- `TestHourlyLimitDropsAndCounts`：每会话每小时 1 轮，超限事件落库 `dropped`，计数可查。
- `TestRestartCompensationThreeStates`：pending 有效 → 补跑；waiting 新鲜 → 保留；
  pending 父会话无效 → 丢弃。
- `TestOpenIsIdempotentAndDedupIsOnDisk` / `TestConcurrentDuplicateEnqueueKeepsOneRow`：
  同一 `(task_id,event)` 跨连接、并发都只有 1 行。
- `TestRecoverResetsCrashedFiringBatchAndKeepsSameBatchID`：崩溃遗留批次恢复后仍用同一
  `batch_id`，不会换键重复注入。
- `TestHookTurnRunsButStaysSilentInUnannouncedGroup`：未 announce 的群跑完一轮但发送通道为空，
  且 usage 出现 `aux:hook`。
- `TestHookTurnAnnounceSendsToGroup`：announce=true 才投递。
- `TestHookTurnCannotSpeakThroughQQToolWhenUnannounced`：模型硬调 `qq_send_message` 也发不出去。
- `TestHookTurnHighRiskToolStillNeedsApproval`：非主人 + 高风险工具 → 出现“安全审核”消息，
  工具回调未执行。
- `TestScheduledSubagentUsesAuxSchedCategory`：定时派生子代理 usage 记为 `aux:sched`。
- `TestScheduledAgentRefusesGroupWithAIOff`：群 AI 关闭时拒绝触发。
- `TestLegacyTasksGetMessageKindAndAgentColumns`：旧任务默认 `kind=message`，agent 字段往返完整。
- `TestAgentKindSpawnsWithoutSendingOrWaiting`：agent 任务只调用 runner，不把正文当消息发送。
- `TestCommunityAgentTaskRefusedWhenGroupAIOff` / `TestCommunityAgentTaskFrequencyLimit`：
  群 AI 关闭拒绝注册；超过每群每日上限拒绝。
- `TestCommunityAgentTaskDoesNotCollectPrivateChat`：他人私聊内容不会进入任务文本。
- `TestCommunityStatusLineIsTruthful`：状态文案不再含“无需AI模型”。

## 不能确认

- **真机未验**：注册群娱定时任务 → 到点触发子代理 → 钩子回父会话并跑一轮，需要主人在真实
  QQ 环境执行；本报告不写“已验证生效”。
- **群解散检测**：生产 `GroupAlive` 用 `core.GroupInfoGetter.GetGroupInfo`；错误按
  `DropOnGroupError=true` 丢弃。无法区分“群解散”和“平台/网络故障”，可能造成一次误丢。
- **全局并发**：群娱入口有每群/全局每日上限，子代理本身有队列 16、同会话并发 2、构建类全局 1；
  没有为“普通 general 定时任务”新增独立的全局并发阈值，超出部分靠队列与每日上限约束。
- **waiting 三态的生产来源**：`waiting` 状态、保留/丢弃规则已写死并有测试；但当前生产完成路径
  只在任务终态写 `pending`，而子代理队列本身不跨重启。重启后“仍在跑”的任务不会以 `waiting`
  形式出现（进程内任务已丢失），这一分支目前由 store/service 能力覆盖，等未来有持久化任务
  注册表时可直接使用。
- **钩子轮次的完成语义**：为保证 `(task_id,event)` 不重复触发，采用 at-most-once 注入；若模型轮次
  中途失败，重启后不会再注入第二次，只保留失败日志。这与“恰好一次完成”不同，但与“不得触发两次”
  的硬要求一致。

## 改的文件

- `store/hooks/hooks.go`（新增）：钩子 outbox、UNIQUE 去重、批次声明、恢复、保留上限。
- `services/hooks/service.go`（新增）：合并窗口、小时/队列上限、重试与丢弃、日志。
- `services/hooks/service_test.go`（新增）：合并、去重、限流、三态补偿、群解散。
- `store/hooks/hooks_test.go`（新增）：迁移幂等、跨连接去重、队列上限、恢复、清理。
- `services/subagent/subagent.go`：`HookTarget`、`UsageCategory`、`ErrHookScope`。
- `services/subagent/manager.go`：`CompletionSink`、顶层钩子校验、完成事件。
- `services/subagent/hook_test.go`（新增）：子代理自设钩子被拒、完成事件只带父会话。
- `services/ai/hook_turn.go`（新增）：钩子轮次注入 + 跑一轮 + 静默/工具过滤。
- `services/ai/hook_turn_test.go`（新增）：静默、announce、工具拦截、审批、`aux:hook`。
- `services/ai/sched_agent.go`（新增）：sched → subagent，`aux:sched`，父会话绑定。
- `services/ai/sched_agent_test.go`（新增）：`aux:sched`、群 AI 关闭拒绝。
- `services/ai/subagent.go`：子代理类别覆盖、群 AI 关闭拒绝。
- `services/ai/executor.go` / `services/ai/progress.go` / `services/ai/service.go`：精确工具集在
  收尾轮仍生效、钩子轮次不播报。
- `store/sched/sched.go`：`kind` 与 agent 规格列、旧库补列。
- `store/sched/sched_test.go`（新增）：旧任务默认 message、agent 字段往返。
- `services/sched/sched.go`：`message|agent` 分支、发起后立即返回、日志去正文。
- `services/sched/sched_test.go`：保留原 once/repeat 测试，新增 agent 分支测试。
- `services/community/agent_tasks.go`（新增）：群娱注册入口、群 AI 开关、频率上限、隐私边界。
- `services/community/agent_tasks_test.go`（新增）：开关、上限、隐私、状态文案。
- `services/community/management.go` / `service.go`：真实状态文案与注入点。
- `main.go`：hooks store/service、validator、sched agent runner、群娱入口装配。

## 未完成 / 卡住

- 真机链路（注册 → 触发 → 钩子回父会话 → `/usage` 类别）未做，需主人执行。
- 群解散的真实平台错误码未采集；当前按 `GetGroupInfo` 错误丢弃。

## 建议（不在本次范围内）

- 若要“恰好一次完成”，需要把父会话轮次的执行结果也纳入钩子批次状态，或在 session 层支持
  可回滚的注入；当前选择 at-most-once 注入。
- 若群娱定时任务量级变大，建议给普通 general 任务增加独立全局并发信号量，而不是只依赖子代理队列。

## 自检清单

1. 我是否自己跑过全部验收命令？**是**（build、vet、`go test ./... -count=1` ×3）。
2. 有没有任何一处输出是我推测而非实测的？**否**；真机部分明确写“不能确认”。
3. 有没有改任务书范围外的文件？**没有**；只在 B19 范围内新增/修改。
4. 有没有删/弱化任何断言？**否**；`services/sched/sched_test.go` 原有 once/repeat 测试保留。
5. 报告里出现的每个数字/文件名是否都真实存在？**是**。

## Commit

- `0c0e3fe` feat(hooks): 子代理完成注入父会话并跑一轮
- `d4d9e60` test(hooks): 落库幂等、重启补偿与风暴上限
- 第三个 commit：sched agent 类型 + 群娱入口 + 本报告
