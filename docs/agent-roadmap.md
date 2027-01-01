# Canmao Agent 能力规划：子代理 / 提示词模式 / 记忆系统

> 撰写：小炎 · 2026-12-08
> 依据：`E:\Canmao` 现状实读 + QwenPaw 记忆系统实现细节（本机 `config.json` 与 `site\reme` 源码）
> 前提：QQ 官方 SDK 迁移已确认落地（`adapter/qqbot.go` 用 botgo 10 处、`gateway.go`、`events.go`、`actions.go`；
> 旧 `adapter/onebot.go` 与 `services/ai/qq_forward.go` 已删；`go build .` / `go vet ./...` / `go test ./adapter ./core ./services/ai` 全绿）

---

## 0. 现状与缺口（实测，非推测）

| 项 | 现状 | 证据 |
|---|---|---|
| 记忆 | 只有向量检索 + 短期记忆，118 行 | `services/ai/memory.go`、`store/memory/memory.go` |
| 系统提示词 | 单一 `system_prompt`，无模式概念 | `core/config.go`、`services/ai/context.go`、`service.go` |
| 子代理 | 只有 `opencode_task`（外部 ACP 进程），无内部子代理 | `services/ai/acp_tool.go` 67 行 |
| 会话隔离 | 每群一工作区，会话状态在 `store/session` | `store/session/session.go` |
| 上下文压缩 | 有（历史 200 条、95% 阈值压缩） | README、`services/ai/context.go` |
| 构建 | 主程序 OK；**`go build ./...` 因 examples 无 `func main` 失败** | `examples/echo/main.go`(52 行)、`examples/groupadmin/main.go`(227 行) 都是 `package main` 但没有 `func main` |
| 提交 | **146 改 + 38 未跟踪 + 7 删除，全部未提交** | `git status` |
| 死代码 | `onebot/` 整包无人引用（`gobot/onebot` 零命中） | 全仓扫描 |

**开工前必须先做的两件小事**（否则后面 every change 都难验证）：
1. 修 `examples/`（加 `//go:build ignore` 或补 `func main`），让 `go build ./...` 与 `go test ./...` 干净通过 —— 这是 CI 的地基。
2. 把 SDK 迁移**提交**成一个可回溯的 commit（当前工作树太大，改坏了没法 diff 回滚）。

---

## 1. 记忆系统：照 QwenPaw 的路子做

### 1.1 QwenPaw 的真实设计（我读了实现，不是猜）

- **存储是文件，不是数据库**：
  - `MEMORY.md` —— 人工/半自动维护的长期记忆（有章节结构，禁止写密钥明文）
  - `memory/YYYY-MM-DD.md` —— 每日日记，正文只有**一个指向 topic 笔记的列表**（`[[memory/…/xxx.md]]` + 一行 description）
  - `memory/YYYY-MM-DD/<slug>.md` —— 单次会话的主题笔记（今天刚写的 `qq-channel-outage-frozen-exe-rootcause.md` 就是这个）
  - `digest/{personal,procedure,wiki}/` —— 蒸馏后的稳定知识
  - `resource/`、`sessions/` —— 外部资料与原始会话日志（`*.jsonl.gz`）
- **索引层**在 `mem_metadata/`：`file_catalog`、`file_graph`（双链图）、`file_store`、`keyword_index`（BM25）、`embedding_store`
- **后台作业**（config 里的真实参数）：
  - `auto_memory_interval: 5` —— 每 5 轮自动把对话蒸馏成 daily note（可带图、可生成 tag）
  - `dream_cron: "0 23 * * *"` —— 每天 23:00 做 digest（"做梦"，把日记蒸馏成长期记忆）
  - 检索：`memory_search` 走 BM25 + 向量融合，可选 reranker（`candidate_multiplier: 3` 过取再重排）
- **原始对话是另一层**：`recall_history` 能按 seq 区间/关键词回读**未蒸馏的原始轮次**，并有 `[context compressed]` 地图 + headline 索引
- **给模型的纪律写在 system prompt 里**：回答关于过去事实/决定/日期的问题前必须先 `memory_search`；引用第三方导入记忆前先看 `_scope.json`

### 1.2 为什么这套值得抄

