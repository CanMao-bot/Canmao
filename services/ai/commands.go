package ai

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sort"
	"strconv"
	"strings"
	"time"

	"gobot/core"
	"gobot/store/perm"
	"gobot/store/provider"
)

func (s *Service) handleCommands(ctx context.Context, bot *core.Bot, ev *core.Event, isMaster bool) (handled, done bool) {
	// 统一用 cmdOf 解析首个命令 token, 支持 "at+命令" 场景
	cmd, arg := cmdOf(ev.Text())
	// 群内无权限命令是否静默(关闭则回复"无权限"/"仅主人可..."提示)
	silent := core.FeatureOn(s.cfg.Features.SilentDeny)
	level := s.levelOf(bot, ev, isMaster)
	if cmd == "/usage" {
		return true, s.handleUsage(ctx, bot, ev, arg)
	}
	// 敏感文件的一次性读取许可（B22 ①）。只能由主人用人类命令发放：
	// 命令解析在模型调用之前，模型无法给自己开口子；许可 60 秒过期、单次使用。
	if cmd == "/readsecret" {
		if !isMaster {
			return true, denyUnlessSilent(bot, ev, silent, "仅主人可发放一次性读取许可")
		}
		return true, s.handleReadSecret(bot, ev, arg)
	}

	if !ev.IsGroup() {
		// 私聊也支持会话/压缩命令
		switch cmd {
		case "/ai":
			return true, s.handleGroupAICommand(bot, ev, arg)
		case "/help", "/帮助":
			return true, s.handleHelp(ctx, bot, ev, isMaster)
		case "/compact", "/压缩":
			return true, s.handleCompact(ctx, bot, ev)
		case "/笔记", "/note":
			return true, s.handleNoteCommand(ctx, bot, ev)
		case "/new", "/新会话":
			return true, s.handleNewSession(bot, ev)
		case "/sessions", "/历史会话":
			return true, s.handleListSessions(bot, ev)
		case "/resume":
			return true, s.handleResumeSession(bot, ev, arg)
		case "/rename":
			return true, s.handleRenameSession(bot, ev, arg)
		case "/delete":
			return true, s.handleDeleteSession(bot, ev, arg)
		case "/clear", "/清除":
			return true, s.handleClearSession(bot, ev)
		case "/models", "/模型":
			return true, s.handleListModels(ctx, bot, ev, level, arg)
		case "/model":
			return true, s.handleSwitchModel(ctx, bot, ev, arg, level)
		case "/provider", "/providers", "/提供商":
			return true, s.handleProvider(ctx, bot, ev, arg, isMaster)
		case "/use":
			return true, s.handleProvider(ctx, bot, ev, "use "+strings.TrimSpace(arg), isMaster)
		case "/sched", "/定时":
			return true, s.handleSchedCmd(ctx, bot, ev, arg, isMaster)
		case "/mode", "/模式":
			return true, s.handleModeCommand(bot, ev, arg)
		}
		return false, false
	}

	switch cmd {
	case "/help", "/帮助":
		return true, s.handleHelp(ctx, bot, ev, isMaster)
	case "/sched", "/定时":
		return true, s.handleSchedCmd(ctx, bot, ev, arg, isMaster)
	case "/mode", "/模式":
		return true, s.handleModeCommand(bot, ev, arg)
	case "/bot":
		if s.levelOf(bot, ev, isMaster) >= levelGroupAdmin {
			if arg == "on" || arg == "开" {
				s.perm.SetGroupBot(ev.GroupID, true)
				bot.Reply(ev, "已开启本群 bot")
				return true, true
			}
			if arg == "off" || arg == "关" {
				s.perm.SetGroupBot(ev.GroupID, false)
				bot.Reply(ev, "已关闭本群 bot")
				return true, true
			}
			bot.Reply(ev, "用法: /bot on 或 /bot off")
			return true, true
		}
		// 无权限的普通成员默认静默处理, 不在群里刷权限提示
		if !silent {
			bot.Reply(ev, "无权限")
		}
		return true, true
	case "/ai":
		return true, s.handleGroupAICommand(bot, ev, arg)
	case "/compact", "/压缩":
		return true, s.handleCompact(ctx, bot, ev)
	case "/笔记", "/note":
		return true, s.handleNoteCommand(ctx, bot, ev)
	case "/new", "/新会话":
		return true, s.handleNewSession(bot, ev)
	case "/sessions", "/历史会话":
		return true, s.handleListSessions(bot, ev)
	case "/resume":
		return true, s.handleResumeSession(bot, ev, arg)
	case "/rename":
		return true, s.handleRenameSession(bot, ev, arg)
	case "/delete":
		return true, s.handleDeleteSession(bot, ev, arg)
	case "/clear", "/清除":
		return true, s.handleClearSession(bot, ev)
	case "/models", "/模型", "/model", "/provider", "/providers", "/提供商", "/use", "/grant", "/ban":
		switch cmd {
		case "/models", "/模型":
			if level < levelSuper {
				return true, denyUnlessSilent(bot, ev, silent, "仅群主/超管可查看模型列表")
			}
			return true, s.handleListModels(ctx, bot, ev, level, arg)
		case "/model":
			if level < levelSuper {
				return true, denyUnlessSilent(bot, ev, silent, "仅群主/超管可切换模型")
			}
			return true, s.handleSwitchModel(ctx, bot, ev, arg, level)
		case "/provider", "/providers", "/提供商":
			if !isMaster && !(s.cfg.Privilege.OwnerProviderAdmin && level >= levelSuper) {
				return true, denyUnlessSilent(bot, ev, silent, "仅主人可管理提供商")
			}
			return true, s.handleProvider(ctx, bot, ev, arg, isMaster)
		case "/use":
			if !isMaster && !(s.cfg.Privilege.OwnerProviderAdmin && level >= levelSuper) {
				return true, denyUnlessSilent(bot, ev, silent, "仅主人可管理提供商")
			}
			return true, s.handleProvider(ctx, bot, ev, "use "+strings.TrimSpace(arg), isMaster)
		case "/grant":
			if !isMaster {
				return true, denyUnlessSilent(bot, ev, silent, "仅主人可授权")
			}
			return true, s.handleGrant(bot, ev, arg, isMaster)
		case "/ban":
			if !isMaster {
				return true, denyUnlessSilent(bot, ev, silent, "仅主人可拉黑")
			}
			return true, s.handleBan(bot, ev, arg, isMaster)
		}
	case "/allow":
		return true, s.handleAllow(bot, ev, arg, isMaster)
	case "/取消信任":
		return true, s.handleAllowRevoke(bot, ev, arg, isMaster)
	}
	return false, false
}

