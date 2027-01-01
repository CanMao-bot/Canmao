# B7 报告：补事务（正确性任务）

## 0. 结论先行

四项全部落地，分三个 commit：

| commit | 内容 |
|---|---|
| `7b79da3` | `migrateLegacy` 整段进 `BEGIN IMMEDIATE` 事务；崩溃可回滚、可恢复、幂等；子进程崩溃实测 |
| `2f4b4f3` | `createLocked` / `create` / `GetCurrent` / `Switch` 事务化；事务体混用 `s.db` 的静态检查；双 Store 并发用例 |
| `c4284c0` | `Append` 改为 `revision` CAS + 有上限重试 |

全量 `go test ./... -count=1`：**23 个包全部 `ok`**，无 `FAIL`、无 `t.Skip`。
新增的并发/崩溃用例单独 `-count=5` 重复五轮无抖动。

三条验收线对应的证据：

- **崩溃恢复有实测证据**：见 §1.2，子进程在迁移中途 `os.Exit(23)`，重启后旧表结构、旧数据都在；
  不是"应该能回滚"。
- **跨进程并发有真测试**：见 §4，两个独立 `Store`（两个独立连接池）打开同一个 `session.db`
  并发 `GetCurrent`，5 轮 × 8 并发，断言单会话、单指针、零孤儿。
- **事务里混用连接有机器拦截**：见 §3.3，`TestTransactionBodiesDoNotUseStoreDB` 用 AST
  扫描，事务函数体内出现 `s.db` 直接红。

---

## 1. `migrateLegacy`：整段事务 + 崩溃恢复

### 1.1 事务边界

`migrateLegacy()` 现在只做两件事：

1. 事务外做一次只读结构探测（`legacyMigrationNeeded`）；
2. 需要迁移时，把**全部**动作交给 `withImmediateTx`：

```
BEGIN IMMEDIATE
  PRAGMA table_info(sessions)          -- 事务内复核
  PRAGMA table_info(sessions_legacy)
  ALTER TABLE sessions RENAME TO sessions_legacy   -- 仅旧结构时
  SELECT key,messages,updated_at FROM sessions_legacy
  CREATE TABLE IF NOT EXISTS sessions         -- 用当前最终结构（TEXT 标识列）
  CREATE TABLE IF NOT EXISTS session_state
  循环：按 (scope,group_id,user_id,messages) 查重 → INSERT → 补当前指针
  DROP TABLE sessions_legacy
COMMIT
```

关键点：

- DDL 与 DML 在同一个事务里，**要么全成、要么全回滚**；
- 事务体内所有语句走 `tx`（`txConn`），没有一处回落到 `s.db`；静态检查会拦；
- 新表直接用当前最终结构（`sessionTables["sessions"]`，`group_id`/`user_id` 为 TEXT），
  所以迁移完不会再触发后面的 `schema.Rebuild`，少一次整表重建；
- `session_state` 在同一事务内建表，解决"库里只有旧 `sessions`、没有 `session_state`"时
  写指针必然失败的问题。

### 1.2 DDL 在 SQLite 事务里能不能回滚：实测结论

**能。实测结果与方案预期一致。**

测试构造（`TestMigrateLegacyCrashRecovery`）：

1. 造一个旧库：`sessions(key TEXT PRIMARY KEY, messages TEXT, updated_at INTEGER)`，3 行；
2. 父进程重新执行测试二进制，子进程设置中断钩子，迁移处理到**第 2 行之后**调用 `os.Exit(23)`
   ——不执行任何 `defer`、不回滚、不关连接，等价于 `kill -9`；
3. 父进程确认子进程退出码为 23；
4. 用独立 `sql.Open` 打开崩溃后的库，读 `PRAGMA table_info`。

实测输出：

```
崩溃后原始状态: sessions 列=[key messages updated_at], sessions_legacy 存在=false
[session] 已迁移 3 条旧会话记录
```

解释：

- `sessions` 仍是**旧结构**（`key/messages/updated_at`），说明 `ALTER TABLE ... RENAME`
  被完整回滚；
