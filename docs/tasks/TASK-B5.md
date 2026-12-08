# TASK-B5：治理 store 层的并发瓶颈（先测量，再动手）

先读：`AGENTS.md`（执行纪律）、`docs/B4-REPORT.md`（上一轮 flaky 定性：时间落在 `db.Exec` 的 fsync 上）、
`store/community/store.go`（**仓库内已有的 WAL + busy_timeout 先例**）。

## 我摸过的事实（别重复调研，也别照抄我的结论，先验证）

1. 六个 store 各自独立 DB 文件：`allow.db` / `community.db` / `memory.db` / `perm.db` / `sched.db` / `session.db`
   → **不存在跨 store 互踩**，瓶颈在每个 store 自身。
2. **六个全都 `db.SetMaxOpenConns(1)`**；但**只有 `store/community` 设了 `journal_mode=WAL` + `busy_timeout`**，
   其余五个没有任何 PRAGMA。
3. `store/session/session.go` 有约 16 处 `mu.Lock()`，且每次工具调用要做 2~3 次同步提交（BeginStep / UpdateStep）。
4. 上一轮实测：单次 `BeginStep` 的 `insert_ms≈3982`（8 进程并发时），回调本身 0~1ms。

## 关键认知（这条决定你会不会白干）

**WAL 解决的是"读被写阻塞"，不解决"每次提交都要 fsync 落盘"。**
`SetMaxOpenConns(1)` 是人为串行；但即使放开连接数，写提交依然要 fsync ——
单靠加连接**不会**让工具调用变快，只会让读路径不再排队。
所以必须先分清三类原因各占多少：
- (a) 单连接造成的**人为串行**（等不到连接）
- (b) **写提交 fsync 的固有延迟**（磁盘尾延迟，并发越多越明显）
- (c) `mu` 锁本身的竞争

**分不清就先别改**，测量结果贴进报告。

## 一、先建可复现的基准（必须交付，这是本任务的地基）

在 `store/session`（或合适的包）加 **`go test -bench` 基准**，至少覆盖：
- `BenchmarkBeginUpdateStep`：N 个 goroutine 并发做「BeginStep → 假工作 → UpdateStep」
- `BenchmarkStepWriteThroughput`：固定并发下测每秒完成的步骤登记数
- `BenchmarkConcurrentSessionsRead`：并发读会话历史（测读是否被写挡住）
再补一个可脚本化的**多进程压力**入口（沿用上一轮那种 6~8 进程并发），因为 fsync 尾延迟在多进程下才暴露。

**先跑一次、记录"改动前"的数字**（含机器负载说明），写进报告。没有基线数字的优化一律视为无效。

## 二、按诊断结果施策（每项都要有前后对比数据）

优先级从低风险到高风险，**做完一项测一项，不许一口气全改**：

1. **补 PRAGMA**（低风险，参照 community 的现成写法）：
   给 `session/memory/perm/allow/sched` 统一加 `journal_mode=WAL` + 合理 `busy_timeout`。
   - 必须说明：WAL 会多出生成 `-wal`/`-shm` 边文件，对**部署与备份**的影响
     （README 里是 systemd 部署；备份脚本只拷 `.db` 会漏数据），并据此检查 `.gitignore` 是否需要补。
   - 必须验证：现有 DB 文件能被直接打开、无需迁移；异常退出后重启能自动恢复 WAL。
2. **再评估连接数**：`SetMaxOpenConns(1)` 是否可以放开（比如读者多条 + 写者仍串行）。
   注意 `modernc.org/sqlite` 是纯 Go 驱动，行为与 mattn 版不同，**不许凭网上经验套用**，要实测。
   若数据证明放开连接没有收益，就**明确写"保持 1"**，别为了改而改。
3. **步骤登记的写入策略**（这项动之前必须先停下问我）：
   如果 (b) 是大头，唯一有效的办法是减少同步提交 —— 批量刷、异步写、或 `synchronous=NORMAL`。
   但这几条各有代价：
   - `synchronous=NORMAL` + WAL：进程崩溃一般不丢已提交数据，掉电可能丢最近若干事务；
   - 异步/批量登记：**崩溃会丢步骤记录**。要先回答："步骤记录丢了会怎样？"
     它牵扯 `BeginRun` 的消息去重、执行审计、`approval` 追溯 ——
     **去重与审计的语义不许弱化**（这是安全边界，不是记账方便）。
   所以这一项**只出方案与数据，不改代码**，等你拍板。

## 三、测试与红线

- 22 个包 `go test ./...` 必须保持全绿；断言只加不减。
- 新增测试至少覆盖：并发登记不丢不重（同一 msg 去重仍成立）、
  WAL 开启后异常退出（kill 进程）重启数据完整、`busy_timeout` 生效（写满时不立刻报错）、
  连接池放开后无 SQLITE_BUSY 抖动。
- **不许改** memfile / autonote / subagent / adapter 的既有语义。
- 零新依赖、零 CGO（还是 `modernc.org/sqlite`）。
- 不许真连 QQ、不改 `config.yaml`、不提交 `.local.*`/`data/`、不许 `git push`。
- 提交纪律：**只 `git add` 你明确列出的文件，禁止 `git add -A`**
  （工作树里混着我的 `AGENTS.md`、`.github/workflows/ci.yml`、`TASK-*.md`、`docs/*-REPORT.md`，
  既不能卷进你的 commit，也不能回滚掉）。
- **分 commit**：① 基准与"改动前"数据 ② PRAGMA/WAL 落地 + 前后数据 ③（如有）连接数调整。
  步骤登记异步化**不要做**，只写方案。

## 四、交付
`docs/B5-REPORT.md`（UTF-8，禁止 PowerShell `>` 重定向）必须包含：
- 三类原因 (a)(b)(c) 各占多少的**判定依据与数字**
- 改动前/后同一基准的对比表（并发度、吞吐、P50/P95、失败率）
- WAL 带来的部署/备份注意事项（写清楚，这是会被运维踩的坑）
- 异步登记的方案与风险分析（**明确标注"待主人决定，未实现"**）
- 已知遗留

**验收我看三样**：有基线数字、有前后对比、第 3 项没被偷着实现。
性能没提升但证明了"该改的是别处"，也算合格；没数据只改配置，算失败。
