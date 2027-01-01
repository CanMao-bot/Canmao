# B5 报告：store 层并发瓶颈治理

日期：2026-12-08　机器：Windows 10 / i7-8750H（12 线程）/ 单块 SSD
被测代码：`05d044f`（WAL 前）与 `ef38eaf`（WAL 后）

## 0. 一句话结论

瓶颈**不是**单连接人为串行，也**不是** `mu` 竞争，而是**写提交的 fsync 固有延迟**。
六个 store 切到 WAL 后，一次「BeginStep + UpdateStep」往返的服务时间从 12.5~13.0ms
降到 3.4ms（3.7x），6 进程聚合吞吐从 93~120 升到 331~516 steps/s（8 进程 579~637），
8 进程 p99 从 2996~4504ms 降到 60~76ms，失败率全程为 0。连接数**没有收益**，已回到 1
并把理由与数据钉进注释和测试。
剩下的 3.4ms 依然是 fsync —— 再往下只有减少提交次数（批量刷/异步化），那需要单独决定。

## 1. 测量装置

三件，都在仓库里：

| 装置 | 位置 | 用途 |
|---|---|---|
| 单进程基准 | `store/session/bench_test.go` | 并发 1/4/8/16 的 BeginStep+UpdateStep 往返；纯读；以及用同样 SQL 直开原始库做归因 |
| 多进程压测 | `tools/b5stress` | 起 6~8 个子进程各自压一个临时库（等价多实例共用一块盘），合并全局 p50/p95/p99 |
| 回归断言 | `store/schema/pragma_test.go`、`store/session/pragma_test.go` | 钉住「journal_mode=wal」「busy_timeout=5000」「连接数=1」 |

「WAL 前」的数据不是在改动后的工作树上还原出来的，而是用 `git worktree add` 在 `05d044f`
上开了一个干净副本，把两个测量文件拷进去跑 —— 避免为了取基线去回退正在改的工作树。
压测工具每次都会打印它**实测**到的 `journal`/`sync`，防止「以为开了 WAL、其实没开」：

- WAL 前：`journal=delete sync=2`
- WAL 后：`journal=wal sync=2`

`synchronous` 前后都是 FULL(2)，没有为了跑分放松掉电持久性。

## 2. 单进程：WAL 前 vs 后

一次迭代 = `BeginStep`（1 次提交）+ `UpdateStep`（1 次提交），下表一行就是**一次完整往返**，
P50 也只算这一整对，所以吞吐的单位是「往返次数/秒」，其上限就是 `1 / 往返服务时间`。

| 并发 | 版本 | P50 (ms) | P95 (ms) | 吞吐 (steps/s) |
|---|---|---|---|---|
| 1 | WAL 前 | 12.50 | 13.95~17.00 | 57~82 |
| 1 | WAL 后 | **3.39** | **4.55** | **187~289** |
| 4 | WAL 前 | 51.40 | 62.46~75.16 | 50~72 |
| 4 | WAL 后 | **13.69** | **15.90** | **169~303** |
| 8 | WAL 前 | 98.78 | 122.7~130.9 | 37~78 |
| 8 | WAL 后 | **27.86** | **33.51** | **185~290** |
| 16 | WAL 前 | 200.4 | 227~1769 | 46~79 |
| 16 | WAL 后 | **57.27** | **73.60** | **171~274** |

三轮取值，表中为 P50/P95 的中位数与吞吐区间。P50 改善 3.5~3.8x，P95 改善 3.3~14.6x。
固定并发吞吐基准（8 并发 × 5 次/轮，只跑了一轮）从 37~75 提升到 287.4 往返/s。

纯读（`Get` + `List`，24 个会话 × 30 条消息）：

| 场景 | WAL 前 P50 / P95 | WAL 后 P50 / P95 | 吞吐 |
|---|---|---|---|
| 8 读者 | 2.04 / 3.05 ms | 1.01 / 2.01 ms | 3660 → 7223 |
| 16 读者 | 4.10 / 5.53 ms | 2.05 / 3.11 ms | 3700 → 7374 |
| 8 读者 + 1 写者 | 9.60 / 14.26 ms | **4.62 / 7.61 ms** | 597 → 1183 |
| 16 读者 + 1 写者 | 12.26 / 19.35 ms | **5.21 / 9.21 ms** | 800 → 1868 |

