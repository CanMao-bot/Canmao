package ai

import (
	"context"
	"log"
	"strings"
	"sync"

	"gobot/core"
	"gobot/services/authority"
)

// userLevel 权限级别。数值与 services/authority 及 community 菜单完全一致:
// 成员0 / QQ管理20 / 后台30 / QQ群主40 / 超管50 / 主人60。
type userLevel int

const (
	levelMember     userLevel = authority.LevelMember
	levelGroupAdmin userLevel = authority.LevelGroupAdmin
	levelBackend    userLevel = authority.LevelBackend
	levelOwner      userLevel = authority.LevelOwner
	levelSuper      userLevel = authority.LevelSuper
	levelMaster     userLevel = authority.LevelMaster
	// levelAdmin 是历史名称, 语义固定为"超管"档, 仅用于模型用户组键。
	levelAdmin = levelSuper
)

// levelOf 判定用户权限级别。
//
// 唯一判定入口: 不再出现散落的平台角色字符串比较。QQ 群主由
// authority 实时查询 GetGroupMemberInfo 后提升为 levelSuper, 与
// bot.admin_ids 命中的结果逐位相等(见 services/authority)。
func (s *Service) levelOf(bot *core.Bot, ev *core.Event, isMaster bool) userLevel {
	lvl, source := authority.LevelOf(bot, s.perm, ev, isMaster)
	if source == authority.SourceChatOwner && ev != nil && ev.IsGroup() {
		s.logOwnerElevation(bot, ev, lvl)
	}
	return userLevel(lvl)
}

// 群主提权是可观测事件。只压日志重复, 不缓存授权: 每次 levelOf 仍实时查询。
var ownerElevationLogged sync.Map

func (s *Service) logOwnerElevation(bot *core.Bot, ev *core.Event, level int) {
	key := ev.GroupID + "\x00" + ev.UserID
	if _, loaded := ownerElevationLogged.LoadOrStore(key, struct{}{}); loaded {
		return
	}
	admins := 0
	if bot != nil && bot.Cfg != nil {
		admins = len(bot.Cfg.Bot.AdminIDs)
	}
	log.Printf("[authority] owner_elevated user=%s group=%s source=owner level=%d admin_ids=%d", ev.UserID, ev.GroupID, level, admins)
	if admins == 0 {
		log.Printf("[authority] owner_privilege_notice user=%s group=%s admin_ids=0 detail=\"该用户现拥有超管权限\"", ev.UserID, ev.GroupID)
	}
}

// handleHelp 按权限返回帮助
func (s *Service) handleHelp(ctx context.Context, bot *core.Bot, ev *core.Event, isMaster bool) bool {
	lvl := s.levelOf(bot, ev, isMaster)
	bot.Reply(ev, s.renderHelp(lvl))
	return true
}