- `sessions_legacy` **不存在**，说明 RENAME 没有留下半截；
- 重新 `New(dir)` 后 3 条旧会话全部迁移成功，消息内容逐条比对正确；
- 再启动一次仍是 3 条，不重复插入（幂等）。

环境：Windows 10 + 单块 SSD，`modernc.org/sqlite v1.56.0`，WAL 模式，`synchronous=FULL`。
结论限定在这个组合内；SQLite 文档本身声明 DDL 是事务性的，本次实测与之相符。

### 1.3 "下次启动判定条件未必还能命中"怎么闭环

旧判定只看 `sessions` 有没有 `scope` 列。一旦崩在 RENAME 之后，`sessions` 消失、
数据只剩在 `sessions_legacy`，旧判定会直接返回"无需迁移"，随后 `CREATE TABLE IF NOT EXISTS`
建一张空表，旧数据永远留在 `sessions_legacy` 里——不报错，但等于丢数据。

现在的判定：

- `sessions_legacy` 存在 → **一定**进入迁移/恢复流程，不论 `sessions` 是什么状态；
- 事务内再复核一次结构，防止事务外探测与事务开始之间被别的进程改动；
- 对"旧代码无事务崩溃"留下的**新旧两表并存、新表只复制了一部分**状态：
  逐行按 `(scope,group,user,messages)` 查重，缺的补、已有的不重复插；
- 当前指针用 `ON CONFLICT ... DO NOTHING`，只在没有指针时补，
  **不会**把用户后来切换过的当前会话覆盖回旧值；
- `sessions` 与 `sessions_legacy` 同时都是旧结构时直接报错停下，不猜哪份新。

`TestMigrateLegacyRecoversFromHalfMigratedDatabase` 专门造了"legacy 全量 + 新表 1 行"
的状态，验证最终 3 行、无重复、legacy 被删除。

---

## 2. `createLocked` / `create`：一个事务，一次提交

### 2.1 边界

```go
func createInTx(tx *txConn, scope, groupID, userID, title) (*Session, error) {
    INSERT INTO sessions(...)                       // tx
    INSERT OR REPLACE INTO session_state(...)       // tx
}
```

- `Create` / 私有 `create`：`mu` + `BEGIN IMMEDIATE` + `createInTx`；
- `GetCurrent` 的创建分支：复用它，但复用**调用方已经开好的**事务，不嵌套、不二次提交；
- 两条语句之间失败 → 整体回滚，`sessions` 不留孤儿行；
- WAL 下两条语句合并为一次提交，B5 说的"两次 fsync"在这条路径上变成一次。

### 2.2 事务原子性测试

`TestCreateIsAtomicWhenStateWriteFails` 在 `session_state` 上建一个
`BEFORE INSERT ... RAISE(ABORT)` 触发器，让第二条语句必失败：

- `Create` 返回错误；
- `sessions` 与 `session_state` 计数都为 0（第一条 INSERT 已回滚）；
- 删掉触发器后同一调用成功。

这不是 mock，是真实 SQLite 约束失败路径。

---

## 3. `GetCurrent` / `Switch`：跨进程安全

### 3.1 为什么必须是 `BEGIN IMMEDIATE`

`s.db.Begin()` 发的是 deferred BEGIN：两个进程都能先 `SELECT current_id` 拿到空，
第二个进程在写的时候才拿 `SQLITE_BUSY`，而且它读的是旧快照，重试必须整段重来。
`BEGIN IMMEDIATE` 在事务起点就拿写锁，第二个进程在进入事务处等待（`busy_timeout=5000`），
拿到锁后看到的是第一个进程提交后的真实状态。

`mu` 只保护进程内；本次改动没有动 `mu`，跨进程安全完全由数据库写锁保证。

### 3.2 边界

`GetCurrent`：

```
BEGIN IMMEDIATE
  SELECT current_id FROM session_state WHERE scope/group/user
  命中且归属正确 → 读会话 → COMMIT
  否则 → createInTx（同一个事务）→ COMMIT
```

`Switch`：

