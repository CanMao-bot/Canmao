# B15 交付记录：把动态内容移出 prompt 前缀

## 先看这三条（尤其是第 3 条，它决定这次修完能不能真的涨回去）

1. **① 已修**：进 prompt 的那句自述不再含任何随调用/时间变化的数字或时间戳；
   `/usage` 的显式输出一个字段都没删（`handleUsage`/`renderUsage` 未改，测试照旧断言具体数字）。
2. **② 已落地并实测会红**：做了两次注入实验，把旧口径塞回自述后，两条测试都变红（下文有原始输出）。
   不是"我觉得能抓到"，是实际跑红给你看。
3. **只修 ①，命中率不会明显变化。** 原因是结构上的：第一处"每次调用都变"的内容不是命中率，
   而是 `service.go:842` 的 `=== 当前时间 ===` **秒级**时间戳，它排在自述**之前**。
   隐式前缀缓存从第 0 个 token 匹配，分歧点落在时间戳，后面的自述修不修都已经命中不到了。
   另有一处同性质问题：`context.go:265` 的 `[历史消息时间索引]` 块排在**历史之前**且每轮增长，
   它会让**历史本身**也无法命中（`msg_timestamp` 默认开启，见 `core/config.go:70-74`）。
   这两条都属于 ④ 的"动态段挪到历史之后"，按任务书**只出方案、未实现**（见文末 ④）。

本报告不写任何"预计提升 X%"。真机数字等你重新 build + 部署后统计，修前修后都要用实测说话。

---

## ① 自述只留不变的事实

### 改动

`services/ai/usage.go:203` `usageSelfDescription()`：

```go
// 改前（B14）
return fmt.Sprintf("近7日 %s；有效 %d 次，Prompt %d；分母含缓存读写；快照 %s（每30秒刷新）%s；统计自 B14 落地起",
    usageRate(a), a.RateCalls, a.RatePrompt, snap.At.Format("01-02 15:04:05"), stale)

// 改后（B15）：纯静态文案，不读快照，无数字（除固定的版本标签 B14）
func (s *Service) usageSelfDescription() string {
    if s.usage == nil {
        return "用量采集未启用（统计自 B14 落地起）"
    }
    return "命中率与样本数见 /usage（默认今日，可查近一周；统计自 B14 落地起）"
}
```

`services/ai/runtimeinfo.go:92` 调用点：

```go
b.WriteString("- 当前会话 mode: " + mode + "；缓存统计：" + s.usageSelfDescription() + "，不要凭记忆或印象报数字。\n")
```

- 函数签名去掉了 `mode` 参数：自述里已经没有按模式取数的地方，留着参数会让人以为还在取数。
- 文案里故意不写 "近 7 日" 这类带数字的词（"近一周"），这样"这一行不许有数字"可以用一条
  正则硬断言（见 ②），而不是靠人肉审。
- 不再需要 `stale`（"快照已过期"）判定：prompt 里没有快照，就没有过期概念；`/usage` 直接查库，
  永远是当下的聚合。

### 调用方逐个确认

`grep -rn usageSelfDescription` 结果只有 3 处：

| 位置 | 处理 |
| --- | --- |
| `services/ai/runtimeinfo.go:92` | 唯一生产调用点，已改 |
| `services/ai/usage_test.go`（原 `TestUsageRuntimeReadsSnapshotWithoutSQLite`） | 改成断言新口径（更强，见下） |
| `services/ai/prompt_prefix_test.go`（新增） | 直接断言无数字 |

### `/usage` 没被削

`handleUsage`、`renderUsage`、`store/usage` 聚合一行未改（`git show --stat` 里只有上述
5 个文件）。证据是两条测试同时绿：

- `TestUsageCommandWindowsAndSamples`（既有，未改一行）仍然断言 `25.0%`、`平均单次 Prompt：1000.0 token`、
  `未命中：1500 token`、`有效样本 1 次，Prompt 1000，Cached 500` 等具体数字；
- 改写后的 `TestUsageRuntimePromptHoldsNoNumbersWhileCommandKeepsThem` 在同一次运行里先跑
  `/usage` 断言 `缓存命中率：40.0%` 与 `有效样本 2 次，Prompt 200，Cached 80`，**再**关库渲染自述断言无数字：

