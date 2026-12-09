# 罐头喵 (Canmao) — QQ bot 智能框架

基于 Go 的 QQ 机器人框架(原名 gobot，模块名仍为 `gobot`)，通过官方 SDK 接入 QQ 开放平台机器人，内建 AI Agent(工具调用)、记忆、心情、人设、Web/浏览器、图像生成、TTS、调度、插件、Skill 与 opencode 调用(ACP) 等能力。

## 构建与运行

- Go 1.25.5；模块名 `gobot`；main 入口 `main.go`。
- 构建：`export GOPROXY=https://goproxy.cn,direct && go build -o Canmao .`
- 测试：`go test ./...`
- 运行：systemd 服务 `gobot.service`。改代码后需 `go build` 再 `systemctl restart gobot`。
- systemd 服务路径 `/etc/systemd/system/gobot.service`。已注入 node PATH 供 opencode 使用。
- 依赖：`gorilla/websocket`、`mark3labs/mcp-go`、`yaml.v3`、`modernc.org/sqlite`(纯 Go，无需 CGO)。

## 目录结构

- `adapter/` — QQ 开放平台接入：官方 SDK(`github.com/tencent-connect/botgo`)负责鉴权与请求通道，本包实现 WebSocket 事件接收、消息/富媒体发送与群管理。
- `core/` — 核心：`bot.go`(Event 分发、Sender、长消息分段、能力接口)、`config.go`(全部配置)、`event.go`(平台无关的事件)、`qq_actions.go`(平台接口清单，适配层与 AI 工具共用)。
- `services/` — 各能力服务（main.go 中逐块装配）：
  - `ai/` — AI Agent 核心(service.go runAgent 循环)、`client.go`(LLM)、`models.go`(多 provider 注册表)、工具、`approval.go`(审批)、`ask.go`(ask_user)、`mood.go`、`persona.go`、`context.go`(上下文压缩)、`vision.go`(识图)、`help.go`、`commands.go`、`acp_tool.go`(opencode_task)。
  - `acp/` — ACP 客户端，spawn `opencode acp` 子进程走 stdio JSON-RPC。
  - `dashscope/` — 图像生成(qwen-image-2.0) + TTS(qwen3-tts-flash)。
  - `file/` — 文件保存/上传 + read_file/write_file/list_directory 工具。
  - `groupreq/` — 入群申请管理（bot 是群管理时群内发申请卡片，引用回复“同意”或“拒绝 [理由]”，`/入群申请` 重发卡片）。
  - `mcp/` — MCP 客户端（stdio 传输，mcp-go）。
  - `memory/` — 长期记忆（按真实用户和会话隔离，关键词/向量混合召回，事实更新与遗忘）。
  - `plugin/` + `pluginapi/` — .so 插件加载。示例在 `examples/`。
  - `sched/` — 定时任务。
  - `shell/` — `run_command` 系统命令工具。
  - `skill/` + `skills/` — Claude Code 风格 SKILL.md 技能。
  - `web/` — 搜索(DuckDuckGo)/爬取(readability)/浏览器(Playwright `scripts/browser.py`)。
- `store/` — SQLite 持久化：`perm`、`session`、`memory`、`mood`、`persona`、`provider`、`group`、`sched`、`allow`。
- `config.yaml` — 主配置；`data/` — 运行时数据。

## 配置要点（config.example.yaml）

- `qqbot.app_id` / `secret` 为 QQ 开放平台机器人的凭据，`qqbot.sandbox` 使用沙箱环境。本地部署请复制为 `config.yaml` 并填入真实值，**config.yaml 不提交**。
- `bot.master_id` 最高权限、`admin_ids` 管理员，填**用户 openid**(字符串)，不是 QQ 号；用户向机器人发 `/whoami` 可查看自己的标识。
- `ai.*` 为初始默认 provider；运行期可用 `/provider` 命令动态增删/切换（存 `data/providers.json`）。
- `memory`、`mood`、`persona`、`web`、`sched`、`media`、`acp`、`mcp`、`skills`、`plugin` 均为对应功能开关。
- `web.proxy` 指向 HTTP/SOCKS5 代理（外网受限环境访问国外网站需要，个人环境自行配置）。

## 工程取舍原则（主人拍板）

- **不追求极简**：不为了少依赖、少代码、小体积牺牲架构与性能。依赖数量、二进制大小、代码量不设限。
- **架构合理 + 性能合理即可**：评估方案时以此为唯一标准。需要引第三方依赖（如 fsnotify 热重载、更重的存储引擎）时直接引，不必为了「零依赖风格」绕路或削功能。

## 关键约定与踏坑

