package ai

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"gobot/core"
)

// strArg 读取字符串参数, 兼容模型以数字形式给出的标识。
func strArg(args map[string]interface{}, key string) string {
	value, ok := args[key]
	if !ok || value == nil {
		return ""
	}
	if text, ok := value.(string); ok {
		return strings.TrimSpace(text)
	}
	return strings.TrimSpace(fmt.Sprint(value))
}

// moderationTargetError 统一群管目标的保护边界: 主人、群主、配置管理员与
// QQ 管理员都不能被群管工具处置。目标身份实时查询, 不接受调用参数里的自称。
func (s *Service) moderationTargetError(groupID, userID string) string {
	if userID == "" {
		return ""
	}
	if self := s.selfID(); self != "" && userID == self {
		return "不能处置机器人自身"
	}
	target := &core.Event{DetailType: "group", GroupID: groupID, UserID: userID}
	if s.levelOf(s.bot, target, s.bot.Cfg.Bot.MasterID == userID) >= levelGroupAdmin {
		return "不能处置主人、群主或管理员"
	}
	return ""
}

// registerAdminTools 注册群管理工具。
// 这些工具由"用户要求"触发, 全部为高风险, 走人工审批流程;
// 而心情驱动下 AI 自主执行的禁言由 MoodManager.MaybePunishAggressor
// 直接调用 GroupAdminClient, 不走工具审批(属 AI 自主行为)。
// 平台不提供修改群名片、群名称等接口, 因此没有对应工具。
func (s *Service) registerAdminTools() {
	gac := func() (core.GroupAdminClient, bool) {
		g, ok := s.bot.Sender.(core.GroupAdminClient)
		return g, ok
	}
	curGroup := func(ctx context.Context) (string, bool) {
		if ev := core.EventFrom(ctx); ev != nil && ev.IsGroup() {
			return ev.GroupID, true
		}
		return "", false
	}

	ban := NewTool("group_ban", "禁言群成员。需要主人/管理员确认。时长以秒计, 0 表示解除禁言。",
		map[string]*ToolParam{
			"group_id":     {Type: "string", Description: "群标识(可选, 默认当前群)"},
			"user_id":      {Type: "string", Description: "要禁言成员的标识"},
			"duration_sec": {Type: "integer", Description: "禁言时长(秒), 0=解除禁言"},
		}, []string{"user_id"},
		func(ctx context.Context, args map[string]interface{}) (string, error) {
			g, ok := gac()
			if !ok {
				return "禁言失败: 当前连接不支持群管理操作", nil
			}
			gid := strArg(args, "group_id")
			if gid == "" {
				var ok2 bool
				if gid, ok2 = curGroup(ctx); !ok2 {
					return "禁言失败: 无法确定群, 请提供 group_id", nil
				}
			}
			uid := strArg(args, "user_id")
			if uid == "" {
				return "禁言失败: 请提供有效的 user_id", nil
			}
			if msg := s.moderationTargetError(gid, uid); msg != "" {
				return "禁言失败: " + msg, nil
			}
			dur := int(int64From(args["duration_sec"]))
			if err := g.SetGroupBan(gid, uid, dur); err != nil {
				return "禁言失败: " + err.Error(), nil
			}
			if dur <= 0 {
				return "✅ 已解除禁言 " + uid, nil
			}
			return "✅ 已禁言 " + uid + " (" + strconv.Itoa(dur) + "秒)", nil
		})
	ban.Risk = RiskHigh
	s.tools = append(s.tools, ban)

	kick := NewTool("group_kick", "把群成员移出群聊。需要主人/管理员确认。",
		map[string]*ToolParam{
			"group_id": {Type: "string", Description: "群标识(可选, 默认当前群)"},
			"user_id":  {Type: "string", Description: "要移出的成员标识"},
		}, []string{"user_id"},
		func(ctx context.Context, args map[string]interface{}) (string, error) {
			g, ok := gac()
			if !ok {
				return "移出失败: 当前连接不支持群管理操作", nil
			}
			gid := strArg(args, "group_id")
			if gid == "" {
				var ok2 bool
				if gid, ok2 = curGroup(ctx); !ok2 {
					return "移出失败: 无法确定群, 请提供 group_id", nil
				}
			}
			uid := strArg(args, "user_id")
			if uid == "" {
				return "移出失败: 请提供有效的 user_id", nil
			}
			if msg := s.moderationTargetError(gid, uid); msg != "" {
				return "移出失败: " + msg, nil
			}
			if err := g.SetGroupKick(gid, uid); err != nil {
				return "移出失败: " + err.Error(), nil
			}
			return "✅ 已将 " + uid + " 移出群聊", nil
		})
	kick.Risk = RiskHigh
	s.tools = append(s.tools, kick)
}