```text
=== RUN   TestUsageCommandWindowsAndSamples
--- PASS: TestUsageCommandWindowsAndSamples (0.09s)
=== RUN   TestUsageRuntimePromptHoldsNoNumbersWhileCommandKeepsThem
--- PASS: TestUsageRuntimePromptHoldsNoNumbersWhileCommandKeepsThem (0.10s)
```

### 一个需要你知道的副作用（未动，等你决定）

30 秒聚合快照（`usageMonitor.recent` + `RunUsage`，`main.go:119` 启动）现在**没有生产读者**了：
prompt 不再读它，`/usage` 是直接查库。它还在每 30 秒跑一次聚合查询。

- 本次**保留**：删它要动 `main.go` 接线，属于 B14 的范围，不在 B15 四块里；
- 我已把 `usage.go:28-34` 那段英文注释改成实话（"reply path 上没有读者"），不再假装它还在喂 prompt；
- 想删的话，只需要删 `usage.go` 的 `refresh`/`RunUsage`/`recent` 和 `main.go:119`，但会牵动
  `usage_test.go` 里两处 `s.usage.refresh(...)`（现有测试靠它把聚合推进到可断言状态）。
  建议随 ④ 一起做，别单独开一刀。

---

## ② prompt 前缀稳定性回归测试（本任务真正的交付物）

新文件 `services/ai/prompt_prefix_test.go`（373 行，5 条测试 + 1 个用具）。

### 工具：`prefixFixture`

用临时目录里的 `work.md`/`code.md`/`fragments/*.md` 造一份**每段都有独立标记**的 Service：

`persona → ai.system_prompt → mode 纪律 → memory 片段 → 子代理片段 → runtime（身份/时间/自述/安全/沟通/环境/心情）→ skills`。
时钟 `svc.now` 固定，所以测试里**唯一的变量是 usage 状态**。
（仓库里 `prompts/fragments/subagent.md` 是 0 字节，用真目录时这段根本不会出现——那样"两次相同"就成了空转的假通过。）

### 5 条测试各自拦什么

| 测试 | 断言 | 拦住什么 |
| --- | --- | --- |
| `TestPromptPrefixStableWhenUsageChanges` | 渲染 → 插 2 条样本 + `refresh(now+90s)` → 再渲染，**逐字节相同**；并先校验聚合真的变了（`RateCalls=2/RatePrompt=200/RateCached=100`、快照 `At` 真的前进 90 秒），否则"相同"是假通过 | 任何从 usage 派生的数字/时间戳（含以后有人加的新口径） |
| `TestFinalPromptCarriesNoPerCallStatistics` | 最终 prompt 全局正则黑名单：`快照`、`\d+(\.\d+)?\s*%`、`有效\s*\d+\s*次`、`Prompt\s*\d+`、`Cached\s*\d+`、`每\s*30\s*秒`、`已过期`；外加"`- 当前会话 mode:` 这一行除固定的 `B14` 外**不许出现任何数字**"；外加"采集未启用文案同样无数字" | 换了写法逃过逐字节对比的回归（例如只写计数不写百分比） |
| `TestPrefixFixtureCoversEveryAssemblySegment` | 12 段标记逐个必须在场，且下标递增 | 用具退化后"两次相同"变成空转；也把当前拼装顺序钉住，④ 改结构时这条会主动报错 |
| `TestPromptDivergesOnlyAtCurrentTimeWhenClockAdvances` | 时钟 +1 秒 → 全 prompt **只允许 1 行**不同，且那行匹配 `^.+：\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}（.+）$` | 把"第一处分歧来自当前时间"钉成可执行证据（见开头第 3 条） |
| `TestMoodSegmentChangesOnlyOnStateTransition` | 两次渲染相同；`Apply(-15,"sad",…)` 后变 `心情值: 35/100 (低落)`；再推时钟，**只有时间行变** | ③ 里心情段的实测结论（见 ③） |

### 为什么不用"长度 > 0"

长度断言对"把 `22.5%` 塞回去"完全无感。上面的断言是**内容**断言：要么逐字节比，要么正则点名。

### 🔴 注入实验（实际跑红的原始输出）

**实验 A：把 B14 的完整旧口径塞回 `usageSelfDescription`**（含 `%`、`有效 N 次`、`Prompt N`、`快照 HH-MM-DD HH:MM:SS`、`每30秒刷新`、`已过期`）：