// denyUnlessSilent 群内无权限命令默认静默; 关闭静默时给出明确原因。
func denyUnlessSilent(bot *core.Bot, ev *core.Event, silent bool, msg string) bool {
	if !silent {
		bot.Reply(ev, msg)
	}
	return true
}

// cmdOf 提取命令首个 token 和剩余参数
func cmdOf(text string) (cmd, arg string) {
	fields := strings.Fields(strings.TrimSpace(text))
	if len(fields) == 0 {
		return "", ""
	}
	cmd = fields[0]
	if len(fields) > 1 {
		arg = strings.Join(fields[1:], " ")
	}
	return cmd, arg
}

// ---- 会话模式命令 ----

// handleModeCommand 处理 /mode [work|code]：查看、切换、锁定群拒绝、非法值提示。
func (s *Service) handleModeCommand(bot *core.Bot, ev *core.Event, arg string) bool {
	scope, gid, uid := s.sessionScope(ev)
	ses, err := s.session.GetCurrent(scope, gid, uid, "")
	if err != nil || ses == nil {
		bot.Reply(ev, "读取会话失败: "+errString(err))
		return true
	}
	current := s.modeForSession(ses)
	if strings.TrimSpace(arg) == "" {
		locked := ""
		if ev.IsGroup() && s.modeLocked(ev.GroupID) {
			locked = "\n本群已锁定模式(ai.mode_locked)，不能切换。"
		}
		bot.Reply(ev, fmt.Sprintf("当前模式: %s（%s）\n可用模式: work（工作模式）\ncode 已移交子代理：代码任务请用 spawn_subagent，prompt 设为 code\n切换: /mode work%s",
			current, modeLabel(current), locked))
		return true
	}
	mode, ok := normalizeModeName(arg)
	if !ok {
		bot.Reply(ev, "未知模式: "+strings.TrimSpace(arg)+"\n可用: work（code 已移交子代理）")
		return true
	}
	if mode == ModeCode {
		bot.Reply(ev, errCodeModeRetired.Error())
		return true
	}
	old, err := s.applyMode(ev, ses, mode, "用户命令 /mode", "command")
	if err != nil {
		if errors.Is(err, errModeLocked) {
			bot.Reply(ev, err.Error())
		} else {
			bot.Reply(ev, "切换失败: "+err.Error())
		}
		return true
	}
	if old == mode {
		bot.Reply(ev, "当前已经是"+modeLabel(mode)+"（旧模式: "+old+"）")
		return true
	}
	bot.Reply(ev, fmt.Sprintf("已切到%s：%s。\n（旧模式: %s，可随时 /mode 切回）", modeLabel(mode), modeNotice(mode), old))
	return true
}