```
BEGIN IMMEDIATE
  getByID(tx, id) 并校验 BelongsTo
  INSERT OR REPLACE session_state
COMMIT
```

校验与写在同一个写事务里，消除 lost update：校验通过后不可能再有另一个进程
删会话/改指针插进来。

读取侧新增了 `queryer` 接口（`Exec/Query/QueryRow`），`*sql.DB`、`*sql.Conn`、
`txConn` 都满足；`getByID(q, id)` 可以跑在事务里。这是为了让"事务内读"不需要
复制一份 `getByIDLocked`，也不给"忘了走 tx"留口子。

### 3.3 事务里混用 `s.db` 的机器拦截

`TestTransactionBodiesDoNotUseStoreDB`：

- 用 `go/parser` 解析本包所有非测试 `.go` 文件；
- 认定"事务函数"：函数体里出现 `withImmediateTx(` 调用，或参数类型是 `*txConn`；
- 在这些函数体里扫描 `s.db` 选择器，命中就 `t.Errorf` 并给出文件:行号；
- 另外断言"至少识别到 1 个事务函数"，防止规则本身失效后静默通过。

覆盖范围：`migrateLegacy`、`migrateLegacyTx`、`Create`、`createInTx`、`GetCurrent`、
`Switch`。它是静态规则，新增事务函数自动生效，不依赖人记。

反证：临时在 `migrateLegacyTx` 里插入 `_ = s.db`，该测试立即失败并报
`session.go:307 migrateLegacyTx 在事务体内使用了 s.db`；撤销后恢复通过。

已知边界（如实说明）：它只抓直接的 `s.db` 选择器，抓不到
`db := s.db` 之后再用的别名；也不抓事务函数里调用其它会走 `s.db` 的方法
（例如在事务里调 `s.Steps`）。这两类目前靠代码评审；要更硬的保证需要把
`Store.db` 封装成受控类型，属于更大的重构，本次没做。

### 3.4 双 Store 并发用例

`TestGetCurrentHasSingleWinnerAcrossStores`：

- 两个 `New(dir)` → 两个独立 `*sql.DB`、两个连接池、同一个 `session.db` 文件；
- 5 轮，每轮 8 个 goroutine（奇偶分到两个 Store）在同一个 `sync` 起跑线上并发
  `GetCurrent("group", gid, "", ...)`；
- 断言：
  - 所有调用返回**同一个**会话 ID；
  - 该 group 在 `sessions` 里只有 1 行；
  - `LEFT JOIN session_state` 找不到任何 `current_id IS NULL` 的孤儿行；
  - `current_id` 等于返回的 ID。

说明：这是"两个 Store 实例"（两个独立连接池 + 两个独立 `mu`），走的是同一条
SQLite 文件锁路径，符合任务书要求。它不是两个操作系统进程；真正的进程被杀由
§1.2 的子进程测试覆盖。两者合起来覆盖了"进程内多句柄"和"进程整体消失"两种形态。

---

## 4. `Append`：revision CAS

### 4.1 实现

```go
for attempt := 0; attempt < 8; attempt++ {
    se := getByIDLocked(id)                       // 读快照
    merged := se.Messages + msgs; 按 maxWindow 裁剪
    UPDATE sessions SET messages=?, updated_at=?, revision=revision+1
     WHERE id=? AND revision=?                    // 条件写
    if RowsAffected == 1 { return nil }           // 成功
    退避后重读                                     // 冲突
}
return ErrConflict
```

- 保留 `revision+1`，与 `CommitContext` 的既有约定一致；
- 冲突时**重读再合并**，不是"读全量写回还不检查 revision"；
- 窗口裁剪在每次重试的合并结果上重新计算，不会因重试丢窗口；
- 上限 8 次，线性退避（1ms、2ms……），防止两个实例持续对撞。

### 4.2 测试

- `TestAppendKeepsConcurrentMessagesAcrossStores`：两个 Store 各追加 12 条，
  断言最终 24 条、24 个唯一内容、`revision=24`（不丢、不重）；
- `TestAppendCASRespectsWindow`：连续 5 次追加、窗口 3，断言只剩 m2/m3/m4。