```text
$ go test ./services/ai -count=1 -run "TestPromptPrefixStableWhenUsageChanges|TestFinalPromptCarriesNoPerCallStatistics" -v
=== RUN   TestPromptPrefixStableWhenUsageChanges
    prompt_prefix_test.go:218: usage 变化后 system prompt 逐字节变了（隐式前缀缓存会从分歧处断掉，其后的历史全部不命中）:
        第一处不同在第 516 个字符（共 2161 / 2164 个字符）:
          改前…el
        - 当前会话 mode: work；缓存统计：近7日 样本不足；有效 0 次，Prompt 0；分母含缓存读写；快…
          改后…el
        - 当前会话 mode: work；缓存统计：近7日 50.0%；有效 2 次，Prompt 200；分母含缓存读…
--- FAIL: TestPromptPrefixStableWhenUsageChanges (0.11s)
=== RUN   TestFinalPromptCarriesNoPerCallStatistics
    prompt_prefix_test.go:248: 最终 prompt 命中禁用模式 快照时间戳(快照): "快照"
--- FAIL: TestFinalPromptCarriesNoPerCallStatistics (0.22s)
FAIL	gobot/services/ai	0.363s
```

**实验 B：更阴的注入——只写计数，不带 `%`、不带"快照"、不带"有效 N 次"**（`已统计 %d 次调用，明细见 /usage`）：

```text
$ go test ./services/ai -count=1 -run "TestPromptPrefixStableWhenUsageChanges|TestFinalPromptCarriesNoPerCallStatistics" -v
=== RUN   TestPromptPrefixStableWhenUsageChanges
    prompt_prefix_test.go:218: usage 变化后 system prompt 逐字节变了（隐式前缀缓存会从分歧处断掉，其后的历史全部不命中）:
        第一处不同在第 516 个字符（共 2111 / 2111 个字符）:
          改前…el
        - 当前会话 mode: work；缓存统计：已统计 0 次调用，明细见 /usage，不要凭记忆或印象报数字。
          改后…el
        - 当前会话 mode: work；缓存统计：已统计 2 次调用，明细见 /usage，不要凭记忆或印象报数字。
--- FAIL: TestPromptPrefixStableWhenUsageChanges (0.12s)
=== RUN   TestFinalPromptCarriesNoPerCallStatistics
    prompt_prefix_test.go:258: mode 行里出现了随调用变化的数字: "- 当前会话 mode: work；缓存统计：已统计 2 次调用，明细见 /usage，不要凭记忆或印象报数字。"
--- FAIL: TestFinalPromptCarriesNoPerCallStatistics (0.10s)
FAIL	gobot/services/ai	0.255s
```

两次都是真红，实验后已用 `git checkout -- services/ai/usage.go` 还原（`git status --short services/ai` 为空）。

### 既有测试怎么改的（没有删、没有弱化）

`usage_test.go` 里原来那条 `TestUsageRuntimeReadsSnapshotWithoutSQLite` 断言的是"自述里有
`近7日 40.0%`、`有效 2 次，Prompt 200`、`每30秒刷新`"。这套断言在 B15 口径下已经不成立，
所以整条改名为 **`TestUsageRuntimePromptHoldsNoNumbersWhileCommandKeepsThem`**，断言改成三件更强的事：

1. 同一次运行里 `/usage` 仍必须输出 `缓存命中率：40.0%` 与 `有效样本 2 次，Prompt 200，Cached 80`（"完整数据没被砍"有了机器证据）；
2. 关库后自述仍可渲染（"prompt 路径不查表"这个原意图保留并且更强了——它现在根本不读任何数据）；
3. 自述里 `40.0%`/`有效 2 次`/`Prompt 200`/`快照`/`每30秒刷新`/`已过期` 一个都不许有。

即：**同一个测试从"断言数字在"变成"断言数字不在 prompt 里、但在 /usage 里"**，覆盖范围变大，不是变小。

`TestFinalPromptRulesAppearOnce` 一个字没动，仍然绿：

```text
=== RUN   TestFinalPromptRulesAppearOnce
--- PASS: TestFinalPromptRulesAppearOnce (0.02s)
```

---

## ③ `runtimeSystemPrompt` 里的动态段：A/B/C 分类表

分类口径按任务书：**A** 只随显式配置/主人操作变；**B** 状态跃迁才变；**C** 每轮或定时变。