1. **可审计**：记忆是人能直接读改的 markdown，出问题 `git diff` 就看得到（向量库做不到）
2. **分层清晰**：原始日志 / 每日笔记 / 蒸馏摘要 / 长期记忆，四层各有 TTL 与压缩策略，不会把噪音喂进上下文
3. **双链 + 图索引**让"关联召回"成为可能（`[[...]]` + `file_graph`）
4. **后台自动 + 手动可控**并存：`auto_memory` 保证不漏，`MEMORY.md` 保证精炼

### 1.3 Canmao 的落地设计（Go，尽量小）

新增 `store/memfile` + `services/ai/memory2.go`，目录布局直接对齐：

```
<data-dir>/memory/
├── MEMORY.md                      # 长期记忆，模型可 Edit（加确认）
├── daily/2026-12-08.md            # 每日索引：只放 [[topic]] + 一行 description
├── daily/2026-12-08/<slug>.md     # 单次会话主题笔记
├── digest/{personal,procedure,wiki}/
└── index/                         # keyword(bm25) + embedding + graph 的落盘缓存
```

分四步做，每步都能单独验收：

- **M1 文件层**：读写 + frontmatter(`name/description/metadata`) + `[[wikilink]]` 解析建图。测试：写 3 篇笔记，图里能查到互相引用。
- **M2 检索层**：BM25（Go 实现约 200 行）+ 现有向量检索**融合**（reciprocal rank fusion），返回带路径与行号。测试：给定 20 篇混排笔记，查询命中顺序符合预期，且**能定位到文件:行**。
- **M3 自动笔记**：每 N 轮（默认 5，可配）后台把最近对话蒸馏成 daily note + topic 笔记。**关键约束**：蒸馏用独立的小模型/低 effort，**不许阻塞主回复**（Canmao 现在所有 LLM 调用都在 turn 内，这里要新增一个脱离 turn 的队列）。
- **M4 蒸馏(dream)**：每日定时（复用 `store/sched` 的 cron）把 daily 归并进 `digest/` 与 `MEMORY.md`，产出"哪些旧事实被取代"。

**要避开 QwenPaw 的坑**（我今天亲眼看到的）：
- 索引与文件不同步时，`memory_search` 会返回不存在的路径 → Canmao 里检索结果必须**二次校验文件存在**再返回
- 自动笔记会把闲聊也蒸馏进去 → 加"值得记"判据（含决定/产出/数字/人名才写），否则日记会淹掉检索

---

## 2. 系统提示词模式：工作模式（默认）/ 代码模式，会话内可切换

### 需求拆解
- 两套提示词：**work（默认）** 与 **code**；code 用现成开源代码助手的提示词，work 自己维护
- **会话内切换**，且切换要能被模型自己调用（自然语言"切到代码模式"）也能被命令切换

### 设计

1. 提示词外置成文件，别硬编码在 Go 里：
   ```
   prompts/
   ├── work.md          # 默认：助手人格 + QQ 场景纪律（引用/合并转发、群规、审批）
   ├── code.md          # 代码模式：编码工作流（读→改→测→报告），可参考 open code review agent 的成熟结构
   └── fragments/       # 可组合片段：memory-discipline.md、subagent.md、tone.md
   ```
   理由：提示词是**要反复调的东西**，每次改都要重编译不可接受。加载用现成的 `fsnotify`（已在依赖里）做热加载。

2. 拼装顺序（`services/ai/context.go` 现在只拼一个）：
   `base(人设/persona)` → `mode(work|code)` → `fragments(能力开关)` → `runtime(时间/群信息/成员/心情)` → `memory 注入`
   —— 模式段插在 persona 之后、runtime 之前，保证时间戳等动态信息不被模式文本覆盖。

3. 会话级状态：`store/session` 增加 `mode` 字段，**默认 work**，切换写库、重启后保留；
   支持"锁模式"配置（管理员可禁止某群切到 code）。

4. 切换入口三个（都做，成本很低）：
   - QQ 命令：`/mode code`、`/mode work`、`/mode`（查当前）
   - 工具：`switch_mode`（模型自己判断该切就切，切完在回复里说明）
   - 配置默认值 + 群级覆盖

5. **模式切换要有可见反馈**（QQ 场景必须）：切换成功后回一句"已切到代码模式，现在优先跑构建/测试"，否则用户无法判断为什么行为变了。

### 验收
- 同一会话连续切两次，历史不丢、提示词确实变（打印 hash 对比）
- code 模式下工具集不同（例如开放 shell/文件写、收紧主动搭话）
- 重启进程后模式保留

---

## 3. 子代理（subagent）

