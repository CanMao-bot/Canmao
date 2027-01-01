# B20 报告：群主 = 超管同权，并接入完整 AI 模块

## 做了什么

1. **统一等级源**：新增 `services/authority`，固定六级 `成员0 / QQ管理20 / 后台30 / QQ群主40 / 超管50 / 主人60`。AI 层 `levelOf` 只调用 `authority.LevelOf`；QQ 群主由 `GetGroupMemberInfo` 实时查询后按产品规则提升为 `levelSuper(50)`，与 `bot.admin_ids` 命中逐位相等。AI 层已无 `role == "admin"` / `role != "admin"` 比较（静态核验见下）。`community` 的等级函数也改用同一组常量与 `RoleLevel`，不再各写数字。
2. **能力开放**：`/models` `/model`（含用户组模型）、`/ai on|off|mention|probability|settings|reset`、`/bot`、`/sched`、`spawn_subagent` 的 `prompt_text`/`prompt_file`/`model`/`thinking`、跨群 `get_chat_history`、记忆工具、`/plugin reload`、`RiskHigh` 审批，均按 `levelSuper` 判定。帮助文本拆出「群主/超管命令」分档并按权限渲染。
3. **四项仍主人专属**：`/provider`、工具免审批、工作区外文件访问、`RiskCritical` 审批。新增 `privilege.owner_*` 四个配置项，全部默认 `false`，并在 `commands.go`、`executor.go`、`acp_tool.go`、`file/access.go`、`approval.go` 真实接线；默认行为与改动前一致。
4. **安全可观测**：群主身份每次实时查，不缓存成永久授权；首次提权打 `[authority] owner_elevated ... source=owner`；`bot.admin_ids` 为空时额外打 `owner_privilege_notice ... 该用户现拥有超管权限`。
5. **边界收紧**：群管工具与 `qq_call_api` 的处置目标新增实时身份保护，主人/群主/QQ 管理/配置管理员不可被禁言或移出；心情惩罚不再误伤群主/群管理。`community/moderation.go` 的主人保护与同级保护原样保留。
6. **群 AI 授权落库**：新增 `perm.ConfigureGroupAIAs` 供已授权非主人写入，`enabled_by` 仍绑定配置主人（主人变更后旧授权继续失效），`group_ai_audit.actor_id` 记录真实操作者；原 `ConfigureGroupAI` 的“仅主人”硬校验与测试保留。

## 验收命令输出

```
$ go build ./...
exit=0
(无输出)

$ go vet ./...
exit=0
(无输出)
```

`go test ./... -count=1` 连跑 3 次，均为 exit=0，无 FAIL。第 1 次原文：

```
?   	gobot	[no test files]
ok  	gobot/adapter	2.789s
ok  	gobot/core	0.123s
?   	gobot/pluginapi	[no test files]
ok  	gobot/services/acp	0.077s
ok  	gobot/services/ai	27.663s
?   	gobot/services/authority	[no test files]
ok  	gobot/services/autonote	1.287s
ok  	gobot/services/community	4.357s
?   	gobot/services/dashscope	[no test files]
ok  	gobot/services/file	1.869s
ok  	gobot/services/groupreq	0.974s
?   	gobot/services/mcp	[no test files]
ok  	gobot/services/memory	1.009s
ok  	gobot/services/plugin	0.181s
ok  	gobot/services/sched	0.202s
ok  	gobot/services/shell	5.930s
?   	gobot/services/skill	[no test files]
ok  	gobot/services/subagent	0.152s
ok  	gobot/services/web	2.102s
ok  	gobot/services/workspace	0.124s
?   	gobot/store/allow	[no test files]
ok  	gobot/store/community	1.244s
?   	gobot/store/group	[no test files]
ok  	gobot/store/memfile	2.905s
ok  	gobot/store/memory	0.313s
ok  	gobot/store/mood	0.058s
?   	gobot/store/notewm	[no test files]
ok  	gobot/store/perm	0.665s
?   	gobot/store/persona	[no test files]
?   	gobot/store/provider	[no test files]
?   	gobot/store/sched	[no test files]
ok  	gobot/store/schema	0.162s
ok  	gobot/store/session	1.673s
ok  	gobot/store/usage	0.794s
ok  	gobot/store/workspace	0.053s
ok  	gobot/tools/b11mdprobe	0.031s
?   	gobot/tools/b5stress	[no test files]
ok  	gobot/tools/testpolicy	0.154s
```