- **API Key 都可通过 `/provider` 与 config 增删改**：千万别写死在代码里。所有外部模型(LLM/embedding/图像/TTS)走 OpenAI 兼容 `/compatible-mode/v1` 接口。
- **工具注册**：AI 工具用 `NewTool(name, desc, params, required, handler)` 创建，`AddTool()` 注入。真实主人发起的工具操作免人工和 AI 审核；其他用户的 `RiskHigh` 工具需人工审批或进 allow 白名单，`run_command` 可按 `ai.command_review: ai` 独立审核。
- **审批不可冒充**：`executeTool` 只在当前真实 `ev.UserID != ""` 且匹配 `bot.master_id` 时免审核；其他用户的群管理工具保留硬编码风险下限和审批，提示词注入/自称主人无法豁免；`canApprove` 校验真实 `ev.UserID`。免审核不跳过参数、资源权限、群 AI 开关和执行记录。心情自主惩罚(`mood.go MaybePunishAggressor`)只针对代码记录的 `ev.UserID` 辱骂者，禁止改为 AI 猜测目标。保留 `ownerIdentityTxt` 防误伤主人。
- **安全审核范围**：安全审核只负责 Agent 的工具操作。管理员直接下达固定命令、私聊管理命令和管理员配置的关键词规则，经身份与权限校验后执行，不额外审批；管理员通过自然语言要求 Agent 执行操作仍走工具审批。入群、好友申请的业务确认与 Agent 安全审核独立。
- **opencode 必须用绝对路径**：systemd root 环境无 nvm PATH；`acp.binary` 指向 `opencode.exe` 完整路径，且服务已注入 node PATH。
- **插件热加载**：插件桥监听插件目录(fsnotify)，`.so` 变动自动重载；也可在 QQ 发 `/plugin reload`(主人/管理员)。**硬约束**：Go 的 `plugin.Open` 对同路径有进程级缓存且 `.so` 无法卸载——更新插件必须换新文件名(如 `echo.v2.so`)，旧版本代码驻留内存至进程重启；删除 `.so` 即下线插件。插件 `Init`/`Setup` 需可重入(热加载会再次调用)。相关实现：`services/plugin/service.go` 的 `ReloadFrom`/`swapPlugins`/`StartWatcher`，工具替换走 `ai.Service.ReplaceToolsByPrefix`(按 `插件名_` 前缀幂等替换)。
- **新增服务**：在 `main.go` 装配 + `core/config.go` 加配置节 + 相应 `services/*` 包。改完务必 `go build` 验证。
- **平台标识是字符串**：用户与群用 openid 标识，`core.Event` 的 `UserID`/`GroupID`/`MessageID` 都是 string，“无群/无用户”用空串表示。不要把它们当数字运算或与 0 比较；写代码和测试时用字符串字面量。
- **消息收发约束**：回复优先作为被动消息发送(锚定最近一条入站消息，60 分钟有效、递增 `msg_seq`)，额度用尽后自动降级为主动消息(受平台频控)。文本与图片/语音/文件不在同一条消息里，富媒体先上传取 `file_info` 再单独发送；长回复按段落拆成多条。平台不支持合并转发、按 ID 取历史消息、修改群名片/群名/公告、设置群管理员、全体禁言、退群、好友申请审批——不要再添加依赖这些能力的功能。
- **事件订阅**：默认只能收到群内 @ 机器人 的消息；「接收所有消息」、成员与入群申请事件需在开放平台开通，未获授权时适配层自动只订阅基础事件。被 @ 的判断依赖机器人在群内的成员标识(后台缓存)，事件上的 `Mentioned` 字段优先。
- **接口清单单一来源**：Agent 的 `qq_list_actions`/`qq_describe_action`/`qq_call_api` 与适配层共用 `core.QQActions`；新增平台接口时在清单里补全路径与参数并在适配层实现，清单外名称一律按未知接口处理。错误通过 `*adapter.APIError` 携带平台 `err_code`。
- **存储迁移**：旧的 SQLite 表以整数 QQ 号记录身份，现改为文本。各存储包初始化时用 `store/schema` 检测并重建旧表(保留数据，把表示“无”的 0 改为空串)；新增带标识列的表时同样接入。旧数据无法对应到 openid，属于原 QQ 号的记忆、权限和会话不会被新身份继承。
- **Session 模式**：`session_mode: merged` 群内全群共享上下文；`separate` 按用户。
- 测试文件与源码同目录（`*.test.go`）。

## 开源提交/推送规范（重要）

本项目用于**开源**，任何改动都必须是干净的、可公开的：