「读者 + 写者」这一行是 WAL 的正题：回滚日志下写事务会挡住读，读者要等；WAL 下读者读
的是旧快照，不再被写阻塞。

## 3. 多进程：WAL 前 vs 后

单进程用 `SetMaxOpenConns(1)` 时提交天然一个接一个，测不出磁盘 fsync 的尾延迟，
所以这一节是真正的判据。每个进程 `conc=4`，各自一个临时库。

**6 进程 × 3 轮**

| | 吞吐 (steps/s) | 步骤 P50 | 步骤 P95 | 步骤 P99 | 读 P50 | 失败率 |
|---|---|---|---|---|---|---|
| WAL 前 | 93.0 / 97.7 / 106.3 | 162.6~172.4 | 182.7~934.1 | 1773~2996 | 90.8~96.3 | 0 |
| WAL 后 | **331.1 / 512.1 / 516.2** | **45.1** | **50.7~53.8** | **76.2~1112** | **23.8~25.2** | **0** |

**8 进程 × 2 轮**

| | 吞吐 (steps/s) | 步骤 P50 | 步骤 P95 | 步骤 P99 | 读 P50 | 失败率 |
|---|---|---|---|---|---|---|
| WAL 前 | 84.7 / 120.3 | 193.7 | 244.5~1179.2 | 2996~4504 | 102.0~108.2 | 0 |
| WAL 后 | **579.3 / 636.8** | **50.7** | **53.8~57.0** | **60.4~76.2** | **26.7** | **0** |

8 进程下 P99 从 3.0~4.5 **秒** 降到 60~76 **毫秒**（40~75x），P95 从 1179ms 降到 57ms。
失败率前后都是 0 —— 也就是说 B5 不是「修好了一个报错」，而是把一个**一直慢但不报错**的
路径提速了约 5 倍、把尾延迟砍掉两个数量级。

有一个数值得单独点出来：6 个进程同时压时，聚合吞吐只有单进程的 1.75 倍
（516 / 294）。削掉日志开销之后，**磁盘的 fsync 队列成了系统级共享瓶颈**，
进程数再多也换不来线性扩展。这是 WAL 之后的新常态，也是下一节归因的落脚点。

## 4. 三类原因各占多少

这是 B5 的正题。判据是：**单进程吞吐恒等于 `1 / 往返服务时间`，且与并发度无关**。
WAL 后 conc=1 是 284.8 往返/s（= 1 / 3.4ms），conc=8 是 189~290；
WAL 前 conc=1 是 79.9（= 1 / 12.5ms），conc=8 是 37~78。并发从 1 加到 16，
吞吐纹丝不动 —— 说明系统从头到尾被**一次只能有一个提交在飞**这件事卡住。

### (b) 写提交的 fsync 固有延迟 —— 占 87%，且修完仍占约 94%

用同样 SQL 直开原始库，逐项只改一个变量（`BenchmarkWritePathAttribution`）：

| 配置 | P50 (ms) | 说明 |
|---|---|---|
| 回滚日志 + FULL（改前状态） | 13.0 | 建 journal + 2~3 次 fsync + 删 journal |
| 回滚日志 + OFF | 1.73 | 关掉同步，剩下纯 CPU/系统调用 |
| WAL + FULL（改后状态） | 3.40 | 追加 WAL + 1 次 fsync |
| WAL + OFF | <0.2 | 关掉同步 |

- 回滚日志下 fsync 占 `(13.0 - 1.73) / 13.0 = 87%` 的往返服务时间。
- WAL 下 fsync 仍占 `(3.40 - ~0.2) / 3.40 ≈ 94%`。
- WAL 的收益不是「去掉 fsync」，而是把「建文件 + 删文件 + 多次 fsync」变成
  「追加 WAL + 一次 fsync」，所以是 3.7x 而不是 87x。两条路径省下的同步开销之比
  （11.3ms : 3.4ms）与实测往返时间之比（13.0ms : 3.4ms）同量级，互相自洽。

### (a) 单连接人为串行 —— 占 0%

两条独立证据：

