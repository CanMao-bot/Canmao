# B2 报告：文件型记忆层 + BM25/向量融合检索

## 交付

| 件 | commit | 说明 |
|---|---|---|
| B2a 文件层 | `720a633` | `store/memfile`：frontmatter、wikilink 双向图、原子写、布局引导 |
| B2b 检索层 | `51ed3de` | BM25（纯 Go）+ 向量通道 + RRF + 结果二次校验 |

B2a 文件：`store/memfile/{frontmatter,link,note,search}.go` 及测试，`core/config.go`、
`config.example.yaml`、`main.go`（目录初始化）。
B2b 文件：`store/memfile/{tokenize,chunk,bm25,vector,hybrid}.go` 及测试，
`services/memory/filesearch.go`（Embedder 适配）及测试，`main.go`（挂检索器）。

## 设计取舍（按“可读 / 可 diff / 不撒谎”优先）

1. **文件是事实来源，索引只是缓存。** `MEMORY.md`、`daily/`、`digest/` 全部是普通
   markdown；`index/` 只放 `bm25.json` 与 `vectors.json`，删掉即可重建，并在
   `index/.gitignore` 里自我忽略。人的编辑永远不需要经过索引。
2. **frontmatter 解析失败 = 降级，不是错误。** 文件头写坏时整篇当正文读，状态按
   `active` 处理，不 panic、不丢内容；未知 `status` 也不会让笔记从检索里消失。
   `Write` 会拒绝未知 status，防止程序制造坏数据。
3. **写入原子。** 临时文件写满、`Sync`、`Close` 后再 `rename`；同一路径再加进程内
   互斥锁。并发压测（24 goroutine 写同一文件）后内容必为某一次调用的完整版本，
   目录里不留 `.tmp`。
4. **图是双向的。** `[[path|别名]]`、嵌套目录、`#锚点`、断链都解析；代码块与行内
   代码里的 `[[...]]` 忽略。断链保留原文，方便发现“写了但没建的文件”。
5. **状态保留可追溯。** `superseded`/`invalid` 默认不参与检索，但 `List`/`Read`/
   `Backlinks` 都能查到；检索可用 `status=superseded|invalid|all` 显式取回。
6. **RRF 而不是分数相加。** BM25 分数与余弦相似度量纲不同，直接加权需要调参且
   容易偏袒某一路；RRF 只用名次（k=60），实现简单、行为可预测。默认 `min_score=0`，
   不擅自提高门槛。
7. **结果必须二次校验。** 融合后的每条结果都按当前磁盘重新读文件：路径非法、
   文件已删、行号越界都会剔除并写 `WARN memfile: 剔除失效检索结果 ...`；摘要也从
   当前文件内容截取，而不是复述索引里的旧文本。元信息同样以磁盘 frontmatter 为准。
8. **增量索引。** 以 `mtime + size` 判断文件是否变化，未变文件复用切块；向量缓存
   键额外带切块正文哈希，避免“行号没变但内容改了”时复用旧向量。换 embedding
   模型（`ModelKey` 变化）会整体失效向量缓存。
9. **不动既有向量检索。** `services/memory` 的 `Manager`、SQLite `store/memory`
   一行未改；新增的 `EmbedderVectorizer` 只是把现有 `Embedder` 适配成可注入接口，
   余弦计算沿用同一语义（非有限值/维度不符返回 0）。

## 分词策略与理由

- 汉字连续片段：输出**单字 + 相邻双字**；拉丁字母/数字：小写整词，字母数字混合
  （如 `python3`）额外拆出 `python`、`3`。
- 理由：不引外部服务、不维护词典。纯双字对“记忆层”查“记忆”有效，但单字查询和
  未登录词（人名、缩写、代号）会漏；纯单字召回高但噪音大。两者同时进倒排，由
  BM25 的 IDF 自动压低“的/了”这类高频单字，常见中文查询即可命中。测试覆盖
  “记忆层”→“文件型记忆层”、“Python 并发”、`zeta-999` 等混排场景。

## 新增配置（只写 `config.example.yaml`）

```yaml
memory:
  files_dir: ""   # 文件型记忆根目录；空 = data.dir/memory
```

`config.yaml` 未改动。

## 验收（提交后实跑）

```
$ go build ./...
exit=0
$ go vet ./...
exit=0
$ go test ./... -count=1
exit=0   # 全部包 ok，含 gobot/store/memfile、gobot/services/memory
```

## 已知遗留

1. **与 SQLite 事实库尚未合流。** 文件层的向量通道作用于文件切块；现有
   `Manager.Recall` 的数据库行没有“文件路径 + 行号”，无法直接塞进统一结构，因此
   没有把它并进 RRF。下一步可给记忆行加 `source_path` 或写回文件后再统一检索。
2. **首次检索会懒建向量索引。** 第一次查询会对所有通过过滤的切块调用 embedding，
   可能较慢，且检索器持锁期间其它查询排队。建议后续加后台预热与限流（不影响
   正确性，失败会自动降级为 BM25）。
3. **mtime 粒度风险。** BM25 切块只按 `mtime + size` 失效；若文件在同一时间戳
   粒度内被改成同样大小，BM25 可能短暂读到旧切块（向量缓存有内容哈希，不受影响）。
   结果校验保证不会返回不存在的路径/越界行，但摘要可能滞后一次检索。
4. **索引体积。** `bm25.json` 存每块词频表，语料很大时体积增长快；暂未做压缩或
   分片。
5. **尚未接入 Agent 工具与自动笔记。** 本次只交付库、启动时建目录并挂好检索器；
   `memory_search` 工具、M3 自动笔记、M4 蒸馏不在 B2 范围。
6. **无 reranker。** RRF 后未再过模型重排，`min_score` 基于 RRF 分数（约 0.016～
   0.033），调用方若设门槛需按此量级理解。