func errString(err error) string {
	if err == nil {
		return "未知错误"
	}
	return err.Error()
}

// ---- 会话管理命令 ----

func (s *Service) handleClearSession(bot *core.Bot, ev *core.Event) bool {
	scope, gid, uid := s.sessionScope(ev)
	ses, err := s.session.GetCurrent(scope, gid, uid, "")
	if err != nil || ses == nil {
		bot.Reply(ev, "清除失败: "+err.Error())
		return true
	}
	if err := s.session.Clear(ses.ID); err != nil {
		bot.Reply(ev, "清除失败: "+err.Error())
		return true
	}
	bot.Reply(ev, "已清除当前会话上下文")
	return true
}

func (s *Service) handleNewSession(bot *core.Bot, ev *core.Event) bool {
	scope, gid, uid := s.sessionScope(ev)
	title := defaultSessionTitle(ev)
	if _, err := s.session.Create(scope, gid, uid, title); err != nil {
		bot.Reply(ev, "创建会话失败: "+err.Error())
		return true
	}
	bot.Reply(ev, "已开启新会话")
	return true
}

func (s *Service) handleListSessions(bot *core.Bot, ev *core.Event) bool {
	scope, gid, uid := s.sessionScope(ev)
	list, err := s.session.List(scope, gid, uid)
	if err != nil {
		bot.Reply(ev, "查询失败: "+err.Error())
		return true
	}
	if len(list) == 0 {
		bot.Reply(ev, "暂无历史会话")
		return true
	}
	cur, _ := s.session.GetCurrent(scope, gid, uid, "")
	msg := "📚 历史会话:\n"
	for _, se := range list {
		title := se.Title
		if title == "" {
			title = "(无标题)"
		}
		marker := " "
		if cur != nil && cur.ID == se.ID {
			marker = "▶"
		}
		t := s.timeFmt(se.UpdatedAt)
		msg += fmt.Sprintf("%s #%d %s [%s] 摘要:%s\n", marker, se.ID, title, t, truncate(se.Summary, 30))
	}
	msg += "\n用 /resume <编号> 切换会话, /new 新建"
	bot.Reply(ev, msg)
	return true
}

func (s *Service) handleResumeSession(bot *core.Bot, ev *core.Event, arg string) bool {
	id, err := strconv.ParseInt(strings.TrimSpace(arg), 10, 64)
	if err != nil {
		bot.Reply(ev, "用法: /resume <会话编号>")
		return true
	}
	scope, gid, uid := s.sessionScope(ev)
	ses, err := s.session.GetScoped(id, scope, gid, uid)
	if err != nil || ses == nil {
		bot.Reply(ev, "会话不存在")
		return true
	}
	if err := s.session.Switch(scope, gid, uid, id); err != nil {
		bot.Reply(ev, "切换失败: "+err.Error())
		return true
	}
	title := ses.Title
	if title == "" {
		title = "#" + strconv.FormatInt(id, 10)
	}
	bot.Reply(ev, "已切换到会话: "+title)
	return true
}