### 4.3 需要你知道的取舍

有界重试意味着极端争用下最后会返回 `ErrConflict`。当前调用方
（`services/ai/mode.go`、`services/ai/interject.go`）只记日志，不会重试消息
——也就是说，两个实例以极高频率同时追加同一会话时，理论上仍可能丢一条
（这次是显式报错，不是静默覆盖）。正常双实例负载下 8 次足够；若要做到
"绝不丢"，需要调用方对 `ErrConflict` 做上层重试或改成单写者队列。

---

## 5. 验证记录

| 项目 | 结果 |
|---|---|
| `go build ./...` | 通过 |
| `go vet ./...` | 通过 |
| `go test ./... -count=1` | 23 包全 `ok` |
| 新并发/崩溃用例 `-count=5` | 全过，无抖动 |
| `go test -race ./store/session` | 本机不可用：`-race requires cgo`，本机 `CGO_ENABLED=0`；CI 的 `-race` 任务会在 Linux 覆盖 |
| `config.yaml` | 未改动 |
| `SetMaxOpenConns` / WAL / busy_timeout | 未改动 |
| memfile / autonote / subagent / adapter / prompts | 未触碰 |
| `git push` | 未执行 |
| 工作树 | 仅剩任务书 `TASK-B7.md` 未跟踪（未提交） |

---

## 6. 还有哪些地方该进事务但这次没动（按风险排序）

这一节是本次报告的重点。以下都是**现状**，不是猜测；标了建议改法，交你决定。

### 6.1 高风险：跨进程会静默丢更新

| 位置 | 现状 | 后果 | 建议 |
|---|---|---|---|
| `FinishRun`（`run.go`） | 先 `getByIDLocked` 读会话，再 `s.db.Begin()`（**deferred**），在事务里改 run 状态 + 整体写回 `messages` | 读完到写回之间，另一个进程 `Append` 的新消息会被整体覆盖；deferred 还会在跨进程时先读旧快照再撞写锁 | 用 `BEGIN IMMEDIATE`；`getByID` 移进事务；`messages` 用 revision CAS，或把"追加两条 assistant 消息"改成事务内读改写并校验 revision |
| `BeginRun`（`run.go`） | 先查 `request_key`，再 `getByIDLocked`，再 `s.db.Begin()`（deferred）插 run + 整体写回 `messages` | 同上，用户消息可能覆盖另一进程刚追加的消息；两个进程同时处理同一条 OneBot 消息时，后者拿到 UNIQUE 错误而不是返回已存在的 run（去重语义在并发下退化为报错） | 整个去重+插入+IMMEDIATE 事务；`INSERT ... ON CONFLICT(request_key) DO NOTHING` 后回查，统一返回已存在记录 |
| `ReplaceMessages` / `Clear` | 不读旧值，直接用调用方给的窗口整体覆盖，`revision+1` | 与 `Append` 的 CAS 交错时：`Append` 冲突重试会重读，然后把它刚压缩掉的旧消息又拼回去（压缩结果被"复活"）；`Clear` 同理可能被并发追加插回 | 压缩/清空也要基于 `WHERE revision=?` 的 CAS；或者让压缩与追加共用同一把跨进程写锁并明确顺序 |

### 6.2 中风险：会留下不一致状态