| # | 段 | 位置 | 分类 | 变什么 / 触发 | 证据 |
| --- | --- | --- | --- | --- | --- |
| 1 | 身份行（bot 名、selfID） | `service.go:831-833` | **A** | 改配置才变 | 代码读 `bot.Cfg.Bot.Name`、`selfID()` |
| 2 | 主人/管理员身份 | `service.go:834-837` | **A** | 改 `bot.master_id`/`admin_ids` 才变 | `ownerIdentityTxt()` 读配置 |
| 3 | **当前时间** | `service.go:841-843` | **C（每秒）** | `now.Format("2006-01-02 15:04:05")` | `TestPromptDivergesOnlyAtCurrentTimeWhenClockAdvances`：时钟 +1s，全 prompt 只有这一行变 |
| 4 | 运行时自述 · 接入方式 | `runtimeinfo.go:20-36` | **A** | 换适配层才变 | 适配层事实接口 |
| 5 | 运行时自述 · 发送形态 | `runtimeinfo.go:38-61` | **B** | markdown 因错误码降级 / 按钮可用性变化（一次性跃迁，进程内不再回退） | `DescribeSendShape()`；`TestRuntimeSelfDescriptionIncludesSendShapeAndProbeDiscipline` |
| 6 | 运行时自述 · 模型 | `runtimeinfo.go:63-87` | **A** | `/provider use`、改默认模型 | `models.CurrentProvider()` |
| 7 | 运行时自述 · mode + 缓存统计 | `runtimeinfo.go:90-92` | **A（本轮已修）** | mode 随 `/mode` 切换；缓存统计现在是静态文案 | ②的逐字节测试 |
| 8 | 运行时自述 · 目录/工作区 | `runtimeinfo.go:94-122` | **A** | 改 `data.dir`/`workspace.dir` | `os.Getwd()`、配置 |
| 9 | 运行时自述 · 会话类型（群/私聊） | `runtimeinfo.go:124-132` | **B**，但见下方注意 | 按会话取；**群聊与私聊流量交替时，同一个模型前缀会逐请求翻转** | `ses.GroupID` |
| 10 | 运行时自述 · 实测纪律段 | `runtimeinfo.go:134-137` | **A** | 常量 | — |
| 11 | 安全规则 | `service.go:846-853` | **A** | 常量（改这个要发版） | — |
| 12 | 即时沟通 | `service.go:854-855` | **A** | 常量 | — |
| 13 | 自主查阅与运行环境 | `service.go:856-858` | **A** | 常量 | — |
| 14 | **心情段** | `service.go:859-878` | **B（实测），生产上接近每轮** | 见下 | `TestMoodSegmentChangesOnlyOnStateTransition` |
| 15 | 合并会话提示 | `service.go:879-882` | **A** | `ai.session_mode` 变更 | — |
| 16 | 历史时间索引说明 / @ 提及说明 | `service.go:883`、`885` | **A** | 常量 | — |
| 17 | skills | `service.go:818-820` | **A** | 启动时 `SetSkillContext` 注入 | — |
| — | **`[历史消息时间索引]` 块（不在 system prompt 里，但在历史之前）** | `context.go:265` | **C（每轮增长）** | 每条历史消息一行，`msg_timestamp` 默认开启 | 见下方"第二条结构性断点" |

### 心情段：实测结论（不凭注释猜）

`TestMoodSegmentChangesOnlyOnStateTransition` 用真 `mood.Store` 渲染：

- 连续两次渲染**逐字节相同** → 它**不随时间漂移**，也不是每轮随机数（`store/mood.Load` 只读文件，没有时间衰减逻辑）；
- `Apply(-15,"sad",…)` 后立刻变 `心情值: 35/100 (低落)` → 属于**状态跃迁**；
- 再推时钟 1 分钟，全 prompt **只有时间行**变 → 确认它不是按时间变的。

但**生产频率**要单独说清楚：`service.go:717` 在**每轮回复后**调 `scheduleMood`，
`DetectAndApplyContext` 一旦 `delta≠0` 就 `Apply`。也就是说它虽然代码上属 B 类，
**实际频率接近每轮**。它现在排在当前时间之后，所以今天不额外扣命中；
④ 把时间挪走之后，**它就是下一个断点**。按任务书要求，本次**没有改它的行为**，只出结论。

### 第二条结构性断点（值得你先知道）

`context.go:241` 组装顺序是：`system prompt → [前情摘要] → [长期记忆] → [历史消息时间索引] → 历史`。
时间索引块由 `ses.Messages` 每轮重新生成，**每多两条消息就多两行**，而它排在历史**之前**：