1. **绝不 commit/push 敏感信息**：API Key、token、QQ 号、密码、代理地址一律不进仓库，也不进 import、硬编码、字符串、注释或 agent 记忆。用环境变量、运行时配置或占位符（`YOUR_*`）。
2. **config.yaml 始终不提交**：只提交 `config.example.yaml`（占位符版）。本地配置用 `.gitignore` 忽略。
3. **不提交运行时数据**：`data/`（数据库/记忆/会话/文件）不进仓库。
4. push 前自查：`git diff --check`、扫描 `git grep -niE 'sk-|token|api_key|master_id|self_id|password|secret'`（去除合法占位符后必须为空）。
5. 本文件、README 中的路径一律用通用占位（`/path/to/Canmao`），不用本机绝对路径。
6. 若发现历史提交已含密钥：用 `git filter-repo`/`git rebase` 清除并轮换密钥。

## 服务器（运行环境）

> 本文件为开源副本，服务器细节如需保留请放入未提交的个人笔记（如 `.local.NOTES`），勿写入仓库。
- Go 模块走 goproxy.cn；如外网受限可用代理（个人环境自行配置）。

## 执行纪律（给干活 agent 的硬规矩 · 违反即返工）

> 这一节是给执行方（AI agent）看的，不是给人看的。规则刻意写得死，因为它要防的是"能力够但爱偷懒"的行为。
> 验收方（小炎）会**自己复跑**所有命令，报告写得再漂亮也不算数。

### 1. 四步铁律：读 → 改 → 跑 → 报
- **读**：动手前先读完任务书 + 相关源文件。没读过就改，视为无效改动。
- **改**：只改任务书范围内的文件。
- **跑**：改完必须真的执行验收命令。**改完没跑 = 没做完。**
- **报**：报告只贴真实输出（见 §3）。

### 2. 范围纪律
- 任务书没要求的事**不做**。想改别处 → 写进报告"建议"章节，不许动手。
- 顺手重构、顺手清理、"反正都到这儿了"= 违规。
- 不许新增依赖，除非任务书明说允许。

### 3. 证据格式（强制）
- 每条验收命令必须给出：**命令行原文 + 退出码 + 输出原文**（可截断，不许改写）。
- 禁止出现："应该可以 / 理论上 / 预计能过 / 我本地跑不了所以应该没问题 / 已确保正确"。
- 跑不了的命令，必须写"未执行 + 原因"，不许留空糊弄。

### 4. 测试纪律（重点防偷懒）
- **不许为了让测试变绿而修改测试的期望值**。若确信测试本身错了，必须在报告里写明：哪一行、为什么错、依据是什么（官方文档/实测输出片段）。
- 不许删除测试、注释掉测试、加 `t.Skip`、把断言改松（`==` 改 `>=`、精确匹配改包含匹配）。
- 不许用 `panic`/`os.Exit` 掩盖错误，不许 `_ = err` 吞错误。
- 新增功能必须同时新增测试；纯改动无测试视为未完成。
- 错误处理：`err` 必须向上传递或明确记录，不许静默 `return nil`。

### 5. 卡壳处理
- 同一条命令/同一个错误**连续失败 3 次**，立即停止尝试，写报告说明：试过什么、报错是什么、你怀疑的原因、需要对方提供什么（凭证/权限/环境信息）。
- 不许自己换第 4 种野路子绕过（例如：改配置关掉校验、跳过某步、换个等价实现糊过去）。
- 不许伪造成功。没做就是没做，写"未做"不扣分，编造会被整批退回。

### 6. 提交与回滚
- 一个任务一个 commit（除非任务书另有要求），message 写清"为什么"，不只写"做了什么"。
- **不许 `git push`**，除非任务书明说。
- 不许 `git reset --hard` / `checkout -- .` 丢弃不属于你的改动；工作树里别人的未提交改动一律不碰。
- 破坏性操作（删文件、改数据库、改线上服务）必须先说明并等确认。

### 7. Go 项目特定
- 必须全绿：`go build ./...`、`go vet ./...`、`go test ./...`。
- 保持纯 Go：不许引入需要 CGO 的依赖（现用 `modernc.org/sqlite`）。
- 国内构建：`GOPROXY=https://goproxy.cn,direct`。
- 工具注册统一走 `NewTool(...) + AddTool()`，不许另造注册方式。

### 8. 安全红线
- 密钥/凭据**绝不**写进代码、测试、日志、报告、commit message。
- 不许修改 `config.yaml`（含真实凭据）；改默认值请改 `config.example.yaml`。
- 未经任务书明确允许，不许真连 QQ 开放平台或发真实消息。
- 不许在日志里打印用户隐私（QQ 号、openid 之外的个人信息）。