func (s *Service) handleRenameSession(bot *core.Bot, ev *core.Event, arg string) bool {
	name := strings.TrimSpace(arg)
	if name == "" {
		bot.Reply(ev, "用法: /rename <新标题>")
		return true
	}
	scope, gid, uid := s.sessionScope(ev)
	ses, err := s.session.GetCurrent(scope, gid, uid, "")
	if err != nil || ses == nil {
		bot.Reply(ev, "会话不存在")
		return true
	}
	if err := s.session.Rename(ses.ID, name); err != nil {
		bot.Reply(ev, "重命名失败: "+err.Error())
		return true
	}
	bot.Reply(ev, "会话已重命名为: "+name)
	return true
}

func (s *Service) handleDeleteSession(bot *core.Bot, ev *core.Event, arg string) bool {
	id, err := strconv.ParseInt(strings.TrimSpace(arg), 10, 64)
	if err != nil {
		bot.Reply(ev, "用法: /delete <会话编号>")
		return true
	}
	scope, gid, uid := s.sessionScope(ev)
	if err := s.session.DeleteScoped(id, scope, gid, uid); err != nil {
		bot.Reply(ev, "删除失败: "+err.Error())
		return true
	}
	bot.Reply(ev, "已删除会话 #"+strconv.FormatInt(id, 10))
	return true
}

func (s *Service) handleCompact(ctx context.Context, bot *core.Bot, ev *core.Event) bool {
	scope, gid, uid := s.sessionScope(ev)
	ses, err := s.session.GetCurrent(scope, gid, uid, "")
	if err != nil || ses == nil {
		bot.Reply(ev, "会话不存在")
		return true
	}
	bot.Reply(ev, "🔄 正在压缩会话...")
	ctx = WithSessionMode(core.WithUsageSession(ctx, ses.ID), s.modeForSession(ses))
	if err := s.Compact(ctx, ses); err != nil {
		bot.Reply(ev, "压缩失败: "+err.Error())
		return true
	}
	bot.Reply(ev, "✅ 会话已压缩")
	return true
}

// ---- 模型/提供商管理命令 ----

func (s *Service) handleListModels(ctx context.Context, bot *core.Bot, ev *core.Event, level userLevel, arg string) bool {
	if level < levelSuper {
		bot.Reply(ev, "仅群主/超管可查看模型列表")
		return true
	}
	if strings.TrimSpace(arg) == "refresh" {
		// 6.9 MB 的目录只在这里按需重拉；带 20s 硬超时，失败保留旧缓存。
		bot.Reply(ev, "🔄 正在刷新 models.dev 元数据（超时 20s）...")
		if err := s.models.RefreshCatalog(ctx); err != nil {
			bot.Reply(ev, "刷新 models.dev 失败，继续使用现有缓存/内置表: "+err.Error())
		} else {
			bot.Reply(ev, "✅ models.dev 元数据已刷新\n"+s.models.catalogSummary())
		}
		// 同时让 provider 的模型列表重新拉一遍。
		s.models.InvalidateModels()
	}
	bot.Reply(ev, "🔄 正在获取模型列表...")
	if !s.models.HasFetched() {
		if _, err := s.models.Fetch(ctx); err != nil {
			bot.Reply(ev, "获取模型列表失败: "+err.Error())
			return true
		}
	}
	bot.Reply(ev, s.models.Render())
	return true
}

func (s *Service) modelCommandHelp() string {
	return "用法:\n" +
		"  /model list — 列出可用模型\n" +
		"  /model <ID> [tokens] — 切换全局默认模型，可同时手动指定上下文窗口\n" +
		"  /model ctx <ID> <tokens> — 手动指定该模型的上下文窗口(持久化)\n" +
		"  /model groups — 查看用户组模型配置\n" +
		"  /model group <组> <ID> — 为用户组设置模型\n" +
		"  /models refresh — 刷新 models.dev 元数据" + renderManualWindows(s.models.ManualWindows())
}

