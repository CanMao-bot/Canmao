# TASK-B1：提示词外置 + 工作/代码双模式（会话内可切换）

先读：`AGENTS.md`（执行纪律 + QQ 真机事实）、`docs/qq-realdevice-probe.md`、
`prompts/vendor/codex/NOTICE.md`（**许可要求，必须照做**）。

## 目标
把现在硬编码的系统提示词改成**文件驱动**，支持两种模式，人和模型都能切，会话内切换且不丢历史。

## 一、提示词外置（不许再硬编码在 Go 里）

```
prompts/
├── work.md          # 默认模式：罐头喵人格 + QQ 场景纪律
├── code.md          # 代码模式：基线来自 vendor/codex，必须做本地化改写
└── fragments/       # 可选片段（按开关拼接）
    ├── memory.md    # 记忆使用纪律
    └── subagent.md  # 子代理存在时的说明（B4 之前可留空占位）
```

- 加载用现成的 `fsnotify` 做**热加载**（依赖已在 go.mod），改文件不用重启进程。
  热加载要有防抖（≥1s），并保证并发下读到的是一致的整份内容（原子替换）。
- 文件缺失/为空时必须**回退到内置兜底提示词**并打 WARN，不许让 bot 变成没有系统提示词。

## 二、`code.md` 的写法（有硬性要求）

基线 = `prompts/vendor/codex/gpt-5.2-codex_prompt.md`（80 行那份）。
**不许直接复制粘贴就完事**，必须完成下列本地化，否则算没做：

1. 去掉 Codex CLI 身份自称（"You are Codex, based on GPT-5..."），改成罐头喵的代码模式身份。
2. 把工具名换成 Canmao **真实存在**的工具：
   `run_command`、`read_file`/`write_file`/`list_directory`、`opencode_task`、web/浏览器、截图等。
   **先 `git grep NewTool` 把工具清单抄下来核对**，提示词里出现不存在的工具名 = 失败。
3. `apply_patch`、`update_plan` 这类 Codex 专有工具，Canmao 没有 → 要么改成等价做法（如用 write_file /
   `opencode_task` 委派），要么删掉该段，**不许留幻觉工具**。
4. 加一段**输出预算（关键）**：最终回答是要发到 QQ 群的，禁止输出长篇 diff、整段文件内容、
   数百行日志。要求：改动用"文件:行号 + 一句话"概述，日志只贴关键 3-5 行，长内容写进工作区文件并给路径。
5. 保留基线里真正有价值的约束：改动前先读代码、最小 diff、不顺手重构、改完要跑测试并如实报告结果。
6. 在 `prompts/vendor/codex/NOTICE.md` 的「派生记录」里补上：参考了哪份、改了哪些段落（Apache-2.0 §4(b) 要求标注变更）。

## 三、模式系统与切换

1. `core/config.go` 增加：`ai.mode_default`（`work`|`code`，默认 `work`）、`ai.mode_locked`（锁定某群不许切）。
2. `store/session` 增加每会话 `mode` 字段，**重启后保留**；未设置时用 `mode_default`。
3. 拼接顺序（在 `services/ai/context.go`）：
   `persona(人设)` → `mode(work|code)` → `fragments(按开关)` → `runtime(时间/群信息/成员/心情)` → `memory 注入`
   —— 动态信息必须排在模式段**之后**，避免模式文本把时间戳/群规盖掉。
4. 切换入口三个都要有：
   - `/mode`（查看当前 + 列出可用）、`/mode code`、`/mode work`（受 `mode_locked` 约束）
   - 工具 `switch_mode{mode, reason}`：**允许模型自己切**，但要求
     ① 返回值里带旧模式，便于审计；② 切换事件写入会话日志；
     ③ **切换后必须在回复里用一句话告知用户**（行为可预测性）；
     ④ `mode_locked` 的群里该工具直接拒绝。
   - 配置默认值（如上）
5. 模式差异要真实生效，不只是提示词不同：
   - `code` 模式：临时放宽 `run_command`（仍走既有审批/白名单，不许绕过 `store/allow` 与 `command_review`）；
     关闭心情插话与主动搭话（干活时别在群里闲聊）。
   - `work` 模式：保持现有行为不变。
6. 切换成功要有可见反馈（QQ 场景必须），例如「已切到代码模式：现在优先跑构建/测试，闲聊自动静音」。

## 四、测试（必须做，`go test ./...` 不能新增失败）

- 提示词拼装顺序：断言最终 prompt 里 runtime 段出现在 mode 段之后（可用带标记的假文件）。
- 热加载：写临时文件 → 改内容 → 断言在防抖窗口后拿到新内容，且**没有读到半截内容**。
- 文件缺失 → 回退兜底并产生 WARN 记录。
- `/mode` 命令：切换、查询、锁定群被拒、非法值。
- `switch_mode` 工具：锁定群被拒；成功后 session.mode 落库；重启加载后仍保留（模拟重载）。
- code 模式下心情插话被关闭（断言插话入口被跳过）。
- **回归**：`work` 模式下的提示词与改动前语义一致（防止把默认行为改掉）。

## 五、禁止
- 不许真连 QQ、不许发真消息。
- 不许改 `config.yaml`（含凭据），改默认值请改 `config.example.yaml` 并在报告里说明。
- 不许提交 `.local.*`、`data/`、`prompts/**` 之外的运行时产物；**`prompts/*.md` 要提交**，
  `prompts/vendor/codex/**` 也要提交（含 NOTICE.md 与 LICENSE-APACHE.txt，这是许可要求）。
- 不许删/弱化既有断言；需要换契约要像 A2a 那样在报告里说明理由。
- 不许 `git push`。按能力拆 2~3 个 commit（提示词外置 / 模式系统 / 工具与命令），先出 commit 再写报告。

## 六、交付
1. 上述改动 + commits（给 hash）。
2. 复跑并贴原文：`go build ./...`、`go vet ./...`、`go test ./...`（若 `services/web` 仍因
   python3 桩失败，注明即可，那是 A2c 的范围，别顺手修）。
3. `docs/B1-REPORT.md`（UTF-8，禁止 PowerShell `>` 重定向）：
   含 `git grep NewTool` 得到的真实工具清单、code.md 相对基线的改动摘要、以及 §10 自检清单。
