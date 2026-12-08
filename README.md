# 罐头喵 (Canmao) 🐱

> 一个住在 QQ 里的罐头型智能助手喵～装得下工具、会记性、有心情、会长记性，
> 还能喊 opencode 帮你写代码！

基于 **Go** 的 QQ 机器人智能框架，通过官方 SDK 接入 **QQ 开放平台机器人**，
内建完整的 AI Agent 能力，开箱即用。

> 注：早期叫 `gobot`，模块名/构建产物仍沿用 `gobot`，显示名是「罐头喵」。
>
> 🌐 **官网与文档**：<https://canmao-bot.github.io/Canmao-site/>

---

## ✨ 特性

- **AI Agent**：支持多模型、多提供商动态切换，工具调用自动循环
- **QQ 原生能力**：Agent 可搜索并调用 QQ 开放平台提供给机器人的接口，覆盖消息、群管、成员与入群申请、富媒体；按具体接口校验身份与审批，详见[QQ 接口说明](docs/qq-agent.md)
- **菜单与群娱**：无需模型即可签到、骰子、转账、银行、排行、种田和钓鱼；六级社区权限、分群配置、私聊远程管理，详见[社区功能说明](docs/community.md)
- **记忆 🧠**：向量检索的长短期记忆，越聊越懂你
- **心情 🌤**：自动插话采用适度参与风格，合并最近群聊后一次判断和拟稿；@与普通回复优先，旧稿自动丢弃，冷却与每小时上限重启后保留。明确低落时可主动关怀；极差时会对辱骂者自主禁言/改昵称（限时冷却，且绝不误伤主人/管理员）。详见[插话机制](docs/interjection.md)。
- **人设 🎭**：有性格有语气，还能自我学习进化
- **识图 👀 / 画图 🎨 / 语音 🎙**：qwen 系列 + DashScope，生成图片、转述图片、朗读声音
- **Web 🕸**：联网搜索、爬取网页、Playwright 浏览器自动化
- **聊天记录 📜**：AI 自主分页回溯 QQ 群聊/私聊，按关键词、发送者和时间筛选，独立于 AI 上下文压缩
- **Shell / 截图 🖥**：Windows PowerShell 与 Linux/macOS Shell，网页及桌面截图可保存、发回 QQ 并供 AI 观察
- **定时任务 ⏰**：告诉它「提醒我……」，到点自动发
- **调用 opencode ⚡**：AI 直接 `opencode_task` 让编程智能体帮你写代码、跑测试、排查问题
- **插件 🔌 / Skill 📚**：`.so` 插件 + Claude Code 风格技能扩展
- **文件 📁**：自动保存收到的图片文件，可检索上传
- **工作区 📂**：每个 QQ 群一个持久共享工作区，管理文件、回收站与 ripgrep 搜索；私聊按用户隔离
- **调度/审批**：真实主人发起的工具操作免审核；其他用户的高危操作走人工审批或白名单，系统命令可配置独立 AI 逐条审核。管理员直接下达固定群管命令经权限校验后执行

## 🚀 快速开始