// unknownModelWarning 给出当前提供商视角的模型缺失提示：只列当前已拉取的
// 模型（过多时截断），并明确提示切换提供商/刷新列表，避免把跨提供商的
// 模型名误当成本提供商可用。
func (s *Service) unknownModelWarning(id string) string {
	providerName := ""
	if p, err := s.models.CurrentProvider(); err == nil && p != nil {
		providerName = p.Name
	}
	list := modelIDs(s.models.List())
	shown := list
	const maxShown = 20
	suffix := ""
	if len(shown) > maxShown {
		shown = shown[:maxShown]
		suffix = fmt.Sprintf(" …共 %d 个", len(list))
	}
	avail := strings.Join(shown, ", ")
	if avail == "" {
		avail = "（列表为空，请用 /model list 重新拉取）"
	}
	who := providerName
	if who == "" {
		who = "当前提供商"
	}
	return fmt.Sprintf("⚠️ 模型 %s 不在当前提供商 %s 的已拉取列表中，仍将尝试设置。\n可用模型: %s%s\n用 /model list 刷新列表，用 /provider use <名称> 切换提供商", id, who, avail, suffix)
}

func (s *Service) handleSwitchModel(ctx context.Context, bot *core.Bot, ev *core.Event, arg string, level userLevel) bool {
	if level < levelSuper {
		bot.Reply(ev, "仅群主/超管可切换模型")
		return true
	}
	trimmed := strings.TrimSpace(arg)
	fields := strings.Fields(trimmed)
	if len(fields) == 0 {
		p, _ := s.models.CurrentProvider()
		win := "未知"
		if p != nil {
			win = s.models.DescribeWindow(p.Name, p.Model)
		}
		bot.Reply(ev, "当前模型: "+s.models.Current()+" — 上下文 "+win+"\n\n"+s.modelCommandHelp())
		return true
	}
	sub := fields[0]
	subArg := strings.TrimSpace(strings.TrimPrefix(trimmed, sub))

	switch sub {
	case "list", "ls":
		return s.handleListModels(ctx, bot, ev, level, "")
	case "refresh":
		bot.Reply(ev, "刷新 models.dev 元数据请用 /models refresh；重新拉取当前提供商模型列表请用 /model list")
		return true
	case "ctx", "context", "cts", "window", "win":
		return s.handleModelContext(ctx, bot, ev, subArg, level)
	case "group", "g":
		if subArg == "" {
			bot.Reply(ev, s.models.GroupModelsRender())
			return true
		}
		return s.handleSetGroupModel(ctx, bot, ev, subArg)
	case "groups":
		bot.Reply(ev, s.models.GroupModelsRender())
		return true
	case "help", "?", "用法":
		bot.Reply(ev, s.modelCommandHelp())
		return true
	}

	// 直接设置模型：/model <ID> 或 /model <ID> <tokens>（tokens 为手动窗口覆盖）。
	modelID := sub
	overrideTokens := 0
	if len(fields) >= 2 {
		if len(fields) > 2 {
			bot.Reply(ev, "❌ 未知子命令或参数过多: "+trimmed+"\n"+s.modelCommandHelp())
			return true
		}
		tokens, err := strconv.Atoi(fields[1])
		if err != nil || tokens <= 0 {
			bot.Reply(ev, "❌ tokens 必须是正整数\n"+s.modelCommandHelp())
			return true
		}
		overrideTokens = tokens
	}
	// 确保已拉取列表(仅用于展示建议, 不强制校验通过)
	if !s.models.HasFetched() {
		if _, err := s.models.Fetch(ctx); err != nil {
			log.Printf("[ai] 拉取模型列表失败: %v", err)
		}
	}
	// 对齐列表中的规范大小写(精确匹配优先, 其次大小写不敏感);
	// 不在列表中仍允许设置(列表可能过时/别名)。
	id, exists := s.models.ResolveModelID(modelID)
	if !exists {
		bot.Reply(ev, s.unknownModelWarning(id))
	}
	if err := s.models.SetCurrentModel(id); err != nil {
		bot.Reply(ev, "切换失败: "+err.Error())
		return true
	}
	providerName := ""
	if p, err := s.models.CurrentProvider(); err == nil && p != nil {
		providerName = p.Name
	}
	if overrideTokens > 0 {
		if err := s.models.SetManualWindow(id, overrideTokens); err != nil {
			bot.Reply(ev, "模型已切换，但设置上下文失败: "+err.Error())
			return true
		}
	}
	win := s.models.DescribeWindow(providerName, id)
	if providerName != "" {
		bot.Reply(ev, fmt.Sprintf("✅ 已设置全局默认模型 %s（提供商 %s，上下文 %s）", id, providerName, win))
	} else {
		bot.Reply(ev, fmt.Sprintf("✅ 已设置全局默认模型 %s（上下文 %s）", id, win))
	}
	return true
}