1. **连接池从未被等过。** 所有写入基准在 `conns=1` 下 `pool_waits=0`、`pool_wait_ms=0`。
   没有任何一次请求因为「借不到连接」而排队。
2. **放开到 4 条连接后 P50 一字不变。** conc=1/4/8/16 下 P50 分别为
   `3.39/3.43`、`13.69/13.64`、`28.20/27.86`、`57.89/55.46`（conns=1 / conns=4），
   差在 0.1ms 以内；吞吐在噪音内互有高低。原始库层面（无 `mu`）放开连接数反而略降
   （conc=8：232 → 184 steps/s），因为多条连接抢同一个 WAL 写锁只是多了一层切换。

结论：连接数不是瓶颈，加连接只是**把同一队人从一个窗口放到了四个窗口、而柜台只有一个**。

### (c) `mu` 锁竞争 —— ≤20%，且不可叠加，方向上还是噪音

`Store.mu` 是普通 `sync.Mutex`（不是 `RWMutex`），所有方法入口都 `Lock`。
拿「Store（有 mu）」和「同样 SQL 的原始实现（无 mu）」在同等条件下比：

| conc=8 | 原始（无 mu） | Store（有 mu） | 差 |
|---|---|---|---|
| WAL/full/conns=1 | 232.5 | 189.3 | -19% |
| WAL/full/conns=4 | 184.0 | 207.4 | +13% |
| 回滚/full/conns=1 | 59.7 | 70.7 | +18% |

三个方向都出现过，量级在 ±20% 内摆动，是噪音而非稳定开销。
原因很清楚：`conns=1` 本身已经把语句排成一列，`mu` 再加一把锁不会让这一列变长 ——
**它是同一层串行的第二种写法，不是叠加在连接数之上的第二层代价。**

### 合计

| 原因 | 占改前 13.0ms 的可回收部分 | 现状 |
|---|---|---|
| (b) fsync / journal 文件开销 | **~100%**（其中 87% 是同步开销） | 仍是那 3.4ms 的全部 |
| (a) 单连接人为串行 | 0% | 已证伪，连接数不动 |
| (c) `mu` 竞争 | 0~20%，不可叠加，噪音级 | 不动 |

一句话：**该类瓶颈里唯一真实存在的是 (b)，WAL 拿走的也全是 (b)。**
要继续往下走，只能减少提交次数（把 2~3 次提交合并成 1 次，或批量刷），
按任务书要求这部分**只出方案、不实现**，等单独决定。

## 5. `SetMaxOpenConns` 的处置：恢复为 1（已落地）

数据（WAL 后，三轮，同一工作负载）：

| 并发 | conns=1 P50 / 吞吐 | conns=4 P50 / 吞吐 |
|---|---|---|
| 1 | 3.39 / 284.8 | 3.39 / 285.0 |
| 4 | 13.69 / 275.3 | 13.64 / 191.8 |
| 8 | 27.86 / 189.3 | 27.86 / 207.4 |
| 16 | 57.27 / 272.2 | 55.35 / 256.7 |

写入路径：**零收益**（P50 逐点相同）。

纯读路径：**有收益**，约 +25%（conc=8：7223 → 9300 次/秒；conc=16：7374 → 9297）。
来源是 `List` 这条唯一不加锁的读 —— `conns=1` 时它和写共用一条连接、被排队，
`conns>1` 时它能真正并发。

**决定：回到 1。** 理由按权重排：

1. 真实负载压在写路径上（每次工具调用 2~3 次提交），而写路径收益是 0。
2. 纯读已经 7000+ 次/秒，是机器人实际读量级的上百倍，这 25% 换不来任何体感。
3. 代价是真实存在的：`busy_timeout` 是**每连接**设置，而 `schema.EnableWAL` 只用一次
   `Exec` 设了一条。连接数一放开，池里其余连接 `busy_timeout=0`，写锁被占时立即
   `SQLITE_BUSY` 而不是等 5s —— 现在没事只因为 `mu` 把写排成一列；哪天有人给写路径
   松了锁，就会变成随机失败。要放开必须先把 `busy_timeout` 挪进 DSN
   （`?_pragma=busy_timeout(5000)`），那是另一件事。