| 位置 | 现状 | 后果 | 建议 |
|---|---|---|---|
| `Delete` / `DeleteScoped` | 只 `DELETE FROM sessions`，不动 `session_state` | 留下 `current_id` 悬空；`GetCurrent` 会自愈（重建），但 `List` 与实际状态短暂不一致，且删除后指针仍指向已删行 | 同一事务内删除会话 + 清掉对应 state 行（或把 current_id 置 0） |
| `New()` 的后续迁移：`ALTER TABLE ADD COLUMN revision/mode`、`schema.Rebuild`（sessions、session_state）、`schema.BlankZeros`（两表） | 各自独立执行，跨表不原子；`schema.Rebuild` 内部虽有事务，但用的是 deferred `db.Begin()` | 崩在两次 `Rebuild` 之间：一张表已重建、另一张没动；崩在 `ADD COLUMN` 与 `BlankZeros` 之间：列已加、值没归一。都是可重入的增量迁移，但会留下"版本半新半旧"的库 | 把迁移后的全部 bootstrap DDL 收进一个 `BEGIN IMMEDIATE`；`schema.Rebuild` 改立即事务。DDL 可回滚已在 §1.2 实测 |
| `BeginStep`（`run.go`） | `SELECT` → 没有则 `INSERT`，靠 `UNIQUE(run_id,call_id)` 兜底 | 并发下后到者拿到 UNIQUE 错误，而不是返回已存在的 step；调用方可能把"重复调用"误判为失败 | 改成 `INSERT ... ON CONFLICT(run_id,call_id) DO NOTHING` 再回查，单语句即可，不需要事务（B5 已给过这个结论） |
| `initRuns`（`run.go`） | 建 `agent_runs` / `agent_steps` 两条 DDL 无事务；重启恢复循环逐个 `FinishRun` | 崩在两条 DDL 之间：下次 `CREATE IF NOT EXISTS` 会补，风险低；恢复循环本身靠 `status='running'` 幂等，但"读 step 拼 trace"与 `FinishRun` 不在同一事务，理论上会看到半截 step 列表 | 两条 DDL 包一个事务；恢复循环可以维持现状（幂等），若要严格可把 trace 读取移进 `FinishRun` 的事务 |
| `DeleteScoped` / `SetMode` | 单条带条件的 UPDATE/DELETE + `RowsAffected` 校验 | 语句本身原子，没有半截状态；`SetMode` 不存在时返回 `ErrNotOwned` 正确 | 不需要事务。列在这里是为了说明"不是所有写都要事务" |

### 6.3 低风险 / 只读

| 位置 | 现状 | 说明 |
|---|---|---|
| `SetSummary` | 单条 UPDATE，盲写摘要，`revision+1` | 不会丢消息；并发摘要以后写者为准。若摘要也要求 CAS，可加 `revision=?` |
| `Rename` | 单条 UPDATE，**不**递增 revision | 标题并发修改以后写者为准；不 bump revision 是有意还是遗漏需要你确认 |
| `List` / `Steps` / `Lookup` | 不加 `mu`、不开事务，单条 SELECT | WAL 下每条语句有独立一致快照；单条查询内部一致。调用方若把 `List`+`Get` 当快照用，跨语句不保证一致，但这不是数据丢失 |
| `GetCurrent` 的读路径 | 现在每次调用都开 `BEGIN IMMEDIATE` | 正确性优先的取舍：无写入时 COMMIT 不产生 WAL 帧、基本无 fsync，但会短暂持有写锁，跨进程 `GetCurrent` 会串行。若日后成为热点，可加"先无锁读、命中直接返回；未命中再进 IMMEDIATE 复查并创建"的快路径——创建路径仍在事务内，单赢家语义不变 |
| `Append` 的 `ErrConflict` | 有界重试耗尽后返回错误 | 见 §4.3；调用方目前只记日志，未做上层重试 |
| `create`（私有） | 现在只是 `Create` 的转发 | 已无独立逻辑；保留是为了不动调用面，可后续删除 |

### 6.4 明确没动的配置与范围

- `SetMaxOpenConns(1)`：保持，理由仍是 B5 的数据与注释；
- `journal_mode=WAL` / `busy_timeout`：未改；
- memfile / autonote / subagent / adapter / prompts：未触碰；
- 没有做任何性能优化；本任务只处理正确性。

---

## 7. 文件与提交

```
7b79da3 fix(session): 旧库迁移整段进事务，崩溃可回滚并可恢复
2f4b4f3 fix(session): 创建会话与切换当前指针改为 BEGIN IMMEDIATE 事务
c4284c0 fix(session): Append 改用 revision CAS，跨进程不再丢消息
```

改动文件仅：

- `store/session/session.go`
- `store/session/session_tx_test.go`（新增）

未提交：`TASK-B7.md`（任务书，按纪律不 add）。未 push。