### 9. 报告模板（照抄结构填写）
```
## 做了什么
（3-8 行，逐条对应任务书条目）

## 验收命令输出
$ go build ./...
exit=0
<原文>

$ go vet ./...
...

## 改的文件
- path（+x/-y）：一句话说明为什么改

## 未完成 / 卡住
- 明确列出，写清需要什么

## 建议（不在本次范围内）
- ...
```

### 10. 自检清单（报告末尾逐条回答 是/否）
1. 我是否**自己跑过**全部验收命令？
2. 有没有任何一处输出是我推测而非实测的？
3. 有没有改任务书范围外的文件？
4. 有没有删/弱化任何断言？
5. 报告里出现的每个数字/文件名是否都真实存在？
## QQ 开放平台真机事实（2026-12-08 实测，优先级高于文档摘录）

- **按钮结构是 `keyboard.content.row_btns[].btns[]`**；写成 `rows/buttons` 会被拒：`40011000 请求数据异常`。
- **`msg_seq` 对同一 `msg_id` 必须严格递增**；退回旧值报 `40054005 消息被去重，请检查请求msgseq`。
  所以计数器按 `msg_id` 维度记账，且 **不要**把 40054005 当网络错误重试。
- 群若设成全量推送，未 @ 的闲聊也会推 `GROUP_MESSAGE_CREATE`，且**正文保留 `<@openid>`**；
  判定被 @ 只能用 `mentions[].is_you`，`mentions` 可能是空数组或整键缺失。
- openid/group_openid **按 app 隔离**，跨 bot 不可复用（详见 `docs/qq-realdevice-probe.md`）。
- **Windows 上 `python3` 可能是微软商店别名桩**：`LookPath` 能找到，但执行返回 9009 并提示 "Python was not found"。凡是要外部进程的地方（Python/Node/ffmpeg/opencode）都不能只信 LookPath，必须实际探测退出码。- **群文件可直传大体积**：实测 `file_type=4` 用 `file_data` 传 base64 8MB（原始 6MB）返回 200，所以"二进制直传上限 5MB"的说法在群文件场景不成立；分片是可选优化，不是强制前置。
- **`GET /v2/groups/{gid}/bot_state` 返回 `allow_proactive_msg` 与 `recv_msg_setting`**：启动自检要查这两项，别靠事件类型猜群是"仅@推送"还是"全量推送"，也别断言主动消息不可用。
- `GET /v2/groups/{gid}/info` 与 `bot_state` 实测**无需内邀**（都 200），别用 `11253` 当理由跳过实现。- **`file_data` 直传实测上限在 12~16MB 之间，超限是 TCP 连接被强制关闭（10054），不是 HTTP 错误码**；吞吐实测约 0.37 MB/s（12MB 用 32 秒）。所以上传必须**客户端预检体积并提前改走分片/URL**，不能等失败再降级（拿不到错误码），且大文件要独立的长超时与进度反馈。
- 入群申请正确路径是 `GET /v2/groups/{gid}/join_request_list`；`me_join_approvals` 会 404/`11001 不支持的调用`。禁言配置 `restrict_chat_setting` 实测**无需内邀**（200）。
- 本群实测**主动消息与 `msg_type=7` 主动投递都返回 200**（`allow_proactive_msg:true`）→ "先回执、后台干活、完成后主动推送结果"这条链路成立，是长任务的正解。- **按钮（keyboard）实测：报文 HTTP 200 但手机上不渲染**（2026-12-09，同群同 bot 三选一对拍）。平台对无权限/未知字段是静默忽略，**所以 200 不等于功能可用**；按钮很可能需要后台配置消息模板。另外本仓库当前只订阅 intents `1<<25`(+`1<<24`)，未订阅 `1<<26` INTERACTION，adapter 也没有 `INTERACTION_CREATE` 处理 —— 按钮要真用得上，得订阅+处理+ack 三处一起补。- **QQ `msg_type=2` markdown 实测可用**（2026-12-09 截图核实）：标题/粗体/引用/行内代码/列表/链接都真渲染。但**外链图片不渲染**（只剩 alt），所以图文混排做不到同一条；`msg_type=7` 富媒体上传报 40034002(PNG)/40011000(JPG) 而 `send_file` 发图正常 —— 两条路结果不同，别笼统下结论。表格/围栏代码块/删除线/有序列表**仍未在 md 通道实测**。详见 `docs/qq-realdevice-probe.md` §12。
- **中间播报禁止吐工具日志**：实测出现过正文 `[本轮工具执行记录] qq_send_message [succeeded]: 消息已发送到当前会话。` —— 播报要说人话，不许出现工具名、状态串、"消息已发送"这类自指空转。