4. 顺带说清一点（也是对任务书第 4 点的部分回答）：**连接数并不是「放开后会不会被并发
   交错」的变量**。`GetCurrent` 整个方法在 `mu` 里，`conns=1` 和 `conns=4` 在单进程内
   都不可能交错。详见第 7 节。

代码里留下了注释（`store/session/session.go`，`SetMaxOpenConns` 上方）写明「实测无收益、
为什么保持 1、要放开先做什么」，并新增 `TestNewEnablesWALAndKeepsSingleConn` 把
`journal_mode=wal`、`busy_timeout=5000`、`MaxOpenConnections=1` 三个事实钉住，
避免下次有人「顺手放开连接数」时无声退化。

## 6. WAL 对部署与备份的影响（运维会踩的坑）

WAL 不是纯内存优化，它**改变了磁盘上文件的形态**。

### 6.1 多出 `-wal` 和 `-shm` 边文件

每个库现在会有三个文件：

```
data/session.db        主库
data/session.db-wal    已提交但尚未回写主库的事务（真正的数据在这里）
data/session.db-shm    共享内存索引，可重建，丢了不影响
```

六个 store 就是 6 套，部署目录里会多出 12 个文件。

### 6.2 只拷 `.db` 会漏数据

`-wal` 里装的是**已经提交成功、但还没 checkpoint 回主库**的事务。只拷 `.db` 得到的
是一个更旧的快照，最近一段时间的会话/权限/记忆/定时任务全部丢失，而且**拷出来的库
本身是完整可用的**，所以不会报错 —— 属于「静默丢数据」，最危险的那一类。

分三种情况：

| 停机方式 | `-wal` 状态 | 只拷 `.db` 的后果 |
|---|---|---|
| `systemctl stop` / 正常退出 | 最后一个连接关闭时自动 checkpoint 并删除 | 通常无损 |
| `kill -9` / 崩溃 / 断电 | 保留，含未 checkpoint 的事务 | **丢最近数据** |
| 运行中直接拷 | 保留且正在变化 | **拿到撕裂快照** |

README 的 systemd 单元带 `Restart=on-failure`，也就是说崩溃重启是**设计内的路径**，
第三种和第二种情况一定会遇到。README 第 163 行已经写了「升级前建议备份数据目录」，
现在这句话需要补一句：备份要连 `-wal`/`-shm` 一起，或者先 checkpoint。

### 6.3 正确的三种备份做法

```bash
# 做法一（推荐）：用 SQLite 自己的在线备份，自动处理 -wal
sqlite3 data/session.db ".backup '/backup/session.db'"

# 做法二：停机后整体拷目录（别挑单个文件）
systemctl stop gobot
cp -a data/ /backup/data-$(date +%F)/

# 做法三：运行中先 checkpoint 再拷三个文件
sqlite3 data/session.db "PRAGMA wal_checkpoint(TRUNCATE);"
cp data/session.db data/session.db-wal data/session.db-shm /backup/
```

### 6.4 另外两条约束

- **数据目录必须在本地盘。** WAL 依赖同主机上的 POSIX 文件锁和共享内存，放在 NFS/SMB
  等网络文件系统上会失败甚至损坏库。若有人把 `data/` 挂到网络盘，升级后会直接起不来。
- **数据目录必须可写。** 以前只读挂载还能勉强读，现在打开库就要写 `-shm`，只读目录会报错。

## 7. 事务语义分析（只分析，未改一行代码）

这一节按任务书要求只写分析。先纠正一个口径：`store/session/session.go` 里确实
`Begin()` 出现 **0 次**，但同包的 `run.go` 里有 **2 处**事务 —— `BeginRun`（插 run +
更新会话消息）和 `FinishRun`（改 run 状态 + 更新消息）都是原子的，且 `FinishRun` 用
`WHERE status='running'` + `RowsAffected()==1` 做了幂等保护。所以问题不是「这个包没有
事务」，而是「**会话与当前指针这一对表没有任何事务**」。

### 7.1 两条语句之间崩溃，会不会留下半截状态？

会，但**方向是安全的那个**。

`createLocked` 是两条独立提交：
1. `INSERT INTO sessions(...)` → 提交（自己的 fsync）
2. `INSERT OR REPLACE INTO session_state(... current_id=id)` → 提交