- 本轮的 `[索引]` 比上轮长 → 其后的历史整体后移 → **历史一个 token 都命中不到**；
- 这跟 4437 这个数字也对得上：能命中的只有"system prompt 里时间戳之前的那一段"。

这是"把动态段挪到历史之后"的同一个问题，属 ④。

### 关于 4437：我不认可"它就是 persona+mode 那段"这个说法

真机 `单次仅缓存 4437` 常被解释成"只命中了 persona+mode 纪律那段头部"。按仓库里能查到的尺寸，
这个解释**对不上**：

| 组成 | 实测大小 |
| --- | --- |
| `prompts/work.md` | 2396 B（约 800 汉字，千级 token 以内） |
| `prompts/fragments/memory.md` | 604 B |
| `prompts/fragments/subagent.md` | 0 B（本仓为空，这段实际不出现） |
| persona / `ai.system_prompt` | 配置驱动，不在仓库里，未取到 |

也就是说 system prompt 的稳定头部只有千级 token 量级，**撑不满 4437**。
更可能的构成是：**工具 schema 也在缓存前缀里**（OpenAI 兼容协议的 prompt 序列是
`tools → system → messages`），工具定义本身长且稳定，同样计入 `cached_tokens`。

结论：`4437 = persona+mode 纪律` 这个归因我没有证据，本报告**不把它当结论**；
能确定的只有"分歧点之后不命中"，而分歧点由 `TestPromptDivergesOnlyAtCurrentTimeWhenClockAdvances` 钉在时间行上。

---

## ④ 方案（只写，不实现）

### 目标结构

```text
[messages]
0: system  ← 稳定段：persona / ai.system_prompt / mode 纪律 / 片段 / 身份 / 安全 / 沟通 / 环境 / skills
1: system  ← [前情摘要]（低频）
2: system  ← [长期记忆]（低频）
3..N-1: 历史消息（user/assistant/tool）   ← 历史本身必须逐字节稳定，才能命中
N: system  ← 【本轮动态页脚】当前时间 / 心情 / 发送形态变化 / 历史时间索引 / 「本轮」类计数
```

要点：**所有每轮会变的东西放到最后一条**。它不参与"上一轮的前缀"（上一轮的页脚不会被本轮重发），
所以它变化不会伤到任何历史 token。

### 改哪个函数

1. `services/ai/service.go:829` `runtimeSystemPrompt`：按 ③ 的表拆成两个函数
   - `stableRuntimePrompt(mode, ses)`：只留 A 类（#1、#2、#11-#13、#15-#17 及自述里的 A 段）；
   - `dynamicRuntimeFooter(mode, ses)`：收 #3 当前时间、#14 心情、#5 发送形态变动、#9 会话类型；
     A 类里依赖会话的那几行（mode、群/私聊）如果也想彻底稳定，可以放进页脚——但那几条本身
     只在换会话/换模式时变，放哪都行，建议**留在稳定段**以免模型"忘了自己在哪个 mode"。
2. `services/ai/context.go:239` `buildContextMessages`：
   - 把 `msgs[0]` 的 `s.systemPrompt(ses)` 换成 `stableSystemPrompt(ses)`；
   - 把 `context.go:265` 的时间索引块**移到历史之后**，并入页脚；
   - 在 `msgs` 末尾 append 一条 `system` 的页脚。
3. `services/ai/service.go:788` `systemPrompt` 保留为"稳定段"的拼装入口（改名或加注释），
   避免同一份内容有两个来源。

### 风险点（按严重度）