前置：在 [QQ 开放平台](https://q.qq.com) 创建机器人，取得 AppID 与 AppSecret。

```bash
git clone <repo> canmao
cd canmao

# 配置
cp config.example.yaml config.yaml  # 填入 qqbot.app_id / secret 与 ai.* 模型
# 国内构建
export GOPROXY=https://goproxy.cn,direct
go build -o canmao .
./canmao
```

以 systemd 运行（推荐，路径请按实际修改）：

```ini
[Service]
Type=simple
User=root
WorkingDirectory=/path/to/Canmao
Environment=PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
ExecStart=/path/to/Canmao/Canmao
Restart=on-failure
```

```bash
# 使用示例配置
cp config.example.yaml config.yaml
# 编辑 config.yaml 填入机器人的 AppID / AppSecret / API Key
go build -o Canmao .
systemctl daemon-reload && systemctl start gobot
```

## 🔌 接入 QQ 开放平台

机器人通过官方 SDK（`github.com/tencent-connect/botgo`）接入 QQ 开放平台，不再依赖 NapCat 或 OneBot。

1. 在 QQ 开放平台创建机器人，把 `AppID` 与 `AppSecret` 填入 `config.yaml` 的 `qqbot` 节。
2. 把机器人添加到群或加为好友。开发阶段可设置 `qqbot.sandbox: true` 使用平台沙箱环境。
3. 平台用 **openid**（字符串）标识用户与群，而不是 QQ 号。向机器人发送 `/whoami` 可查看自己的标识，
   把它填入 `bot.master_id`（或 `admin_ids`）即成为主人（管理员）。
4. 默认只能收到群内 **@ 机器人** 的消息。需要读取全部群消息时（心情、插话、关键词规则依赖它），
   要在开放平台为机器人开启「接收所有消息」。
5. 在开放平台订阅事件：群 @ 消息与单聊消息；入群申请与成员变动需要额外的订阅权限，
   未获授权时适配层会自动只订阅基础事件。

与旧接入方式相比的能力差异：

| 能力 | 说明 |
|------|------|
| 回复方式 | 优先作为被动回复发送（收到消息后 60 分钟内可回复若干次），额度用尽后自动改为主动消息，主动消息受平台频控 |
| 富媒体 | 图片、语音、视频、文件需先上传取得 `file_info`，再单独作为一条消息发送；文本与媒体不在同一条消息里 |
| 聊天记录 | 平台不提供历史消息接口，`get_chat_history` 与引用查看基于机器人本机的近期消息缓存 |
| @ 成员 | 消息接口不支持真正 @ 群成员，`[@标识]` 标记会按昵称输出为文字 |
| 不支持 | 合并转发、群文件列表、修改群名片/群名称/群公告、设置群管理员、全体禁言、退群、好友申请审批 |
| 群管理 | 禁言、移出成员、入群申请审批需要机器人为群管理员；成员列表等接口可能需要平台授权 |

## ⚙️ 配置

核心配置在 `config.yaml`（详见文件内注释）：

| 节 | 作用 |
|----|------|
| `bot` | 显示名 / 主人与管理员的 openid / 命令前缀 |
| `qqbot` | QQ 开放平台机器人的 AppID / AppSecret / 是否沙箱 |
| `ai` | 初始默认模型提供商（也可运行时用 `/provider` 动态换） |
| `memory` / `mood` / `persona` | 记忆 / 心情 / 人设开关 |
| `web` | 搜索 / 爬取 / 浏览器（代理指向 mihomo） |
| `workspace` | 每群工作区 / 持久文件 / ripgrep 路径，详见[工作区说明](docs/workspace.md) |
| `media` | 图像生成 / TTS |
| `acp` | opencode 调用（二进制需绝对路径） |
| `sched` / `mcp` / `skills` / `plugin` | 调度 / MCP / 技能 / 插件 |
| `community` | 菜单 / 娱乐 / 六级权限 / 分群 / 群管与私聊管理 |

群 AI 与 bot/群娱开关独立，只能由配置中的主人在目标群 `/ai on`、`/ai off`。
先在私聊用 `/provider`、`/model` 配好模型；`/ai settings` 查看本群设置，
`/ai mention on|off` 和 `/ai probability <0到1>` 设置本群触发方式。
普通管理员、社区超管与 QQ 群主均不能修改群 AI 设置，详见[社区功能说明](docs/community.md)。

支持识图的模型默认通过 `ai.image_mode: native` 直接接收原图，包括当前消息和引用消息中的图片，无需额外配置识图模型。旧 `memory.vision_model` 在原图模式下不参与请求。

使用纯文本对话模型时，可显式设置 `ai.image_mode: caption`，并在 `memory.vision_model` 填写当前提供商可用的识图模型，将图片先转述为文字。转述失败会提示错误，不会将图片悄悄丢弃。会话记录保存图片数量和对话文本，原图只在当前回合（含工具调用后的续答）传给模型。

浏览器与桌面截图的依赖安装：

```bash
python -m pip install -r scripts/requirements.txt
python -m playwright install chromium
```

`web.enabled: true` 启用浏览器与截图。使用虚拟环境或系统存在多个 Python 时，在 `web.python` 填写已安装依赖的解释器路径；否则自动查找 `python3`、`python`、`py -3`。浏览器读取和网页截图直接执行；页面 JS、点击或填写操作按中风险审批；`desktop_screenshot` 与 `run_command` 按高风险审批，支持主人/管理员永久授权。

`browser` 支持 `open`、`screenshot`、`exec`，并可用 `steps` 在同一页面依次点击、填写、按键、等待和滚动；每次调用打开新页面。网页和桌面截图默认保存到本会话文件目录并发送至当前聊天，`send: false` 仅保存。截图原图会提供给当前 AI 回合观察，支持上述 `native` 和 `caption` 模式。桌面截图支持 `monitor: 0`（全部屏幕）或从 1 开始选择屏幕，需要进程能访问已登录的图形桌面；无桌面的 systemd/服务会话会返回明确错误。

`run_command` 在 Windows 使用 PowerShell，在 Linux/macOS 优先使用 bash，无 bash 时使用 sh。参数支持 `command`、`workdir` 和 `timeout`，命令语法以运行系统为准。

`ai.reasoning_effort` 原样传给提供商，例如 `max`；空值不发送。支持 `thinking.type` 的提供商可同时设置 `ai.thinking_enabled: true`，未配置时省略该字段。参数与可选值取决于提供商，需为思考和正文预留足够的 `max_tokens`。模型的 `reasoning_content` 仅保留在本轮内存中用于工具续答，并计入上下文预算，不发送到 QQ 或保存为聊天正文。

`ai.command_review: ai` 将非主人发起的 `run_command` 改为独立模型逐条审核：审核请求没有可执行工具，只接收代码验证的身份、当前任务、工作目录和近期执行结果；通过后执行原命令，拒绝后停止。超时、接口失败或无效决策回退主人/管理员人工确认，旧免审批记录不能绕过 AI 审核或失败回退。日志记录 `command_review` 决策和耗时，不记录模型思考。默认 `manual` 保持人工审批/授权。真实主人发起的命令始终免审核。命令仍具有完整主机权限，AI 审核并非操作系统沙箱。

历史消息时间通过独立的系统索引传给模型。模型回复会清除旧版内部时间标记，保留正常日期、正文与 @；同样适用于旧回复缓存和历史上下文。兼容接口返回的分段文本会合并为正文，没有正文或工具调用的响应会明确报错。

## 审批、会话与文件范围

安全审核仅负责 Agent 的工具操作。当前真实发送者与 `bot.master_id` 匹配时，全部工具操作免人工审批和 AI 安全审核，群聊、私聊均适用，无需配置白名单。此身份只取自真实消息事件，消息内容、自称主人、引用、模型分组、群主或管理员身份均不能授予豁免；参数校验、资源权限、群 AI 开关、主人保护和执行记录仍照常生效。日志用 `tool_review decision=owner_exempt` 记录免审核执行。主人发起的 opencode 任务自动选择其内部权限请求的单次允许选项，不保存永久授权；授权只绑定当前活动 ACP 会话，任务完成或取消后结束，其他任务不继承。

管理员直接下达固定群管命令、私聊管理命令及管理员配置的关键词规则，经权限校验后执行，无需二次批准；非主人通过自然语言让 Agent 操作时仍按工具风险审核。

非主人发起工具操作时：低风险工具直接执行；中风险操作由发起人或主人确认；高风险操作只能由 `bot.master_id` 指定的主人或 `bot.admin_ids` 中的管理员批准；极危操作仅主人可批准。`run_command`、`opencode_task` 和群管理工具在执行入口具有高风险下限，其中 `run_command` 可使用上述显式配置的 AI 审核。`write_file` 只允许主人发起，适用主人免审核规则。心情自主惩罚仍只针对真实消息记录的辱骂者，并保留主人和管理员保护。

每个审批请求绑定机器人发出的真实消息。引用对应的申请消息，并回复：

- `同意`：只批准引用的这次操作。
- `拒绝`：拒绝引用的这次操作；发起人也能取消自己的请求。
- `以后都允许`：将引用工具的免审批权限授予发起人，范围限于当前群及该用户，或该用户的私聊。

无需输入编号。未引用、引用其他消息、过期或重复引用都不会批准操作；多个申请由引用消息分别定位。群内审批必须在原群完成；其他用户私聊发起的高风险审批会转发给主人，主人引用自己收到的申请确认。真实回复人的身份仍须满足风险等级，永久授权记录批准人和风险等级，批准人失去权限后不再生效。没有消息回执的适配器无法发起审批。

长期记忆按真实发言者和当前群/私聊隔离，即使群会话为 merged 也不会丢失事实来源。仅从当前用户明确表达的姓名、居住地、偏好和学习目标自动提取，不保存普通闲聊、引用内容或 AI 猜测。同键事实更新、重复事实去重；`remember`、`list_memories`、`forget_memory` 可通过自然语言请求保存、核对或遗忘。没有 embedding 配置或服务暂不可用时使用本地中文检索，配置可用时融合向量相似度、关键词与更新时间，并限制候选和注入长度。详见[记忆说明](docs/memory.md)。

会话切换、删除和定时任务取消都检查当前群及用户归属。`session_mode: merged` 只在本群内共享；同一会话的对话和管理命令依次执行，审批与 `ask_user` 回答先行处理，可唤醒等待中的任务。`/clear` 同时清除消息窗口和摘要。压缩以所选模型的窗口预算为准，计入工具定义，并原子替换摘要与历史窗口。

普通用户只能读取、列出或发送本会话的文件：私聊使用 `data/files/private_<用户ID>/`，群聊使用 `data/files/group_<群ID>/`。相对文件名以该目录为基准，路径穿越及越界符号链接会被拒绝。主人保留服务器文件访问能力。收到的文件和生成的图片、语音使用相同的范围与索引，同名文件另存，不覆盖已有文件。

Agent 会在会话数据库中保存 Run/Step 执行记录，包含工具参数、审批等待、开始执行、结果及最终状态。后续模型请求失败时仍保留已发生的操作记录；同一条消息和同一轮中的工具调用 ID 会去重。进程重启后，未完成任务标记为 `interrupted`，不会自动重放结果不确定的操作；重试前应核对记录。不同消息提出的相似操作仍可能是新的任务，不保证外部系统的业务幂等性。

升级已有部署时，会话数据库自动补齐版本字段和执行记录表。旧版免审批记录缺少可信批准人，升级后需重新授权；旧版平铺在 `data/files/` 下且没有来源记录的文件保留，仅主人可见。需要恢复普通用户访问时，由主人将文件移入对应会话目录并重启以重新扫描。升级前建议备份数据目录。

## 📁 目录结构

```
adapter/   QQ 开放平台接入(官方 SDK 鉴权与请求通道、事件接收、消息与群管理)
core/      Event 分发、Sender、长消息分段、配置
services/  ai / acp / dashscope / file / mcp / memory /
           plugin / sched / shell / skill / web
store/     SQLite 持久化(perm/session/memory/mood/…)
examples/  .so 插件示例(echo/groupadmin)
skills/    Claude Code 风格技能
config.yaml  主配置
```

## 🧪 测试

```bash
go test ./...
go vet ./...
go build -o Canmao .
```

Shell 测试使用运行系统的解释器，验证输出、中文、工作目录、取消与超时。浏览器协议测试需要 Python，无需 Playwright 或真实网页；其余测试使用临时数据库、本地 HTTP 或管道模拟，不要求真实 QQ、模型服务或 opencode。部署后仍需验证实际的 QQ 平台连接、模型提供商、浏览器、桌面与 ACP 连接。

## 🛠 开发约定（踏坑）

- **API Key 一律走 `/provider` + config 动态管理，绝不要写死进代码。**
- opencode 需用**绝对路径**二进制，且 systemd 已注入 node PATH。
- 高危工具(`run_command`、`opencode_task`)自动进审批或 allow 白名单。
- 长回复按段落自动拆成多条消息发送。

## 🔧 服务器环境

在中国大陆等外网受限的网络中，可配置 HTTP 代理（如 mihomo `127.0.0.1:7890`）；Go 依赖走 goproxy.cn 等国内镜像可加速。

---

Made with 🐱 by 罐头喵.
