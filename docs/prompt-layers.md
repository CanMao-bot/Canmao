# 提示词分层与 `ai.system_prompt` 的边界

B8 之后，最终 system prompt 由四层按固定顺序拼成，每层职责单一，**同一条规则只允许出现一次**。

| 顺序 | 层 | 来源 | 只负责 | 不负责 |
|---|---|---|---|---|
| 1 | persona | `persona.base` / `store/persona`（`/persona` 或自我优化） | 身份、称呼、性格、语气 | 工具用法、审批、输出格式；历史 `persona.rules` 不再注入（首次 WARN） |
| 2 | 身份与语气覆盖（可选） | `config.yaml` 的 `ai.system_prompt` | 覆盖名字/自称/说话风格 | 工作方式、安全规则 |
| 3 | 模式纪律 | `prompts/work.md`、`prompts/code.md`（可热加载） | 工作方式、时间、长内容、输出渲染、QQ 场景 | 权限判定、审批豁免、安全边界 |
| 4 | 运行时与安全 | `runtimeSystemPrompt()`（程序生成） | 身份标识、时间、主人/管理员、**安全规则**、当前心情、运行时自述 | 人设与说话风格 |

## `ai.system_prompt` 能写什么

只写"你是谁、怎么说话"，例如：

```yaml
ai:
  system_prompt: |
    你是运行在 QQ 里的助手，中文回答，语气自然。
```

- 留空是最省心的选择：完全使用 persona。
- 与 persona 同时配置时，该字段是 persona 的**覆盖**，会排在 persona 之后注入；
  启动日志会 WARN 提醒这层覆盖关系。
- 该字段不再承载工作方式、工具、审批、输出格式、安全规则。

## 旧配置的兼容策略

历史部署里这个字段常被写成一大段规则。B8 采用**启动 WARN + 忽略规则行**，不做自动迁移：

- 逐行识别规则特征（`ask_user`、工具、审批、审核、权限、绕过、工作方式、Markdown、
  纯文本、步骤等），命中的行不注入最终 prompt；
- 被忽略的行数与内容会以 WARN 打印（截断到 300 字），不会静默丢弃；
- 身份/语气行保留，所以"名字叫小炎"这类内容不会丢。

**为什么选 WARN 而不是自动迁移到 persona**：自动改写用户持久化的 persona 是有副作用的写操作，
且旧文本里的规则与 persona 的语气描述混在一起，机器无法可靠拆分；迁移错了会污染人设，
而且难以回滚。WARN 保留原配置、行为可预测，用户按提示把规则搬到 `prompts/work.md` 即可。

## 防回归

`services/ai/prompt_layers_test.go` 里有两条锁：

1. `TestNarrowSystemPromptKeepsIdentityDropsRules`：旧字段只保留身份/语气，规则行被识别。
2. `TestFinalPromptRulesAppearOnce`：用**旧配置 + persona + shipped prompts** 构造最终 prompt，
   断言 `ask_user`、`免人工审批`、`QQ Markdown`、`自称主人` 四个关键规则各出现 **1 次**；
   code 模式同样检查后三条。
3. `TestSecurityClausesLiveOnceInFinalPrompt`：安全条款在最终 prompt 里恰好一份，且不再留在 `work.md`。