| 风险 | 说明 | 缓解 |
| --- | --- | --- |
| **provider 是否接受"user 之后的 system"** | OpenAI 兼容协议允许任意位置 system，但 DashScope/部分网关会挑食；仓库目前只发 `chat/completions`（B14 已核） | 先在测试实例上对每家 provider 各打一次真实请求；不行则退化为"把页脚拼到最后一条 user 消息尾部"，语义差一点但兼容性最好 |
| **B7 事务/历史落库** | 页脚**绝对不能**写进 `ses.Messages`：否则每轮多一条 system，`Append` 事务、`Compact` 的窗口切分、摘要都会把它当历史 | 页脚只在 `buildContextMessages` 里现拼，不进 store；测试断言 `ses.Messages` 数量不因渲染变化 |
| **B9 的 msg_id/seq** | 播报历史落库时按 msg_id+seq 递增；若页脚被当成历史消息，落库序列与 `recordGroupMsg` 的编号会错位 | 同上：页脚不落库；加测试断言渲染前后 `ses.Messages` 完全不变 |
| **多轮工具循环** | `runAgent` 每轮都会往 `messages` 追加 assistant/tool，页脚必须在**每次 `Complete` 前**重新贴到末尾，否则第二轮起它跑到中间去了 | 在 `runAgent` 的请求构造处统一贴页脚（一个 `withFooter(messages, ses)` 工具函数），而不是只在入口贴一次 |
| **上下文预算** | 页脚挤占 token 预算，`fitContext`/`estimateRequestTokens` 要算进去 | 页脚做硬上限（比如 ≤300 字），超了先截断索引块 |
| **既有测试** | `runtimeinfo_test.go` 6 条测试都是对 `svc.systemPrompt(...)` 断言自述内容；`prompt_layers_test.go:102` 的 `TestFinalPromptRulesAppearOnce` 也对 `systemPrompt` 断言 | ④ 落地时这 7 条要改成"渲染完整 messages 后拼起来的文本"，断言内容不变就不算弱化；`TestPromptDivergesOnlyAtCurrentTimeWhenClockAdvances` 必须**刻意改掉**（它证明的正是待修的缺陷），改成"时钟前进时稳定段逐字节不变、只有页脚变" |

### 需要的测试（④ 开工时先写）

1. **时钟推进不变性**：`now` 前进 1 秒 / 1 分钟 / 1 天，稳定段（`msgs[0..2]`）逐字节不变。
2. **心情/发送形态跃迁只动页脚**：`Apply` 或 markdown 降级后，`msgs[:len-1]` 不变，只有最后一条变。
3. **历史前缀命中**：同一会话连续两轮，第二轮请求的前 `len(round1)-1` 条消息与第一轮逐字节相同
   （这条是真正对应"历史能命中"的断言）。
4. **不落库**：渲染 N 次后 `ses.Messages` 长度/内容不变（护住 B7/B9）。
5. **多轮工具循环**：一轮里发 3 次 `Complete`，每次请求的最后一条都是页脚，且历史顺序不乱。
6. **provider 兼容性**（手工，一次性）：对每家 provider 用"user 后带 system"的请求各发一次，记录是否 400。

### 可先做的最小一步（等你点头）

不想一次动结构的话，有一个**低风险中间态**，能把"历史完全不能命中"先救回来：

- 只做两件事：① `context.go:265` 的时间索引块移到历史之后；② 时间戳降到**日期粒度**
  （`2006-01-02`，去掉时分秒）。
- 效果上：前缀一天崩一次，而不是每秒/每轮崩一次；模型仍知道"今天几号"，但答不了"现在几点"。
- 代价：`prompts/work.md` 里"系统注入的当前时间已按配置时区计算"这条纪律要同步改口径，
  且 `TestPromptDivergesOnlyAtCurrentTimeWhenClockAdvances` 要重写。

这条是否要做、以及精确到分钟的取舍，都等你决定，我没有动。

---

## 验收（全部为本机实际输出）

环境（只作用于验收进程，未改用户全局 Go/Git 配置）：

```cmd
set GOPROXY=https://goproxy.cn,direct
set "GIT_CONFIG_COUNT=1"
set "GIT_CONFIG_KEY_0=safe.directory"
set "GIT_CONFIG_VALUE_0=E:/Canmao"
```

（第一次尝试时 `set GIT_CONFIG_COUNT=1 & ...` 带尾随空格，git 报 `bogus count in GIT_CONFIG_COUNT`，
build 因 `error obtaining VCS status: exit status 128` 失败；改成 `set "VAR=value"` 后正常。这一段保留，见下。）

### build / vet

```text
$ cmd /v:on /c "go build ./... & echo BUILD_EXIT=!ERRORLEVEL! & go vet ./... & echo VET_EXIT=!ERRORLEVEL!"
BUILD_EXIT=0
VET_EXIT=0
```

### `go test ./... -count=1` 连续三次

```text
$ go test ./... -count=1        # run1
RUN1_EXIT=0
ok      gobot/services/ai       37.541s
ok      gobot/services/subagent 0.139s
ok      gobot/store/usage       0.686s
```

```text
$ go test ./... -count=1        # run2
RUN2_EXIT=0
ok      gobot/services/ai       42.982s
ok      gobot/services/subagent 0.130s
ok      gobot/store/usage       0.762s
```