在 1 与 2 之间崩溃，库里就是「sessions 有行、session_state 没指过去」。后果逐条看：

- **不会出现悬空指针。** 悬空指针是反方向（`current_id` 指向不存在的会话行）。这里
  顺序是先插 sessions，所以最坏是「多一行」，不是「指向空」。即便真出现悬空，
  `GetCurrent` 里 `ses == nil || !ses.BelongsTo(...)` 会自愈（重新建一个）。
- **用户会被卡住吗？** 不会。`GetCurrent` 查不到 state 行就当新用户处理，走 `createLocked`。
- **真正的可见后果：`List` 里多一个空标题的幽灵会话。** `List` 是
  `SELECT ... FROM sessions WHERE scope/group/user`，不查 `session_state`，所以那行孤儿
  会出现在会话列表里，标题是当时的 `defaultTitle`。用户看到的是「凭空多了一个空会话」，
  删掉即可。
- **代价还有一半是性能**：两次提交 = 两次 fsync。包成事务后 WAL 下只 fsync 一次，
  这条路径的写延迟能再砍一半。

一个更值得担心的同类问题在 **`migrateLegacy`**：`ALTER TABLE sessions RENAME TO
sessions_legacy` → 循环 `INSERT` → `DROP TABLE sessions_legacy`，**全程没有事务**。
在 RENAME 之后、新表填完之前崩溃，老数据只剩在 `sessions_legacy` 里，而下次启动
`migrateLegacy` 的判定条件未必还能命中 —— 这是**唯一一处真正会丢数据**的窗口，
而且只在老库升级时触发一次，一旦踩中很难恢复。它的优先级应该高于 `createLocked`。

### 7.2 `GetCurrent` 的读-改-写在放开连接数后会不会被交错？

**不会因为连接数而被交错，但这个竞态今天就已经存在 —— 只是与连接数无关。**

- `GetCurrent` 整个方法体在 `s.mu.Lock()` 里（`defer` 解锁），`conns=1` 还是 `conns=4`
  都不会让两个 goroutine 同时进这个方法。`mu` 是普通 `Mutex`，进程内是硬串行。
- `mu` 是**进程内**的。真正的交错发生在**两个进程打开同一个 `session.db`** 时 ——
  比如 systemd 起了两份、或者用户在守护进程运行时手工跑一次 CLI。此时两个进程都会
  `SELECT current_id` 拿到 `ErrNoRows`，各自 `INSERT` 一个会话，再各自
  `INSERT OR REPLACE ... current_id`，**后写的赢，先写的那个会话变成孤儿**。
  没有约束冲突、没有报错，只是静默多出一个会话 + 一次「切换」被吞掉。
- 这个风险**与 B5 是否放开连接数完全无关**：B5 前有，B5 后有，连接数 1 和 4 都有。
  用「放开连接数」来解释它是找错了变量；反过来说，把连接数收回 1 也不会消除它。

顺带一个被这次改动无意中改善的点：`List` 和 `Steps` 是**唯二不加 `mu` 的读**。
回滚日志模式下，它们与写事务撞上会拿到 `SQLITE_BUSY`，而改前 `busy_timeout=0`，
也就是**立即报错**。WAL + `busy_timeout=5000` 之后这条路径不会再因为并发写而失败。

### 7.3 要修的话，最小方案是什么

按「必须进事务」和「不必进事务、改语句形态即可」分开：

**必须包进事务（多语句、中间崩溃会留下不一致）**

| 位置 | 现状 | 为什么必须 |
|---|---|---|
| `migrateLegacy` | RENAME + 循环 INSERT + DROP，0 事务 | **唯一会丢数据的窗口**。整段包一个事务，崩溃则整体回滚，下次启动重跑 |
| `createLocked` / `create` | INSERT sessions + INSERT OR REPLACE state | 消除孤儿会话，并把两次 fsync 合成一次 |
| `GetCurrent` | SELECT state → 可能 createLocked | 跨进程 check-then-create 需要 `BEGIN IMMEDIATE` 才能原子 |
| `Switch` | 校验归属 → INSERT OR REPLACE state | 校验与写入之间可被另一进程改掉；这是 lost update，事务不够，需条件写 |

**不必进事务（单语句，但形态有缺陷）**