func (s *Service) renderHelp(lvl userLevel) string {
	var b strings.Builder
	name := "gobot"
	if s.bot != nil && s.bot.Cfg != nil {
		name = s.bot.Cfg.Bot.Name
	}
	b.WriteString("🤖 " + name + " 帮助\n")

	// 基础命令(所有人)
	b.WriteString("\n📝 基础命令:\n")
	b.WriteString("  /help 显示帮助\n")
	b.WriteString("  /whoami 查看自己的用户标识(用于配置主人/管理员)\n")
	if s.cfg != nil && core.FeatureOn(s.cfg.Community.Enabled) {
		b.WriteString("  功能 / 娱乐功能 / 管理功能 查看社区菜单（无需AI）\n")
	}
	b.WriteString("  /ai status 查看本群 AI 状态\n")
	b.WriteString("  /clear 清除当前会话上下文\n")
	b.WriteString("  /compact 压缩当前会话(保留摘要)\n")
	b.WriteString("  /usage [7|30] 查看 work/code 用量和缓存命中率\n")
	b.WriteString("  /new 开启新会话\n")
	b.WriteString("  /sessions 查看历史会话\n")
	b.WriteString("  /resume <编号> 切换历史会话\n")

	if lvl >= levelGroupAdmin {
		// 管理员命令
		b.WriteString("\n⚙️ 管理员命令:\n")
		b.WriteString("  /bot on 开启本群 bot\n")
		b.WriteString("  /bot off 关闭本群 bot(全体静默)\n")
		b.WriteString("  /rename <标题> 重命名当前会话\n")
		b.WriteString("  /delete <编号> 删除会话\n")
		b.WriteString("  自然语言可请求 QQ 原生操作：消息、好友、群管、相册和空间等，按接口审批；账号及原生文件能力限主人。\n")
	}

	if lvl >= levelSuper {
		// 群主与超管同权: QQ 群主在 authority 层被提升为 levelSuper。
		b.WriteString("\n🛡️ 群主/超管命令:\n")
		b.WriteString("  群 AI（在目标群操作，与 bot/群娱开关独立）:\n")
		b.WriteString("    /ai on | off 开启/关闭本群 AI\n")
		b.WriteString("    /ai settings 查看本群独立设置\n")
		b.WriteString("    /ai mention on|off 设置仅@触发\n")
		b.WriteString("    /ai probability <0到1> 设置普通消息回复概率\n")
		b.WriteString("    /ai reset 恢复全局触发配置\n")
		b.WriteString("  模型:\n")
		b.WriteString("    /models 获取模型列表\n")
		b.WriteString("    /model list 获取模型列表\n")
		b.WriteString("    /model <ID> [tokens] 设置全局默认模型，可同时指定上下文窗口\n")
		b.WriteString("    /model ctx <ID> <tokens> 手动指定上下文窗口\n")
		b.WriteString("    /model groups 查看用户组模型\n")
		b.WriteString("    /model group <组> <ID> 为用户组设置模型(主人/管理员/成员)\n")
		b.WriteString("  定时任务:\n")
		b.WriteString("    /sched list 查看定时任务\n")
		b.WriteString("    /sched cancel <ID> 取消定时任务\n")
		b.WriteString("  群管（沿用既有保护边界）:\n")
		b.WriteString("    查看群管名单、禁言/解禁/移出/撤回；不能处置主人、其他群主或管理员\n")
		b.WriteString("  子代理:\n")
		b.WriteString("    spawn_subagent 全部参数（prompt_text / prompt_file / model / thinking）\n")
		b.WriteString("  记忆与聊天记录:\n")
		b.WriteString("    list_memories / forget_memory / get_chat_history（含跨群查询）\n")
		b.WriteString("  插件:\n")
		b.WriteString("    /plugin reload 启用/查看插件\n")
	}

	if lvl >= levelMaster {
		// 主人专属: 凭据、授权与四项安全默认不随等级放开。
		b.WriteString("\n👑 主人专属:\n")
		b.WriteString("  模型提供商（增删改 API 密钥/端点）:\n")
		b.WriteString("    /provider 查看提供商\n")
		b.WriteString("    /provider add <名称> <BaseURL> <APIKey> 添加提供商\n")
		b.WriteString("    /provider proxy <名称> <代理URL> 设置代理(如 http://127.0.0.1:7890)\n")
		b.WriteString("    /provider use <名称> 切换提供商（/use <名称> 同义）\n")
		b.WriteString("    /provider remove <名称> 删除提供商\n")
		b.WriteString("  权限管理:\n")
		b.WriteString("    /grant <QQ号> <admin|member> 授权(群内)\n")
		b.WriteString("    /ban <QQ号> 拉黑(群内)\n")
		b.WriteString("    /allow list 查看永久允许\n")
		b.WriteString("    /取消信任 <工具名> 移除永久允许\n")
		b.WriteString("  安全默认(群主/超管不可用): 工具免审批、工作区外文件访问、极危操作审批\n")
	}

	return b.String()
}
