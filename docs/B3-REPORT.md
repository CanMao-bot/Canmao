# B3 自动笔记报告

- 日期：2026-12-08
- 作用域隔离提交：`72db862 feat(memory): 笔记按作用域物理隔离并支持 scope 过滤`
- 范围：后台自动笔记管线 + 作用域隔离收尾；未改 B2/B2fix 既有语义，未改 `config.yaml`，未 push。

## 1. 管线与队列参数

**触发路径**

- 自动：主回复发送完成后，`scheduleAutoNote` 只读取一次会话快照并调用 `Observe` 做一次非阻塞入队；模型调用全部发生在 autonote 的独立 worker，主回复链路不等待。
- 人工：`/笔记`（`/note`）走 `DistillNow`，同步等结果并回复，但和自动路径共用同一个 `Process`（同一套水位、跳过判据、重试与写文件逻辑）。

**队列**

- 容量：`DefaultQueueSize = 16`（有界 channel）。
- 满时策略：**丢最旧**，记 `WARN queue_full dropped_oldest`；极端情况下丢完仍满（并发投递），再**丢新任务**并记 `WARN queue_full dropped_new`。投递方永不阻塞，队列不会无界增长。
- 单 worker 串行消费；单任务硬上限 `JobTimeout = 90s`；模型/解析失败重试 `Retries = 2`，即最多 3 次尝试。
- 输入预算：最多 200 条消息 / 12000 runes，从最新往回取；正文落盘上限 6000 runes。

**水位与去重**

- 每个 `scope#session` 一个水位，持久化在 `<data.dir>/note-watermarks.json`（临时文件 + rename 原子落盘）。
- 水位推进到“已处理到的消息下标 + 该消息指纹”；重启后从水位续跑，同一段对话不会重复蒸馏。
- 历史被压缩/改写导致水位对不上时，重新对齐到当前末尾并记 `history_compacted`，宁可少记一段也不重复产出；同 scope、同一天、同 `source_digest` 的笔记视为重复。

**停机**

- 收到 lifetime 取消或显式 `Stop` 后：停止接收新任务 → `drain` 队列中尚未开始的任务（记 `WARN shutdown dropped_queued`，水位未推进，下次运行会重新发现）→ 等待在途任务退出。
- 生产进程的等待预算是 `main.go` 的 35s（`bot.Wait`），单任务本身受 90s `JobTimeout` 约束。
- `Config.StopTimeout` 默认 5s，当前仅供显式 `Stop(ctx)` 的调用方约定；生产路径实际由上述 35s 全局预算兜底（见“已知遗留”）。

**成本**

- 蒸馏模型走 `memory.auto_model` 覆盖；显式清空 `reasoning_effort` 并关闭 thinking，不继承主对话的大模型高推理档。
- 失败重试有上限；重试耗尽后推进水位并放弃该段，避免同一条消息反复烧额度。

## 2. “值不值得记”的判据

第一道是确定性规则（只看用户发言，助手回复天然很长，不参与判断），在调用模型之前执行：

1. `no_user_messages`：待处理片段里没有用户消息。
2. `too_short`：去掉 CQ 码、发送者标记、表情、空白与标点后，用户侧有效字符少于 12 个。
3. `chit_chat`：用户侧每一行都属于确认/寒暄词表（好、收到、谢谢、在吗、ok、哈哈等）。
4. `no_new_facts`：按“拉丁词（长度≥2）+ 中文二元组”估计，不同词项少于 4 个。

其它会跳过、不写笔记的情况：

- `no_new_messages`：水位之后没有新消息。
- `below_interval`：自动路径下用户轮次不足 `auto_interval`（默认 5）；人工 `/笔记` 不受此限。
- `history_compacted`：历史被压缩/改写，水位无法安全定位。
- `duplicate`：同 scope、同一天、同内容摘要已写过。
- `model_skip:<原因>`：模型判断没有新增事实（第二道闸门）。
- 空/非法作用域：自动路径直接不入队，人工路径直接报错，绝不退化成全局检索。
- 队列满：按第 1 节策略丢弃任务；丢弃不推进水位，内容不会因此被标记为“已处理”。

