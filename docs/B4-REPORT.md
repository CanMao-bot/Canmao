# B4 收尾报告：内部子代理

- 核心与三个控制面工具：`9e788a3`
- 回投与推送失败降级：`200bdd5`
- flaky 修复（本次）：`05d044f`
- 验证：`go build ./...`、`go vet ./...`、`go test ./... -count=1` 全绿，22 个包（`services/ai` 37.967s）。

## 一、队列、并发与超时参数

| 参数 | 取值 | 行为与理由 |
| --- | --- | --- |
| 队列容量 | `DefaultQueueSize = 16` | 有界切片队列。`Spawn` 在 `len(queue) >= 16` 时立即返回 `ErrQueueFull`，工具层回“子代理队列已满，请稍后再试；不要反复重试”，`stats.dropped` 加一。不阻塞调用方，也不无界增长；16 个待处理已意味着十几分钟以上积压，再大只会让结果过期。 |
| 同会话并发 | `DefaultMaxPerSession = 2` | 会话键由 `Scope.Key()` 决定：群合并 `group:<gid>`、群内独立 `group:<gid>:user:<uid>`、私聊 `private:<uid>`。两个任务足够“查资料 + 写东西”并行，又不会把同一会话的模型额度瞬间打满。 |
| 构建类全局并发 | `DefaultMaxBuildGlobal = 1` | `mode=build` 的任务跨会话全局只允许 1 个；编译/测试会吃满 CPU，串行比并行更快。这是 CPU 闸门，由 `TestBuildModeIsGloballySerial` 覆盖。 |
| 调度顺序 | FIFO + 可启动扫描 | 队列按提交顺序保存，但 `popStartableLocked` 会扫描第一个满足配额的任务。构建槽被占时，后面的 general 任务可以绕过它先跑，避免队头阻塞。 |
| 默认任务超时 | `DefaultTimeout = 15m` | 单任务硬上限（900s）；工具参数 `timeout_sec` 可按任务覆盖。启动时 `context.WithTimeout(lifetime, timeout)`，超时置 `StatusTimeout`，取消会传到 runner 与底层工具 context，不是只改状态。 |
| 取消/停机等待 | `DefaultStopTimeout = 5s` | `Cancel` 对运行中任务发 cancel 后最多等 5s 确认退出；停机时 queued 任务标记 canceled + dropped，running 任务全部 cancel，并 `taskWG.Wait()` 等在途任务真正退出。 |
| 嵌套深度 | `DefaultMaxDepth = 0`（硬上限 1） | 默认只允许主会话 spawn；子代理里再 spawn 一律 `ErrDepthLimit`，工具层明确回复“子代理不能再启动子代理”。配置最多只能放到 1。 |
| 前台等待 | 90s | `background=false` 时最多同步等 90s；超时调用 `EnableDelivery` 把 `notify` 置真并转后台，回复“已等待 90 秒仍未完成，已自动转为后台执行”，结果稍后照常回投。 |
| 工具级超时 | spawn 2m；check/cancel 15s | 这是 `executeTool` 对工具调用的超时，不是子代理任务本身的 15 分钟。 |
| 子代理循环 | `MaxIterations` 默认 8；工具调用预算 `8×8` | 轮数用尽后再给一次不带工具的收尾机会，避免把中间过程当结论。 |

## 二、工具白名单

子代理只看得到以下 8 个工具（按能力列名，不按危险词黑名单）：

| 工具 | 用途 |
| --- | --- |
| `workspace_info` | 工作区信息 |
| `workspace_list` | 列目录 |
| `workspace_read` | 读文件 |
| `workspace_manage` | 工作区内写/管理 |
| `workspace_rg` | 工作区检索 |
| `web_search` | 网页搜索 |
| `fetch_url` | 抓取网页 |
| `run_command` | 受既有白名单/审批约束的命令执行 |

明确不给子代理：

- 任何消息发送（`qq_send_message` 等常驻工具也不注入）；
- 群管理（`group_ban`、`group_kick`、`group_set_card`、`group_set_name` 等）；
- 审批、权限、删除、定时任务、跨会话历史；
- `opencode_task` 等外部进程工具；
- `browser`、`desktop_screenshot`；
- `spawn_subagent` 自身。