// handleModelContext 处理 /model ctx <ID> <tokens>：仅主人/管理员。
// 覆盖写入 model_windows.json，重启后仍在；列表标注“手动”。
func (s *Service) handleModelContext(ctx context.Context, bot *core.Bot, ev *core.Event, arg string, level userLevel) bool {
	if level < levelAdmin {
		bot.Reply(ev, "仅主人/管理员可手动指定上下文窗口")
		return true
	}
	fields := strings.Fields(arg)
	if len(fields) != 2 {
		bot.Reply(ev, "用法: /model ctx <模型ID> <tokens>（例如 /model ctx qwen3.8-flash 1000000）")
		return true
	}
	id, raw := fields[0], fields[1]
	if resolved, ok := s.models.ResolveModelID(id); ok {
		id = resolved
	}
	tokens, err := strconv.Atoi(raw)
	if err != nil || tokens <= 0 {
		bot.Reply(ev, "tokens 必须是正整数")
		return true
	}
	if err := s.models.SetManualWindow(id, tokens); err != nil {
		bot.Reply(ev, "设置失败: "+err.Error())
		return true
	}
	bot.Reply(ev, fmt.Sprintf("✅ 已为 %s 手动设置上下文 %d tokens（来源：手动，已持久化）", id, tokens))
	return true
}

