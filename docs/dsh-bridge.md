# Canmao ⇄ DSH 桥接

Canmao 单向控制 DSH（DeepSeek Harness）的全部任务会话；DSH 任务轮次结束后回调唤醒 Canmao。
控制方向只有 Canmao → DSH，DSH → Canmao 只有一条「任务完成」唤醒回调。

## 组成

| 位置 | 作用 |
| --- | --- |
| `integrations/dsh-canmao-bridge/` | DSH Host 插件 bundle（`dsh-canmao-bridge`），在本机回环地址起 HTTP 服务，操作 DSH 会话，并在轮次结束时回调 Canmao |
| `services/dshbridge/` | Canmao 侧桥接服务：HTTP 客户端、唤醒回调监听、AI 工具（`dsh_*`） |
| `core/config.go` / `config.example.yaml` | `dsh_bridge` 配置节 |
| `main.go` | 装配桥接服务并注册工具 |

默认端口：DSH 桥接 `127.0.0.1:39871`，Canmao 唤醒回调 `127.0.0.1:39872`。
共享令牌文件默认 `data/dsh-bridge/token`（Canmao）与 `integrations/dsh-canmao-bridge/../../data/dsh-bridge/token`（DSH 插件，即同一个文件）；任一侧启动时若不存在会生成随机令牌，另一侧读取同一文件。DSH 插件还会把实际监听地址写到同目录 `endpoint.json`，端口漂移时 Canmao 自动改用它。

## 权限

控制 DSH 只有主人和管理员级别可用，双端校验：

1. **Canmao 侧（权威）**：每个 `dsh_*` 工具都带 `Authorize` 与回调内二次校验，按 `authority.LevelOf(bot, perm, ev, false) >= LevelSuper` 判定（主人 = `bot.master_id`；管理员 = `bot.admin_ids`、全局角色 admin/owner、群主/超管）。非主人/管理员调用直接返回无权限，不进入审批流程。
2. **DSH 侧**：`/v1/*` 全部要求 `Authorization: Bearer <共享令牌>`，并检查 `X-Canmao-Actor` 非空、`X-Canmao-Role` 只能是 `master` 或 `admin`；否则 401/403。可选 `allowedActors` 白名单可再钉死 Canmao openid。
3. 唤醒回调 `POST /v1/dsh/wake` 也校验同一个共享令牌（`callbackTokenFile` 可另配）。

## DSH 侧安装

插件包在 `integrations/dsh-canmao-bridge/`，通过 DSH 的 `plugin_manager` 安装本地目录：

```text
plugin_manager action=install_bundle target=<Canmao 目录>/integrations/dsh-canmao-bridge
```

`cordis.patch.yml` 默认配置：监听 `127.0.0.1:39871`，`defaultReasoningEffort: max`，回调 `http://127.0.0.1:39872/v1/dsh/wake`，`wakeAllSessions: false`。
可覆盖的配置项见 `integrations/dsh-canmao-bridge/README.md`（`port`、`tokenFile`、`callbackUrl`、`allowedActors`、`wakeAllSessions`、`wakeOnError` 等）。
关闭插件行即停止监听与事件观察。

## Canmao 侧配置

`config.example.yaml` 新增（`config.yaml` 不写该节时同样默认开启）：

```yaml
dsh_bridge:
  enabled: true
  listen_addr: "127.0.0.1:39872"
  dsh_url: "http://127.0.0.1:39871"
  token_file: ""
  timeout_seconds: 20
```

## 可控制的内容

- **模型与思考强度**：`provider`、`model`、`reasoning_effort`。设置模型时若未给思考强度，默认 `max`；模型不支持 `max` 时自动选它支持的最高档；显式传空串表示不指定。未知档位会报错并列出可用档位。每次选择都经 `ctx.llm.resolveCallConfig` 校验后写入 `agent.model.select()`。
- **团队协作**：`team_enabled` → `ctx.agentTeams.setEnabled()`（仅根会话可切）。
- **权限范围**：`permission_preset`（沙箱+审批策略，如 `workspace-write` / `danger-full-access`）或 `approval_policy`（`ask`/`never`）。
- **会话操作**：新建（`cwd`/`workspace_id`/`agent_preset`/`title`/`prompt`）、发提示词（`queue`/`steer`）、取消当前轮、等待空闲并取最近输出、列出全部会话与模型目录。
- 通过桥接创建、发提示词或控制的会话会被标记为 watched（`watch: false` 可关）。

## AI 工具

`dsh_list_sessions`、`dsh_get_session`、`dsh_list_models`、`dsh_control_session`、`dsh_create_session`、`dsh_prompt_session`、`dsh_cancel_session`、`dsh_wait_session`、`dsh_bridge_status`。
所有工具均只对主人/管理员开放。

## 唤醒 Canmao

DSH 插件监听 `session/event`：

- `assistant/message` 累积当前轮文本；
- `turn/end` 时若会话 watched（或 `wakeAllSessions`）且不是 subagent 会话，在队列清空后向 `callbackUrl` POST `dsh.task.completed`，带 `sessionId`、`title`、`cwd`、`status`（`completed`/`error`/`aborted`/…）、`turn`、`output`（最多 8000 字）。
- 回调最多重试 3 次；Canmao 的 `/v1/dsh/wake` 立即 200 并在后台唤醒。

Canmao 侧维护 `data/dsh-bridge/links.json`（DSH 会话 → Canmao 会话/作用域/发起人）。收到回调后按关联找到父会话，用 `RunHookTurn` 注入一条后台任务事件并跑一轮；`Announce: true`，保留全部工具（包括发言类工具），由 AI 自主决定是否发言。找不到关联时回退到主人的私聊会话。同一 `sessionId+turn+status` 15 分钟内去重。

## 验证

```text
go build ./...
go vet ./...
go test ./... -count=1
```

`services/dshbridge` 的测试覆盖：令牌创建复用、鉴权与角色头、endpoint.json 发现、API 错误透传、主人/管理员/普通用户门禁、建会话关联持久化、唤醒回调（含去重、错误令牌、回退主人私聊、事件映射与截断）。

DSH 侧实机验证（2026-01-01，DSH 0.2.3-alpha.2）：`/v1/health`、`/v1/sessions`、`/v1/models` 正常；错误令牌 401，非 master/admin 角色 403；经桥接创建会话默认 `reasoningEffort=max`；切换模型/思考强度/团队协作/权限预设生效；`prompt` + `wait` 得到输出 `OK`，并收到 `status=completed` 的唤醒回调。