### 为什么需要
QQ 场景有个硬约束我踩过：**长任务会把当前 turn 拖到超时/投递失败**。子代理的价值不是"更聪明"，而是：
1. **脱离当前回复的时间预算** —— 主 turn 立刻回"在跑了"，结果稍后推送
2. **上下文隔离** —— 长任务的工具噪声不污染主会话上下文
3. **并行** —— 多个独立任务同时跑

### 设计

- 新工具 `spawn_subagent{task, mode, background, timeout_sec}`：
  - 内部起一个**独立 Service 会话**（复用 `services/ai/executor.go` 的循环，但用**新 ConversationState**，只带任务描述 + 必要上下文摘要，不带主会话历史）
  - 工具集受限白名单（默认只给 read/search/build/test，不给发消息、不给群管、不给审批绕过）
  - `background: true` → 立刻返回 `task_id`；`false` → 等待并给结论（设硬超时）
- 配套工具：`check_subagent{task_id}`、`cancel_subagent{task_id}`
- 结果回投：完成后由 `core/bot.go` 走**主动消息**推送（注意 QQ 主动消息有额度与权限限制，必须有降级：推不出去就写进 daily note，等主人下次开口再报 —— 这是 QwenPaw 同款纪律）
- 存储：`store/subagent/`（任务状态、日志指针、产出文件路径），进程重启后能查到历史任务
- **必须做的护栏**（我今天血的教训）：
  1. 同一会话并发上限（默认 2），超了排队并告知
  2. 全局 CPU 闸门（跑构建类任务时限并发=1）
  3. 任务超时强制取消（默认 15 分钟）
  4. 子代理不许再开子代理（深度=1），或最多 1 层且计数上限

### 验收
- 主 turn 立即返回（<3s），后台任务完成后收到推送
- 主会话上下文里**不含**子代理的工具噪声（对比 turn 前后 token 数）
- 重启进程后 `check_subagent` 仍能查到已完成任务

---

## 4. 建议顺序与里程碑

| 阶段 | 内容 | 验收标准 | 预估 |
|---|---|---|---|
| **A0 地基** | 修 examples、提交 SDK 迁移、加最小 CI（build+vet+test） | `go build ./...` 绿；一个可回溯 commit；CI 跑通 | 0.5 天 |
| **A1 SDK 实测** | 真号在沙箱/正式群跑全能力矩阵：收发、引用、合并转发、图片/文件（含 >5MB 分片）、markdown、按钮、主动消息、撤回、禁言 | 每项有**截图或平台返回原文**；失败项写清 errcode | 1 天 |
| **B1 提示词模式** | prompts 外置 + 热加载 + 会话级 mode + 三种切换入口 | 模式切换生效且重启保留；提示词 hash 变化可验证 | 1 天 |
| **B2 记忆 M1+M2** | 文件层 + BM25/向量融合检索 | 检索能定位 `文件:行`；20 篇混排命中正确 | 1.5 天 |
| **B3 记忆 M3+M4** | 自动笔记（脱离 turn 的队列）+ 每日蒸馏 | 连续聊 10 轮后 daily note 自动出现；`/recall` 能查回 | 2 天 |
| **B4 子代理** | spawn/check/cancel + 护栏 + 结果回投 | 主 turn <3s 返回；上下文不被污染；超时能取消 | 2 天 |
| **B5 记忆可视化/命令** | `/memory` 查看、`/recall <关键词>`、`/mode` 展示 | 命令行为有测试 | 0.5 天 |

**总计约 8.5 人日**。依赖关系：A0 → 其余全部；A1 与 B1 可并行；B2 是 B3 前提；B4 依赖 B1（子代理要选 mode）。

我建议的起手式：**A0 + A1 先做**（地基和实测），B1 提示词模式紧跟（改动小、见效快、是子代理的前置）。

---

## 5. 需要主人定的三个点

1. **代码模式提示词的来源**：要我用现成开源 agent 的（例如 OpenAI Codex CLI 的 `agent-system-prompts`、Claude Code、Aider、opencode 里挑一个作基线再改），还是我从零写一版？
2. **记忆要不要跟 QwenPaw 完全对齐文件布局**（好处：我这种外部 agent 也能直接读它的笔记；坏处：`MEMORY.md` 让模型自由编辑有风险，需要加确认/白名单）。
3. **子代理默认给不给写权限**（只读检索 vs 允许改文件跑测试）。我建议**只读 + 工作区内可写**，不许碰群操作。