第 2、3 次逐包输出同为 `ok`（仅耗时不同），无 FAIL、无 SKIP。

## 静态核验（有原文）

```
$ git grep -n "role == \"admin\"\|role != \"admin\"\|== \"owner\"\|!= \"owner\"" -- services/ai
NO_AI_ROLE_COMPARISON

$ git grep -n "func (s \*Service) levelOf\|func LevelOf\|func RoleLevel\|func FetchGroupRole"
services/ai/help.go:33:func (s *Service) levelOf(bot *core.Bot, ev *core.Event, isMaster bool) userLevel {
services/authority/authority.go:43:func RoleLevel(role string) int {
services/authority/authority.go:58:func FetchGroupRole(bot *core.Bot, groupID, userID string) (string, bool) {
services/authority/authority.go:80:func LevelOf(bot *core.Bot, permissions *perm.Store, ev *core.Event, isMaster bool) (int, Source) {
```

```
$ git grep -n "OwnerProviderAdmin\|OwnerExemptApproval\|OwnerFileAccess\|OwnerCriticalApproval"
core/config.go:43:	OwnerProviderAdmin    bool `yaml:"owner_provider_admin"`
core/config.go:44:	OwnerExemptApproval   bool `yaml:"owner_exempt_approval"`
core/config.go:45:	OwnerFileAccess       bool `yaml:"owner_file_access"`
core/config.go:46:	OwnerCriticalApproval bool `yaml:"owner_critical_approval"`
services/ai/acp_tool.go:55:			if !autoApprove && ev != nil && s.cfg.Privilege.OwnerExemptApproval {
services/ai/approval.go:334:		if m.bot.Cfg.Privilege.OwnerCriticalApproval && super {
services/ai/commands.go:122:			if !isMaster && !(s.cfg.Privilege.OwnerProviderAdmin && level >= levelSuper) {
services/ai/commands.go:479:	if !isMaster && !(s.cfg.Privilege.OwnerProviderAdmin && s.levelOf(bot, ev, false) >= levelSuper) {
services/ai/executor.go:260:	if !ownerExempt && ev != nil && s.cfg.Privilege.OwnerExemptApproval {
services/file/access.go:24:	if ev == nil || !ev.IsGroup() || m.bot == nil || m.bot.Cfg == nil || !m.bot.Cfg.Privilege.OwnerFileAccess {
```

```
$ git grep -n "owner_elevated\|owner_privilege_notice"
services/ai/help.go:53:	log.Printf("[authority] owner_elevated user=%s group=%s source=owner level=%d admin_ids=%d", ...)
services/ai/help.go:55:	log.Printf("[authority] owner_privilege_notice user=%s group=%s admin_ids=0 detail=\"该用户现拥有超管权限\"", ...)
```

```
$ git grep -n "protected :=\|不能禁言或移出\|RoleLevel(role) >= authority.LevelGroupAdmin" -- services/ai/qq_policy.go services/ai/admin_tools.go
services/ai/qq_policy.go:84:	protected := map[string]bool{s.bot.Cfg.Bot.MasterID: true}
services/ai/qq_policy.go:103:	return errNoPermission("不能禁言或移出主人、配置管理员或机器人自身")
services/ai/qq_policy.go:108:	if role, ok := authority.FetchGroupRole(s.bot, gid, uid); ok && authority.RoleLevel(role) >= authority.LevelGroupAdmin {
```

```
$ git grep -n "禁止操作主人\|目标为受保护的 QQ 管理\|s.master(a.Target)" -- services/community/moderation.go
services/community/moderation.go:95:	if a.Target == ev.SelfID || s.master(a.Target) || s.level(a.GroupID, a.Target) >= 50 {
services/community/moderation.go:96:		return errors.New("禁止操作主人、全局管理员或 bot 自身")
services/community/moderation.go:107:		return errors.New("目标为受保护的 QQ 管理或后台管理")
```