func renderManualWindows(m map[string]int) string {
	if len(m) == 0 {
		return ""
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString("\n\n手动窗口覆盖:")
	for _, k := range keys {
		fmt.Fprintf(&b, "\n  %s → %d tokens（手动）", k, m[k])
	}
	return b.String()
}

// handleSetGroupModel 为用户组设置默认模型: /model group <master|admin|member> <模型ID>
func (s *Service) handleSetGroupModel(ctx context.Context, bot *core.Bot, ev *core.Event, arg string) bool {
	fields := strings.Fields(arg)
	if len(fields) < 2 {
		bot.Reply(ev, "用法: /model group <主人|管理员|成员> <模型ID>")
		return true
	}
	var lvl userLevel
	switch fields[0] {
	case "master", "主人", "owner":
		lvl = levelMaster
	case "admin", "管理员":
		lvl = levelAdmin
	case "member", "成员", "普通":
		lvl = levelMember
	default:
		bot.Reply(ev, "组名只能是: master/admin/member")
		return true
	}
	// 确保列表已拉取(仅提示, 不强制)
	if !s.models.HasFetched() {
		if _, err := s.models.Fetch(ctx); err != nil {
			log.Printf("[ai] 拉取模型列表失败: %v", err)
		}
	}
	id, exists := s.models.ResolveModelID(fields[1])
	if !exists {
		bot.Reply(ev, s.unknownModelWarning(id))
	}
	if err := s.models.SetGroupModel(lvl, id); err != nil {
		bot.Reply(ev, "设置失败: "+err.Error())
		return true
	}
	bot.Reply(ev, fmt.Sprintf("✅ 已为%s设置默认模型 %s", fields[0], id))
	return true
}

// handleProvider 统一处理 /provider 子命令: add/remove/use/空
func (s *Service) handleProvider(ctx context.Context, bot *core.Bot, ev *core.Event, arg string, isMaster bool) bool {
	if !isMaster && !(s.cfg.Privilege.OwnerProviderAdmin && s.levelOf(bot, ev, false) >= levelSuper) {
		bot.Reply(ev, "仅主人可管理提供商")
		return true
	}
	sub, subArg := cmdOf(arg)
	switch sub {
	case "":
		bot.Reply(ev, s.models.RenderProviders())
		return true
	case "add":
		return s.handleAddProvider(ctx, bot, ev, subArg, isMaster)
	case "remove", "rm", "del":
		return s.handleRemoveProvider(ctx, bot, ev, subArg, isMaster)
	case "use", "switch":
		return s.handleUseProvider(ctx, bot, ev, subArg, isMaster)
	case "proxy", "setproxy":
		return s.handleSetProxy(ctx, bot, ev, subArg, isMaster)
	default:
		bot.Reply(ev, "用法: /provider [add|remove|use|proxy] ...\n/provider 查看列表")
		return true
	}
}

// handleSetProxy 设置 provider 代理: /provider proxy <名称> <代理URL>
func (s *Service) handleSetProxy(ctx context.Context, bot *core.Bot, ev *core.Event, arg string, isMaster bool) bool {
	fields := strings.Fields(arg)
	if len(fields) < 2 {
		bot.Reply(ev, "用法: /provider proxy <名称> <代理URL>  (如 http://127.0.0.1:7890)\n代理设为 off 或空 清除代理")
		return true
	}
	name := fields[0]
	proxy := fields[1]
	if proxy == "off" || proxy == "无" || proxy == "none" {
		proxy = ""
	}
	if err := s.models.SetProviderProxy(name, proxy); err != nil {
		bot.Reply(ev, "设置失败: "+err.Error())
		return true
	}
	if proxy == "" {
		bot.Reply(ev, "✅ 已清除 "+name+" 的代理")
	} else {
		bot.Reply(ev, "✅ 已为 "+name+" 设置代理: "+proxy)
	}
	return true
}

func (s *Service) handleAddProvider(ctx context.Context, bot *core.Bot, ev *core.Event, arg string, isMaster bool) bool {
	fields := strings.Fields(arg)
	if len(fields) < 3 {
		bot.Reply(ev, "用法: /provider add <名称> <BaseURL> <APIKey> [代理] [force]")
		return true
	}
	name := fields[0]
	baseURL := fields[1]
	apiKey := fields[2]
	proxy := ""
	replace := false
	// 第4字段可能是代理或 force
	if len(fields) >= 4 {
		if fields[3] == "force" || fields[3] == "覆盖" {
			replace = true
		} else {
			proxy = fields[3]
		}
	}
	if len(fields) >= 5 && (fields[4] == "force" || fields[4] == "覆盖") {
		replace = true
	}
	// 校验 BaseURL 格式
	if !strings.HasPrefix(baseURL, "http://") && !strings.HasPrefix(baseURL, "https://") {
		baseURL = "https://" + baseURL
	}
	p := provider.Provider{Name: name, BaseURL: baseURL, APIKey: apiKey, Proxy: proxy}
	if err := s.models.AddProvider(p, replace); err != nil {
		bot.Reply(ev, "添加失败: "+err.Error())
		return true
	}
	bot.Reply(ev, "✅ 已添加提供商 "+name)
	// 自动拉取模型
	bot.Reply(ev, "🔄 正在获取模型列表...")
	if _, err := s.models.Fetch(ctx); err != nil {
		bot.Reply(ev, "获取模型列表失败: "+err.Error())
		return true
	}
	bot.Reply(ev, s.models.Render())
	return true
}

func (s *Service) handleRemoveProvider(ctx context.Context, bot *core.Bot, ev *core.Event, arg string, isMaster bool) bool {
	name := strings.TrimSpace(arg)
	if name == "" {
		bot.Reply(ev, "用法: /provider remove <名称>")
		return true
	}
	if err := s.models.RemoveProvider(name); err != nil {
		bot.Reply(ev, "删除失败: "+err.Error())
		return true
	}
	bot.Reply(ev, "✅ 已删除提供商 "+name)
	return true
}

func (s *Service) handleUseProvider(ctx context.Context, bot *core.Bot, ev *core.Event, arg string, isMaster bool) bool {
	name := strings.TrimSpace(arg)
	if name == "" {
		bot.Reply(ev, "用法: /provider use <名称>")
		return true
	}
	if err := s.models.SwitchProvider(name); err != nil {
		bot.Reply(ev, "切换失败: "+err.Error())
		return true
	}
	bot.Reply(ev, "✅ 已切换到提供商 "+name)
	return true
}

func (s *Service) timeFmt(unix int64) string {
	return time.Unix(unix, 0).In(s.botLocation()).Format("01-02 15:04")
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "..."
}

func (s *Service) handleAllowList(bot *core.Bot, ev *core.Event) bool {
	scope, gid := allowScopeOf(ev)
	rows, err := s.allow.AllList(scope, gid, ev.UserID)
	if err != nil {
		bot.Reply(ev, "查询失败: "+err.Error())
		return true
	}
	if len(rows) == 0 {
		bot.Reply(ev, "当前没有「以后都允许」的记录")
		return true
	}
	msg := "📋 已永久允许的操作:\n"
	for _, r := range rows {
		msg += "- " + r.ToolName + "\n"
	}
	msg += "回复 /取消信任 <工具名> 可移除"
	bot.Reply(ev, msg)
	return true
}

// handleAllow 统一处理 /allow 子命令: list/revoke
func (s *Service) handleAllow(bot *core.Bot, ev *core.Event, arg string, isMaster bool) bool {
	sub, subArg := cmdOf(arg)
	switch sub {
	case "", "list":
		return s.handleAllowList(bot, ev)
	case "revoke", "rm":
		return s.handleAllowRevoke(bot, ev, subArg, isMaster)
	default:
		bot.Reply(ev, "用法: /allow [list|revoke <工具名>]")
		return true
	}
}

func (s *Service) handleAllowRevoke(bot *core.Bot, ev *core.Event, arg string, isMaster bool) bool {
	toolName := strings.TrimSpace(arg)
	if toolName == "" {
		bot.Reply(ev, "用法: /allow revoke <工具名> 或 /取消信任 <工具名>")
		return true
	}
	scope, gid := allowScopeOf(ev)
	if err := s.allow.Revoke(scope, gid, ev.UserID, toolName); err != nil {
		bot.Reply(ev, "移除失败: "+err.Error())
		return true
	}
	bot.Reply(ev, "已移除「"+toolName+"」的永久允许")
	return true
}

// sessionScope 返回会话作用域。群内按 session_mode 决定是否合并:
//   - merged(默认): 全群共享一个会话, userID 为空
//   - separate: 群内每个用户独立会话
func (s *Service) sessionScope(ev *core.Event) (scope string, groupID, userID string) {
	if ev.IsGroup() {
		if s.cfg.AI.SessionMode == "separate" {
			return "group", ev.GroupID, ev.UserID
		}
		return "group", ev.GroupID, "" // merged: 全群合并
	}
	return "private", "", ev.UserID
}

func allowScopeOf(ev *core.Event) (string, string) {
	if ev.IsGroup() {
		return "group", ev.GroupID
	}
	return "private", ""
}

func (s *Service) handleGrant(bot *core.Bot, ev *core.Event, arg string, isMaster bool) bool {
	parts := strings.Fields(arg)
	if len(parts) < 2 {
		bot.Reply(ev, "用法: /grant <用户标识> <admin|member>")
		return true
	}
	uid := parts[0]
	role := strings.ToLower(parts[1])
	if role != perm.RoleAdmin && role != perm.RoleMember {
		bot.Reply(ev, "角色只能是 admin 或 member")
		return true
	}
	if !isMaster {
		bot.Reply(ev, "仅主人可执行")
		return true
	}
	if err := s.perm.SetGroupRole(ev.GroupID, uid, role); err != nil {
		bot.Reply(ev, "设置失败: "+err.Error())
		return true
	}
	bot.Reply(ev, "已将 "+uid+" 设为本群 "+role)
	return true
}

func (s *Service) handleBan(bot *core.Bot, ev *core.Event, arg string, isMaster bool) bool {
	parts := strings.Fields(arg)
	if len(parts) < 1 {
		bot.Reply(ev, "用法: /ban <用户标识>")
		return true
	}
	if !isMaster {
		bot.Reply(ev, "仅主人可执行")
		return true
	}
	if err := s.perm.SetGroupRole(ev.GroupID, parts[0], "banned"); err != nil {
		bot.Reply(ev, "设置失败: "+err.Error())
		return true
	}
	bot.Reply(ev, "已将 "+parts[0]+" 加入本群黑名单")
	return true
}

func isAdmin(bot *core.Bot, uid string) bool {
	for _, a := range bot.Cfg.Bot.AdminIDs {
		if a == uid {
			return true
		}
	}
	return false
}