凭据处理：送模型前和写文件前各做一次 `redact`，覆盖私钥块、`client_secret/token/api_key/password/密码/密钥` 等键值、常见 `sk-*`/GitHub token、手机号；提示词也要求只写“位置”不写“值”。

## 3. 作用域隔离：实现与边界

**标识**

- 群 + `session_mode=merged`（默认）：`group:<群ID>`
- 群 + `session_mode=separate`：`group:<群ID>:user:<用户ID>`
- 私聊：`private:<用户ID>`

**物理隔离**

- `fsFor(scopeKey)` 为每个 scope 创建独立 memfile 根：`<files_dir>/scopes/<可读前缀>-<sha256 前 6 字节>`。
- 每个根有自己的 `daily/`、`index/`、`MEMORY.md` 和独立检索索引；群 A、群 B、私聊的笔记在文件系统层面就不在同一个目录树里。
- 根目录的 `walkNotes` 显式跳过一级 `scopes` 目录，所以对 `<files_dir>` 的根检索（legacy/全局记忆）不会把各 scope 的笔记当普通笔记扫进来。

**逻辑隔离（第二层）**

- 笔记与日索引的 frontmatter 都写入 `scope:`；`memfile.Filter.Scopes` 做精确匹配。
- `autonote.Service.Search` 先校验 scope 非空，再在对应 scope 根上带 `Scopes` 过滤检索；空 scope 直接拒绝。

**边界与 `session_mode` 变化**

- 作用域 key 由 `session_mode` 和群/用户标识决定。`merged ↔ separate` 切换后 key 变化，系统会创建新目录；**旧 scope 目录不迁移、不删除、也不会再被新 key 检索读到**。旧目录保留在磁盘上，只能人工审计/清理。
- 群 ID、用户 ID 或机器人账号变化同理：旧目录成为孤儿，没有自动迁移或 GC。
- 引入 scopes 之前的 legacy 根笔记不会被迁移进 scope，也不会被 scoped 检索读到；根检索仍可读它们。这是刻意的：不猜测旧笔记属于哪个群/私聊。
- `project` 仍是“主题分组”，不是可见范围；可见范围只由 `scope` 决定。

**本次测试方向确认**

- `store/memfile/scope_test.go:TestScopesDirectoryInvisibleToRootSearch` 断言的是 **根 → scopes** 方向：根目录 `List` 与根检索都不能出现 `scopes/` 下的路径。
- 该测试没有覆盖反方向。已在 `services/autonote/scope_test.go:TestScopedSearchCannotSeeLegacyRootNotes` 补上 **scopes → legacy 根**：在 `<root>/daily/...` 写入 legacy 笔记，断言 group scope 的检索读不到它；同时断言根检索能看到 legacy，但看不到 `scopes/`。

## 4. 已知遗留

- `Config.StopTimeout`（默认 5s）目前没有被生产停机路径消费；进程退出实际由 `main.go` 的 35s `bot.Wait` 预算兜底。若要让服务自身精确控制停机等待，需要在装配处显式调用 `Stop(ctx)` 或把该值接入生命周期。
- `session_mode` 切换、群/用户标识变化后旧 scope 目录不迁移、不清理；长期运行会积累孤儿目录，需要运维侧定期审计。
- legacy 根笔记没有一次性迁移工具；要纳入 scoped 检索只能人工移动并补 `scope` frontmatter。
- 每个 scope 一套独立索引：群/私聊数量大时会有很多小索引，内存与磁盘开销随作用域数增长，且没有跨 scope 的管理检索（这是隔离的代价）。
- 密钥脱敏是“正则 + 提示词”双层，不是语义级 DLP；测试覆盖常见密钥/token/私钥/手机号格式，但全新格式仍可能漏过。
- 重试耗尽会推进水位并放弃该段（防止反复烧额度），这段内容不会被再次蒸馏；队列满丢弃的任务同样依赖后续会话/重启重新发现。
- 全量 `go test ./...` 偶发一次与本改动无关的 `services/ai` owner 工具超时用例失败（单独复跑通过），最终验收以三条命令的实际输出为准。