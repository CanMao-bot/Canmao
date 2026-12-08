# TASK-B2：文件型记忆层（两件，分开 commit，先 commit 再报告）

先读：`AGENTS.md`（执行纪律）、`docs/agent-roadmap.md` §1（为什么这么做）、
`docs/qq-realdevice-probe.md`（无关但别被拉偏）。
**动手前必须先读现有实现**：`services/memory/`、`store/memory/` —— 记忆里已有的向量检索要复用，不许另起炉灶。

## 目标一句话
把"记忆"从只有向量库，升级成**人可读、可 git diff、可分层压缩的文件系统**，
布局对齐 QwenPaw，方便后续把已有笔记直接搬进来。

## 第 1 件（B2a）：文件层

在 `data/memory/`（路径可配，默认在数据目录下）建这套布局：

```
MEMORY.md                    # 长期记忆，分章节
daily/2026-12-08.md          # 当日索引：只放 [[链接]] + 一行说明
daily/2026-12-08/<slug>.md   # 单次会话/单个主题笔记
digest/{personal,procedure,wiki}/   # 蒸馏后的稳定知识
index/                       # 反爬：索引缓存（见第 2 件）
```

要求：
1. 每篇笔记支持 YAML frontmatter：`name`、`description`、`tags[]`、`project`、`importance`、
   `status`（`active`/`superseded`/`invalid`）、`created_at`、`updated_at`、`superseded_by`。
2. 解析 `[[wikilink]]` 与 `[[path/to/file.md|显示名]]`，建**双向图**（出链/入链都要能查）。
3. 提供读写 API：`Read`/`Write`/`Append`/`ListByDay`/`Backlinks`/`Search`（Search 留给第 2 件实现，先定接口）。
4. 写操作必须**原子**（临时文件 + rename），并发写同一文件不许产生半截内容。
5. 文件缺失/损坏（frontmatter 不合法）时降级为"整篇当正文"，不许 panic。
6. `superseded`/`invalid` 的条目默认不参与检索，但可查（保留可追溯）。

测试至少覆盖：frontmatter 往返一致、wikilink 解析（含 `|别名` 与嵌套目录）、双向图入链正确、
并发写原子性（多 goroutine 写同一文件，最终内容必须是某一次的完整版本而非混杂）、
坏 frontmatter 降级、superseded 过滤。

**一个 commit 收口**，然后报一次 `go build ./... && go vet ./... && go test ./...` 退出码。

## 第 2 件（B2b）：检索层

在现有向量检索之上加文件层检索，做**融合排序**：

1. BM25（Go 自己实现，纯 Go，**不许引入需要 CGO 的依赖**），语料是 `data/memory/` 下的 markdown，
   切块按标题段落，索引缓存放 `index/` 并带 mtime 失效判定。
2. 与现有向量结果做 **RRF（reciprocal rank fusion）** 融合，输出统一结构：
   `路径 + 行号区间 + 摘要片段 + 分数 + frontmatter 元信息`。
3. **必须二次校验**：融合结果里凡是文件已不存在或行号越界的条目要剔除并记 WARN。
   （QwenPaw 就栽在索引与文件不同步，返回不存在的路径。）
4. 中文分词不许糊：BM25 至少要做到按字/双字切分能被常见中文查询命中；
   给出你选的分词策略与理由（不引外部服务）。
5. 提供 `Search(query, opts)`：支持 `tags`/`project`/`status` 过滤、`max_results`、
   以及 `min_score`（默认 0，别自作主张提高门槛把结果筛没了）。

测试至少覆盖：给定 20 篇混排笔记（含中文、含 superseded、含被删文件的陈旧索引），
断言命中顺序符合预期、陈旧索引条目被剔除、中英混合查询能命中、过滤条件生效、
向量与 BM25 各有独家命中时 RRF 都能捞出来。

**第二个 commit**，再报一次三条命令退出码。

## 硬约束
- **不许改变现有记忆的既有行为**（回归红线）：老的向量检索接口与语义保持可用，
  新层是叠加不是替换。若必须改，先停下问我。
- 不许真连 QQ；不许联网调 embedding 服务做测试（用假实现/本地可注入的接口）。
- 保持纯 Go（`modernc.org/sqlite` 那种），不许引 CGO 依赖。
- 不许删/弱化既有断言；不许 `t.Skip` 绕过失败。
- 不许改 `config.yaml`；新配置项写进 `config.example.yaml` 并在报告里列出。
- 不许 `git push`。两件各一个 commit。

## 交付
1. 两个 commit 的 hash + 各自文件清单。
2. `go build ./...`、`go vet ./...`、`go test ./...` 的退出码与关键输出（**必须全绿**，
   这是仓库第一次有"基线全绿"的状态，别打破它）。
3. 最后写 `docs/B2-REPORT.md`（简短：设计取舍 / 分词策略理由 / 已知遗留）。
   **报告缺失不算失败**，但 commit 不绿算失败。