```text
$ go test ./... -count=1        # run3
RUN3_EXIT=0
ok      gobot/services/ai       48.989s
ok      gobot/services/subagent 0.136s
ok      gobot/store/usage       6.960s
```

三次 `findstr /c:"FAIL"` 均无输出（无 FAIL 行）。完整日志在本机未提交的
`.local-B15/final-run{1,2,3}.log`、`.local-B15/targeted.log`、`.local-B15/inject-{full,count}.log`；
更早一轮在注释修正前也连跑过三次全绿（`full-run{1,2,3}.log`，ai 包 31.964s / 40.109s / 43.241s），
注释修正后为确认最终树，又重新跑了这三次。

### 定向测试（`-v`）

```text
=== RUN   TestFinalPromptRulesAppearOnce
--- PASS: TestFinalPromptRulesAppearOnce (0.02s)
=== RUN   TestPromptPrefixStableWhenUsageChanges
--- PASS: TestPromptPrefixStableWhenUsageChanges (0.14s)
=== RUN   TestFinalPromptCarriesNoPerCallStatistics
--- PASS: TestFinalPromptCarriesNoPerCallStatistics (0.10s)
=== RUN   TestPrefixFixtureCoversEveryAssemblySegment
--- PASS: TestPrefixFixtureCoversEveryAssemblySegment (0.09s)
=== RUN   TestPromptDivergesOnlyAtCurrentTimeWhenClockAdvances
--- PASS: TestPromptDivergesOnlyAtCurrentTimeWhenClockAdvances (0.09s)
=== RUN   TestMoodSegmentChangesOnlyOnStateTransition
--- PASS: TestMoodSegmentChangesOnlyOnStateTransition (0.18s)
=== RUN   TestUsageCommandWindowsAndSamples
--- PASS: TestUsageCommandWindowsAndSamples (0.09s)
=== RUN   TestUsageRuntimePromptHoldsNoNumbersWhileCommandKeepsThem
--- PASS: TestUsageRuntimePromptHoldsNoNumbersWhileCommandKeepsThem (0.10s)
```

---

## 改了哪些文件

代码提交 `a44a759`（先 commit、后写本报告）。代码改动 5 个文件、+411/-19：

```text
 services/ai/prompt_prefix_test.go | 373 ++++++++++++++++++++++++++++++++++++++
 services/ai/runtimeinfo.go        |   4 +-
 services/ai/service.go            |   2 +
 services/ai/usage.go              |  26 +--
 services/ai/usage_test.go         |  25 ++-
 5 files changed, 411 insertions(+), 19 deletions(-)
```

（过程中改过一次提交信息：初版沿用了"4437 = persona+mode 稳定头部"的说法，我在核对文件尺寸后
认定它没有证据，于是重写了这条信息，不再把未经核实的归因写进 git 历史。代码树未变。）

- `service.go` 的 2 行**只有注释**：在时间戳前标注"这是当前第一处分歧点，属 ④ 待批准"，行为未变。
- 未改：`config.yaml`、`providers.json`、`E:\canmao-rehearsal\`、B7 事务、B8 降级开关、
  B9 msg_id+seq、B11 黑名单、B12 desktop/send_file、B13 附件化与播报入历史、B14 采集与聚合口径。
- 未 push。`.local-B15/`（备份与日志）未入库。

## 不能确认 / 没做

- **没有任何真机命中率数字**。修前 22.5% 是你给的；修后要你重新 build + 部署后自己统计。
  本报告不包含任何"预计提升"。
- 只修 ① 对命中率的实际影响是 **0**（结构上自述在时间戳之后），我把这条写在最前面而不是
  等你部署后才发现。
- 4437 的构成没查清：system prompt 稳定头部只有千级 token（`work.md` 2396 B、memory 片段 604 B），
  不够 4437，很可能主要是工具 schema 在缓存前缀里。我没有真机抓包，不能断言。
- 我在 ③ 的表格里给会话类型（群/私聊）标了 B，但"群聊与私聊流量交替会让同一前缀逐请求翻转"
  是从代码推出来的，没有真机两种流量混跑的证据。
- 30 秒快照的去留没定（见 ① 末尾），删除会影响 2 处既有测试的取数方式。
- ④ 的 provider 兼容性（user 之后带 system）**没有实测**，只在方案里标为第一风险。