表驱动/回归测试：
- `TestOwnerConfiguredAndGlobalAdminShareSuperLevel`：QQ 群主 / `bot.admin_ids` / `perm` 全局管理员三种来源均为 `levelSuper` 且逐位相等。
- `TestOwnerLevelIsReadLiveNotCached`：平台把群主改成 member 后，下一次判定立即回落；换群不继承。
- `TestQQGroupAdminIsNotSuper`：QQ 群管理是 20 档，不是超管。
- `TestGroupAIAuthorityFollowsUnifiedLevel`：主人/配置管理员/QQ 群主都能开关群 AI；后台群管理与普通成员被拒。
- `TestCanApproveOwnerLiveIdentity`：群主可批 `RiskHigh`；`RiskCritical` 默认拒绝，开关打开后才允许；QQ 群管理始终不行。
- `TestOwnerFileAccessFlagDefaultsOff`：工作区外文件默认拒绝群主，开关打开后允许，普通成员始终不行。
- `TestModerationTargetProtectionIncludesOwnerAndGroupAdmin`：主人/配置管理员/群主/QQ 管理均为受保护目标。

## 四项为什么留手（配置项默认 false）

| 配置项 | 默认 | 保护的能力 | 留手原因 |
|---|---|---|---|
| `privilege.owner_provider_admin` | false | `/provider` 增删改 API 密钥/端点 | 等于把凭据管理交给可转让、可被盗的 QQ 群主身份；密钥泄露不可回滚。 |
| `privilege.owner_exempt_approval` | false | 工具免人工审批 | 放开后群主的高危操作不再有任何人工闸门，只剩模型判断。 |
| `privilege.owner_file_access` | false | 工作区外全盘文件访问 | 宿主全盘读写，能读配置、数据库、其他会话数据与系统文件。 |
| `privilege.owner_critical_approval` | false | `RiskCritical` 批准权 | 极危操作（如服务器文件写入）默认必须由主人本人确认，避免外部可变身份闭环自批。 |

四项都做了真实接线，不是只写配置名：`commands.go`（provider）、`executor.go` + `acp_tool.go`（免审批）、`file/access.go` + `file/file.go`（文件）、`approval.go`（极危审批）。默认值由 Go 零值保证；`config.example.yaml` 也显式列出 `false`。

## 安全边界

- `qq_policy.go` 的 `protected` 仍以 `MasterID` 为核心，并保留 `AdminIDs` 与 bot 自身；新增目标实时角色查询，群主/超管不能处置其他群主或 QQ 管理。
- `community/moderation.go` 主人保护（`s.master(a.Target)`）与同级保护（`role == "admin" || role == "owner"`）原样保留，测试未改。
- 群主身份不缓存：`authority.FetchGroupRole` 每次调用 `GetGroupMemberInfo`；`ownerElevationLogged` 只去重日志，不参与授权。
- 群主身份是群内身份：私聊无法确定群，故私聊里 QQ 群主不会自动获得 `levelSuper`；这是有意的边界。

## 有证据

- `go build ./...`、`go vet ./...` 均 exit=0（无输出）。
- `go test ./... -count=1` 连跑 3 次全部 `ok`，无 FAIL/SKIP。
- 上述 `git grep` 原文证明：AI 层无角色字符串比较；统一入口存在；四项开关真实接线；群主提权日志存在；主人/同级保护仍在。
- 新增/更新的测试都在 `services/ai` 与 `services/file` 内真实执行通过。

## 不能确认

- **真机未验证**：没有拿群主号发 `/help`、`/ai settings`、`/model`、带参 `spawn_subagent`，也没有用普通成员确认被拒。这些由小炎做，本报告不写“已验证生效”。
- **实时查询的线上开销未测**：`levelOf` 在群消息/命令/审批路径会调 `GetGroupMemberInfo`。功能正确性有测试，但 qps、延迟、平台频控没有线上数据；如果量大，后续可考虑“按事件记忆一次”而不是跨请求缓存。
- **`perm.users` 0 行、`groups` 仅旧群 id**：按任务书提供的事实写入报告，未在本机重新查询数据库确认。因此群主识别依赖实时查询路径，而不是 perm 表。
- **插件兼容性未真机验证**：`pluginapi.Perm.IsGroupAdmin` 现在把 QQ 群主/QQ 管理也算作群管理；仓库内测试通过，但第三方 `.so` 插件是否依赖旧语义未验证。
- **`community` 菜单仍显示群主 40**：这是社区六级的展示口径；AI 层按产品规则把群主提升为 50。两者数值不同是有意的，不是遗漏。