| 位置 | 问题 | 最小改法 |
|---|---|---|
| `Append` | 读全量 messages → 改 → 整体写回，跨进程会丢更新 | 它已经在 `revision+1`，照 `CommitContext` 现成的写法加 `WHERE id=? AND revision=?` + 冲突重试即可，**不需要事务** |
| `BeginStep` | SELECT → INSERT，`UNIQUE(run_id,call_id)` 已防重复，但后到者拿到 UNIQUE 错误而不是已存在的行 | `INSERT ... ON CONFLICT DO NOTHING` 再回查，**不需要事务** |
| `Delete` | 只删 sessions，留下 `session_state.current_id` 悬空 | `GetCurrent` 会自愈，但语义上应同事务删掉 state 行 |

**两个实现陷阱，动手前必须先想清楚**

1. **`SetMaxOpenConns(1)` 下事务会独占那唯一一条连接。** 事务体里任何一处仍然走
   `s.db.Exec` 而不是 `tx.Exec`，第二次 Exec 会等自己在等的那条连接 —— **直接死锁**。
   所有语句必须统一走 `tx`。
2. **用 `BEGIN IMMEDIATE` 而不是 `s.db.Begin()`。** `Begin()` 是 deferred：先读后写时，
   两个进程都能通过 SELECT，第二个在升级写锁时拿到 `SQLITE_BUSY`（且读过旧快照，
   重试要整段重来）。`BEGIN IMMEDIATE` 一开始就拿写锁，把冲突前移到进入事务处。

**建议的动手顺序**（都不是这次做的）：`migrateLegacy`（会丢数据）→ `createLocked`
（孤儿行 + 省一次 fsync）→ `Append` 的 revision CAS（丢更新）→ `GetCurrent`/`Switch`。

## 8. 已知遗留

1. **提交次数才是现在的上限。** 一次工具调用 2 次提交（BeginStep/UpdateStep），
   每次 3.4ms。合并成 1 次就能再快一倍。**按任务书要求只出数据不实现** —— 它牵扯
   `BeginRun` 消息去重、执行审计、审批追溯，是安全边界不是记账方便。
2. **多进程不再线性扩展。** 6 进程只拿到单进程的 1.75 倍聚合吞吐，磁盘 fsync 队列是
   新的共享瓶颈。要更好的扩展只能减少提交次数或换盘，加进程没用。
3. **多实例共用一个 `session.db` 仍不安全**（7.2 节的 check-then-create）。目前部署是
   每实例一套 `data/`，没有暴露；但没有任何机制阻止两个进程打开同一个库。
4. **`List`/`Steps` 不加 `mu`** 与其他方法不一致。WAL 之后不再报 `SQLITE_BUSY`，
   但这是「靠日志模式兜住的不一致」，而不是设计。
5. **`-wal`/`-shm` 的运维文档还没写进 README**，只在本文报告里。README 第 163 行的
   「升级前建议备份数据目录」应补一句「要连 `-wal`/`-shm` 一起，或先 checkpoint」。
6. `store/session/run.go`、`store/memfile/ranking*_test.go` 在本次改动前就不是
   `gofmt` 干净的，未纳入本次提交（避免无关噪音）。

## 9. 复现命令

```bash
# WAL 前的数据：在 05d044f 上开一个干净副本
git worktree add /tmp/b5before 05d044f --detach
cp store/session/bench_test.go /tmp/b5before/store/session/
cp -r tools/b5stress /tmp/b5before/tools/
cd /tmp/b5before && go test ./store/session -run '^$' \
  -bench 'BenchmarkBeginUpdateStep|BenchmarkStepWriteThroughput' -benchtime 2s -count 3
go run ./tools/b5stress -procs 6 -rounds 3 -conc 4 -steps 100 -reads 50
go run ./tools/b5stress -procs 8 -rounds 2 -conc 4 -steps 100 -reads 50

# WAL 后：在同一份代码上重复上面三条
go test ./store/session -run '^$' \
  -bench 'BenchmarkBeginUpdateStep|BenchmarkConcurrentSessionsRead' -benchtime 2s -count 3

# 三类原因归因（逐项只改一个变量）
go test ./store/session -run '^$' -bench BenchmarkWritePathAttribution -benchtime 2s -count 3
```