实现上是三层：

1. `subagentAllowedTools` 白名单 + `subagentToolSet()` 从当前注册表快照过滤，未注册的白名单工具不会凭空出现；
2. `toolSetKey` + `exactToolSetKey` 使用精确工具集，连常驻的 `qq_send_message` 也不能混进来；
3. 模型硬要调用白名单外工具时，runner 直接回“子代理不允许使用该工具: X”作为 tool 结果，不执行。

上下文隔离同样是硬约束：子代理的 messages 只有 system + 一条 user（任务 + 调用方显式提供的摘要），不携带主会话历史、记忆召回或环境注入。

## 三、回投降级的判定链

1. 任务进入终态且 `notify=true` 才回投；`StatusCanceled` 不推送。`deliver()` 由 `sync.Once` 保证只执行一次。前台任务转后台时由 `EnableDelivery` 补上 `notify`。
2. `subagentDelivery.Deliver` 生成推送文本（2000 字上限），按 1800 字分块，整体 30s 超时。
3. 群聊：若 `bot.Sender` 实现 `core.ProactiveCapability`，先调 `ProactiveAllowed(ctx, groupID)`，底层是 `GET /v2/groups/{group_id}/bot_state`，读 `allow_proactive_msg`。
   - 返回 `false`：不尝试发送，直接判失败并走降级；
   - 查询本身报错：记一条 WARN，仍尝试发送一次；发送失败同样走降级。
4. 私聊：不做 `bot_state` 判定，直接 `SendPrivateMsg`。
5. 任一分块发送失败，进入 `saveFallback`（独立 20s 超时），调用 `autonote.RecordNotice` 写记忆层。
6. 降级写入的位置：
   - scope 来自 spawn 时的 `sessionScope(ev)`：群合并 `group:<gid>`、群内独立 `group:<gid>:user:<uid>`、私聊 `private:<uid>`；
   - `Scope.Valid()` 要求真实 ID，缺失时拒绝写入，绝不产生“全局笔记”；
   - 目录为 `<files_dir>/scopes/<scopeDirName>`，`scopeDirName` = 清洗后的可读键（最多 48 字符）+ `-` + `sha256(key)` 前 6 字节的 hex；
   - 文件为 `daily/YYYY-MM-DD/<slug>-<hash3>.md`，frontmatter 带 `tags: [subagent-result]`、`scope`、`source: subagent`；
   - 写入前 `redact` 脱敏；标题最多 80 字符，正文最多 6000 字符；
   - 索引是辅助信息，写失败只记 WARN，不影响“结论已落盘”。
7. 降级也失败时，`Delivery.Error` 同时包含推送错误与降级错误，Manager 记 `push_failed ... no_fallback`；任务快照里的 `Delivery.FallbackPath` 会通过 `check_subagent` 展示。任何分支都不会静默丢结果。

对应测试：`TestPushFailureFallsBackToScopedMemory`（假 HTTP 返回 `40034105` / `40054005`）。

## 四、已知遗留与本次定性

### 4.1 那 5 秒到底花在哪（结论）

排查方式：临时在 `BeginStep` / `UpdateStep` 与 `executeTool` 前后加环境变量门控的打点（已全部撤销，产品代码零改动），用 4 个、8 个并发 `go test` 进程复现，记录 `lock_wait_ms`、`query_ms`、`insert_ms`、`update_ms`、`database/sql` 的 `pool_wait_count/pool_wait_ms`，以及纯内存假工具回调的耗时。

实测：