## 改的文件

- `services/authority/authority.go`（新增）：唯一等级源、实时群角色查询。
- `services/ai/help.go`：`levelOf` 接入 authority；帮助文本分档；群主提权日志。
- `services/ai/commands.go`：`/models` `/model` 按 `levelSuper`；`/bot` 按统一等级；`/grant` 角色值改用 perm 常量。
- `services/ai/group_settings.go`：`/ai` 开关按 `levelSuper`；写入走 `ConfigureGroupAIAs`。
- `services/ai/service.go`：群 bot 关闭时的管理命令入口按统一等级。
- `services/ai/executor.go`：跨会话 `privileged` 按 `levelSuper`；免审批开关接线。
- `services/ai/subagent.go`：子代理高权限参数按 `levelSuper`。
- `services/ai/history_tool.go`：跨群聊天记录按 `levelSuper`；跨私聊仍仅主人。
- `services/ai/qq_policy.go`：原生接口按 `levelSuper`；处置目标实时保护。
- `services/ai/admin_tools.go`：禁言/移出目标保护。
- `services/ai/approval.go`：`RiskHigh` 放开群主/超管；`RiskCritical` 默认仍主人 + 开关。
- `services/ai/acp_tool.go`：opencode 自动批准与免审批开关一致。
- `services/ai/mood.go`：心情惩罚不误伤群主/群管理。
- `services/ai/groupmeta.go`：角色显示改用 `authority.RoleLevel`。
- `services/community/service.go`：等级函数改用共享常量与 `RoleLevel`（行为不变）。
- `services/plugin/service.go`：`IsGroupAdmin` 走统一等级；群内 `/plugin reload` 放开群主/超管。
- `services/file/access.go`、`services/file/file.go`：全盘访问开关接线。
- `store/perm/ai.go`：新增 `ConfigureGroupAIAs`，保留原主人硬校验。
- `core/config.go`：新增 `PrivilegeConfig`。
- `config.example.yaml`：列出四项默认 `false`。
- 测试：`services/ai/authority_test.go`、`help_test.go`、`group_settings_test.go`、`approval_test.go`、`services/file/access_flag_test.go`。

## 未完成 / 卡住

- 真机验收（群主号 + 普通成员）未做，按任务书由小炎执行。
- 没有遇到阻塞性编译/测试失败；没有跳过测试。

## 建议（不在本次范围内）

- 若线上 `GetGroupMemberInfo` 频控或延迟明显，可增加“单次事件内的授权快照”，但仍需每次新事件重新查询，避免永久缓存。
- `/grant` `/ban` 仍为 master-only；任务书未列，未擅自放开。若群主也应管理 bot 权限，需要单独确认。
- `community` 菜单的“群主 40”与 AI 的“群主 50”可在文档里统一解释，避免运维误读。

## 自检清单

1. 是否自己跑过全部验收命令？**是**（build/vet 各 1 次，test 连跑 3 次）。
2. 有没有输出是推测而非实测？**没有**；不能确认的部分已单列。
3. 有没有改任务书范围外的文件？**没有**（未碰 `E:\canmao-rehearsal\`、`config.yaml`、`providers.json`、`prompts/work.md.draft`）。
4. 有没有删/弱化任何断言？**没有删除、没有 t.Skip、没有放宽匹配**。有两处期望值随政策变更：`TestLevelOf` 的后台群管理从 50 改为 30（community 口径）；原 `TestOnlyRealOwnerMayChangeGroupAI` 改为 `TestGroupAIAuthorityFollowsUnifiedLevel`，新增“配置管理员/群主可改、后台管理与成员不可改”的正反断言。
5. 报告里的数字/文件名是否真实存在？**是**；命令输出、grep 行号、文件路径均来自本次执行。