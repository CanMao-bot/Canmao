package ai

import (
	"context"
	"fmt"
	"strings"

	"gobot/core"
	"gobot/services/authority"
)

func qqActionIn(action, words string) bool {
	for _, word := range strings.Fields(words) {
		if word == action {
			return true
		}
	}
	return false
}

// riskForQQAction classifies catalog entries by their effect on the platform.
// Queries are low risk; sending messages and uploading media are medium risk;
// every other state change is high risk. Names outside the catalog are critical.
func riskForQQAction(action string) RiskLevel {
	entry, known := core.QQActionByName(action)
	if !known {
		return RiskCritical
	}
	switch {
	case !entry.Mutating:
		return RiskLow
	case qqActionIn(action, `send_group_message send_private_message upload_group_file upload_private_file`):
		return RiskMedium
	}
	return RiskHigh
}

func qqCallArgs(args map[string]interface{}) (string, map[string]interface{}, error) {
	name, _ := args["action"].(string)
	action, err := canonicalQQAction(name)
	if err != nil {
		return "", nil, err
	}
	params, ok := args["params"].(map[string]interface{})
	if !ok {
		return "", nil, fmt.Errorf("params 必须是 JSON 对象")
	}
	return action, params, nil
}

func (s *Service) authorizeQQCall(ctx context.Context, args map[string]interface{}) error {
	ev := core.EventFrom(ctx)
	if ev == nil || ev.UserID == "" {
		return errNoEvent
	}
	action, params, err := qqCallArgs(args)
	if err != nil {
		return err
	}
	owner := s.bot.Cfg.Bot.MasterID == ev.UserID
	level := s.levelOf(s.bot, ev, owner)
	if level < levelSuper {
		return errNoPermission("原生 QQ 接口仅群主/超管/主人可调用，成员请使用当前会话的专用工具")
	}
	if riskForQQAction(action) == RiskCritical && level < levelMaster {
		return errNoPermission("未知 QQ 接口仅主人可发起")
	}
	if _, known := core.QQActionByName(action); !known && !ev.IsPrivate() {
		return errNoPermission("未知 QQ 接口仅限主人私聊调用")
	}
	// Uploads can point the platform at arbitrary resources; reserve them for the owner.
	if level < levelMaster && qqActionIn(action, `upload_group_file upload_private_file`) {
		return errNoPermission("上传接口仅主人可调用")
	}
	return s.authorizeQQTargets(action, params)
}

// authorizeQQTargets keeps moderation actions away from the owner, configured
// administrators and the bot itself. Targets come only from the call's parameters.
func (s *Service) authorizeQQTargets(action string, params map[string]interface{}) error {
	if !qqActionIn(action, `set_group_ban set_group_kick set_group_blacklist`) {
		return nil
	}
	protected := map[string]bool{s.bot.Cfg.Bot.MasterID: true}
	if self := s.selfID(); self != "" {
		protected[self] = true
	}
	for _, a := range s.bot.Cfg.Bot.AdminIDs {
		protected[a] = true
	}
	gid := strArg(params, "group_id")
	for key, value := range params {
		if key != "user_id" && key != "user_ids" && key != "members" {
			continue
		}
		ids := []interface{}{value}
		if list, ok := value.([]interface{}); ok {
			ids = list
		}
		for _, id := range ids {
			uid := strArg(map[string]interface{}{"id": id}, "id")
			if protected[uid] {
				return errNoPermission("不能禁言或移出主人、配置管理员或机器人自身")
			}
			// 同级保护: 群主/超管不能处置群主或 QQ 管理员。身份实时查询,
			// 不接受请求参数里自称的角色。
			if gid != "" {
				if role, ok := authority.FetchGroupRole(s.bot, gid, uid); ok && authority.RoleLevel(role) >= authority.LevelGroupAdmin {
					return errNoPermission("不能处置群主或 QQ 管理员")
				}
			}
		}
	}
	return nil
}