- 单进程基线：一次工具调用总耗时 14–29ms，其中 `BeginStep` 5–11ms，假工具回调 0–1ms。
- 4 进程并发：单次调用最慢 4.5s；个别进程不受影响（全程 <100ms），说明是偶发突发，不是所有调用一起变慢。
- 8 进程并发：复现 `--- FAIL ... (17.82s)`，`ai/7` 子用例 8.36s，触发 5s 看门狗。该次调用的分段是：
  - `BeginStep`: `lock_wait_ms=0`、`query_ms=0`、`insert_ms=3982`；
  - `UpdateStep`: `lock_wait_ms=0`、`update_ms=1869`；
  - `callback_entry_ms=5853`，而假工具回调 `elapsed_ms=0`；
  - `pool_wait_count=0`、`pool_wait_ms=0`、`in_use=0`、`open=1`。
- 同期系统采样：编译/链接阶段 CPU 100%，之后 0–23%；磁盘队列长度 4–20。4/8 个测试进程各自用 `t.TempDir()` 的独立数据库，不存在跨进程共享同一个 DB 文件。

**结论：这 5 秒花在 session 步骤记录的同步 SQLite 提交（fsync）上，不是同进程内的锁竞争，也不是 CPU 被抢。** 依据是 `lock_wait_ms` 与连接池等待都为 0，时间全部落在 `db.Exec` 内部；而纯内存回调始终 0–1ms。测试进程内也没有 `t.Parallel`，工具调用是单 goroutine 串行发起的，所以进程内锁本来就不可能产生 5s 等待。

### 4.2 仍然存在的真瓶颈（未改，等决定）

`store/session.Store` 的写路径确实有一把进程级串行锁：

- `Store.mu sync.Mutex` 覆盖 `BeginRun`、`BeginStep`、`UpdateStep`、`Steps`、`FinishRun` 等所有会话读写；
- `session.New` 里还有 `db.SetMaxOpenConns(1)`，同一时刻只有一个 SQLite 连接；
- `executeTool` 在带 run 的情况下，一次调用至少做 2–3 次同步提交：`BeginStep`（SELECT + INSERT）、`update("executing")`（UPDATE）、结束时 `UpdateStep`（UPDATE）。工具回调本身在锁外执行，但调用的开始/结束登记都在锁内，且 `executeTool` 必须等登记完成才返回。

影响面：同一进程内多个会话并发时，工具回调可以并行，但所有步骤登记会串行化在一把 mutex + 一个连接上，每次登记都是一次 fsync。空闲时单次调用约 15–30ms，折算下来一个进程的工具调用吞吐只有几十次/秒；磁盘一忙，单次登记会到秒级，端到端调用延迟被整体拖长。这不是逻辑正确性 bug，是单进程吞吐/尾延迟的上限。

按约定先只报告、不改产品代码。可选的后续方向（未实施）：SQLite 开 WAL + `synchronous=NORMAL`；步骤记录批量/异步落盘；steps 独立库；或把登记移出工具调用的关键路径。等确认后再动。

### 4.3 5s 硬墙的处理与验收

测试侧的固定 5s 已改成基线派生（只改 `services/ai/owner_exemption_test.go`）：

- 每次调用独立等待完成 channel，不再用共享 context 包住 24 次调用；
- 软上限 = max(5s, 20 × 当前基线)，基线是 5 次 `BeginStep+UpdateStep` 往返的中位数；
- 20 倍的依据：一次 `executeTool` 最多 3 次这种提交，20 倍足够覆盖参数校验、记录等固定开销；
- 5s 下限保留，空闲机器上真正的死锁仍能快速暴露；
- 超过软上限只打 `[soft-limit]` 告警并继续等待；硬上限 = 4 × 软上限才判定卡死。4 倍的依据是实测 fsync 抖动峰值 5.85s，仅为 5s 的 1.17 倍，留一次磁盘突发的余量，同时仍给真挂死一个有界失败时间。

并发验收（本机，SATA SSD）：

- 4 进程 × 5 轮：0 失败；其中一轮出现 2 次软上限告警，均自行完成。
- 8 进程 × 3 轮：0 失败；每轮 3–5 次软上限告警，均未到硬上限。
- 单进程常规运行：2.53s 通过。

提交 `05d044f` 只包含 `services/ai/owner_exemption_test.go` 一个文件；工作树里用户的 `AGENTS.md`、`ci.yml`、`TASK-*.md`、其他 `docs/*-REPORT.md` 均未被卷入。